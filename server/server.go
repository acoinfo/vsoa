package server

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acoinfo/vsoa/internal/subpath"
	"github.com/acoinfo/vsoa/protocol"
)

// ErrServerClosed is returned by the Server's Serve, ListenAndServe after a call to Shutdown or Close.
var (
	ErrServerClosed         = errors.New("VSOA: Server closed")
	ErrServerAlreadyStarted = errors.New("VSOA: Server Already Started")
	ErrReqReachLimit        = errors.New("request reached rate limit")
	ErrNilHandler           = errors.New("nil handler")
	ErrNilPublishHandler    = errors.New("nil publish handler")
	ErrWrongPublishTriger   = errors.New("wrong publish triger")
	ErrNotRawPublishURL     = errors.New("not raw publish URL, does not need triger")
	ErrAlreadyRegistered    = errors.New("URL has been Registered")
)

const (
	// ReaderBuffsize is used for bufio reader.
	ReaderBuffsize = 1024
	// WriterBuffsize is used for bufio writer.
	WriterBuffsize = 1024

	DefaultTimeout = 5 * time.Minute
)

// VsoaServer is interface that defines one client to call one server.
type VsoaServer interface {
	// NewServer returns a vsoa server.
	NewServer(name string, so Option) *Server
	// Serve starts and listens VSOA normal & quick channel requests.
	Serve(address string) (err error)
	// Close closes VSOA server.
	Close() (err error)
	// Get the number of connected clients.
	Count() int
	// Set on client funcs when client connect on server.
	OnClient(handler func(connect bool) (authed bool, err error))
	// On adds an RPC handler to the VsoaServer.
	On(servicePath string, serviceMethod protocol.RpcMessageType,
		handler func(*protocol.Message, *protocol.Message)) (err error)
	// OnDatagram adds a DATAGRAME handler to the VsoaServer.
	OnDatagram(servicePath string,
		handler func(*protocol.Message, *protocol.Message)) (err error)
	// OnDatagram adds a default DATAGRAME handler to the VsoaServer.
	OnDatagramDefault(
		handler func(*protocol.Message, *protocol.Message)) (err error)
	// Publish adds a publisher to the VsoaServer.
	Publish(servicePath string,
		timeDriction time.Duration,
		pubs func(*protocol.Message, *protocol.Message)) (err error)
	// QuickPublish adds a quick channel publisher to the server.
	QuickPublish(servicePath string,
		timeDriction time.Duration,
		pubs func(*protocol.Message, *protocol.Message)) (err error)
	// IsSubscribed checks if the client is subscribed to the service.
	IsSubscribed(servicePath string) bool
	// NewServerStream creates a new Stream using tunid in res.
	NewServerStream(res *protocol.Message) (ss *ServerStream, err error)
}

// VSOA Server need to konw the client infos
// until TCP connection closed
type client struct {
	Uid  uint32 // Server send this to client, helps client send quick massage
	Conn net.Conn
	// Quick channel Conn is UDP conn so we can't close real client conn
	// But we have to know the QAddr to delete quickChannel map
	QAddr      *net.UDPAddr
	Authed     bool
	Active     bool
	Subscribes map[string]struct{}
}

// Handler declares the signature of a function that can be bound to a Route.
type Handler func(req *protocol.Message, resp *protocol.Message)
type serverHandler struct {
	handler Handler
}

// Server is the VSOA server that use TCP with UDP.
type Server struct {
	Name         string //Used for ServInfo
	address      string
	option       Option
	ln           net.Listener
	qln          *net.UDPConn
	readTimeout  time.Duration
	writeTimeout time.Duration

	routerMapMu sync.RWMutex
	routeMap    map[string]serverHandler
	publishers  map[string]*publisher

	mu      sync.RWMutex
	clients map[uint32]*client
	// When QuickChannel get RemoteAddr we need to use it to check if we have the activeClient
	quickChannel map[string]uint32
	clientsCount atomic.Uint32
	doneChan     chan struct{}
	closing      chan struct{}
	starting     bool

	isStarted  atomic.Bool
	isShutdown atomic.Bool
	// onShutdown []func(s *VsoaServer)
	// onRestart  []func(s *VsoaServer)

	// TLSConfig for creating tls tcp connection.
	tlsConfig *tls.Config

	handlerMsgNum int32

	// HandleServiceError is used to get all service errors. You can use it write logs or others.
	// This can be use to handler client close event.
	HandleServiceError func(clientUid uint32, err error)

	// HandleOnClient is used to do things if you want to do when client connect and active.
	// the return value `authed` is to make pubs to or not to goto the client.
	HandleOnClient func(clientUid uint32) (authed bool, err error)

	// ServerErrorFunc is a customized error handlers and you can use it to return customized error strings to clients.
	// If not set, it use err.Error()
	ServerErrorFunc func(res *protocol.Message, err error) string
}

// NewServer returns a server.
func NewServer(name string, so Option) *Server {
	if name == "" {
		name = "default GO-VSOA server name"
	}
	s := &Server{
		Name:   name,
		option: so,
		// this can cause server close connection
		readTimeout:  DefaultTimeout,
		writeTimeout: DefaultTimeout,
		quickChannel: make(map[string]uint32),
		clients:      make(map[uint32]*client),
		doneChan:     make(chan struct{}),
		routeMap:     make(map[string]serverHandler),
		publishers:   make(map[string]*publisher),
	}

	s.isStarted.Store(false)
	s.isShutdown.Store(false)

	return s
}

// Serve starts and listens VSOA normal & quick channel requests.
// It is blocked until receiving connections from clients.
func (s *Server) Serve(address string) error {
	s.mu.Lock()
	if s.starting || s.isStarted.Load() {
		s.mu.Unlock()
		return ErrServerAlreadyStarted
	}
	s.starting = true
	s.isShutdown.Store(false)
	s.mu.Unlock()

	ln, err := s.makeListener("tcp", address)
	var qln *net.UDPConn
	if err == nil {
		qln, err = openQuickListener(ln)
	}

	s.mu.Lock()
	if err != nil || s.isShutdown.Load() {
		s.mu.Unlock()
		if ln != nil {
			_ = ln.Close()
		}
		if qln != nil {
			_ = qln.Close()
		}
		s.mu.Lock()
		s.starting = false
		s.mu.Unlock()
		if err != nil {
			return err
		}
		return ErrServerClosed
	}

	s.starting = false
	done := make(chan struct{})
	s.address, s.ln, s.qln, s.doneChan = ln.Addr().String(), ln, qln, done
	s.isStarted.Store(true)
	s.isShutdown.Store(false)
	s.routerMapMu.Lock()
	for path, pub := range s.publishers {
		s.startPublisher(path, pub, done)
	}
	s.routerMapMu.Unlock()
	s.mu.Unlock()

	go func() {
		if err := s.readQuick(qln); !errors.Is(err, ErrServerClosed) {
			log.Printf("VSOA: quick listener: %v", err)
		}
	}()
	err = s.serveListener(ln, done)
	s.closeRun(done)
	return err
}

func (s *Server) IsStarted() bool {
	return s.isStarted.Load()
}

func (s *Server) Close() error {
	s.closeRun(nil)
	return nil
}

func (s *Server) closeRun(owner chan struct{}) {
	s.mu.Lock()
	if owner == nil && s.starting {
		s.isShutdown.Store(true)
		s.mu.Unlock()
		return
	}
	if !s.isStarted.Load() || (owner != nil && s.doneChan != owner) {
		s.mu.Unlock()
		return
	}
	if closing := s.closing; closing != nil {
		s.mu.Unlock()
		<-closing
		return
	}
	s.closing = make(chan struct{})
	s.isShutdown.Store(true)
	ln, qln, done := s.ln, s.qln, s.doneChan
	clients := s.clients
	s.ln, s.qln = nil, nil
	s.clients = make(map[uint32]*client)
	s.quickChannel = make(map[string]uint32)
	if done != nil {
		close(done)
	}
	s.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	if qln != nil {
		_ = qln.Close()
	}
	for _, client := range clients {
		_ = client.Conn.Close()
	}
	s.mu.Lock()
	s.doneChan = nil
	s.isStarted.Store(false)
	close(s.closing)
	s.closing = nil
	s.mu.Unlock()
}

func (s *Server) Count() (count int) {
	if !s.isStarted.Load() || s.IsShutdown() {
		return 0
	}

	count = 0

	s.mu.Lock()
	defer s.mu.Unlock()

	for cuid := range s.clients {
		if s.clients[cuid].Active {
			count++
		}
	}
	return count
}

// IsSubscribed checks if there are any active clients subscribed to the given servicePath.
func (s *Server) IsSubscribed(servicePath string) bool {
	if !strings.HasPrefix(servicePath, "/") {
		servicePath = "/" + servicePath
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, client := range s.clients {
		if client.Active && client.Authed && s.isSubscribedToPathLocked(client, servicePath) {
			return true
		}
	}
	return false
}

// serveListener accepts incoming connections on the Listener ln,
// creating a new service goroutine for each.
// The service goroutines read requests and then call services to reply to them.
func (s *Server) serveListener(ln net.Listener, done <-chan struct{}) error {
	var backoff time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return ErrServerClosed
			}
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				if backoff == 0 {
					backoff = 5 * time.Millisecond
				} else {
					backoff = min(backoff*2, time.Second)
				}
				timer := time.NewTimer(backoff)
				select {
				case <-done:
					timer.Stop()
					return ErrServerClosed
				case <-timer.C:
					continue
				}
			}
			return err
		}
		backoff = 0
		conn = &streamConn{Conn: conn, writers: make(chan struct{}, 1)}
		uid := s.clientsCount.Add(1)
		s.mu.Lock()
		if s.doneChan != done || s.isShutdown.Load() {
			s.mu.Unlock()
			_ = conn.Close()
			return ErrServerClosed
		}
		s.clients[uid] = &client{Conn: conn, Uid: uid}
		s.mu.Unlock()
		go s.serveConn(conn, uid)
	}
}

func (s *Server) serveConn(conn net.Conn, uid uint32) {
	defer s.closeConn(uid)
	transport := conn
	if stream, ok := conn.(*streamConn); ok {
		transport = stream.Conn
	}
	if tlsConn, ok := transport.(*tls.Conn); ok {
		if d := s.readTimeout; d > 0 {
			_ = conn.SetReadDeadline(time.Now().Add(d))
		}
		if d := s.writeTimeout; d > 0 {
			_ = conn.SetWriteDeadline(time.Now().Add(d))
		}
		if err := tlsConn.Handshake(); err != nil {
			s.reportClientError(uid, err)
			return
		}
		_ = conn.SetDeadline(time.Time{})
	}

	r := bufio.NewReaderSize(conn, ReaderBuffsize)
	for {
		if s.readTimeout > 0 {
			_ = conn.SetReadDeadline(time.Now().Add(s.readTimeout))
		}
		req := protocol.NewMessage()
		if err := req.Decode(r); err != nil {
			s.closeConn(uid)
			s.reportClientError(uid, err)
			return
		}

		s.mu.RLock()
		cl := s.clients[uid]
		valid := cl != nil && (req.IsServInfo() || cl.Active)
		s.mu.RUnlock()
		if !valid {
			return
		}
		if req.IsServInfo() || req.IsSubscribe() || req.IsUnSubscribe() {
			s.processOneRequest(req, conn, uid)
		} else {
			go s.processOneRequest(req, conn, uid)
		}
	}
}

func (s *Server) reportClientError(uid uint32, err error) {
	if handler := s.HandleServiceError; handler != nil {
		handler(uid, err)
	} else if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
		log.Printf("VSOA: client %d: %v", uid, err)
	}
}

func (s *Server) sendResponse(res *protocol.Message, conn net.Conn) {
	frame, err := res.Encode(protocol.ChannelNormal)
	if errors.Is(err, protocol.ErrMessageTooLong) && res.IsRPC() {
		log.Printf("VSOA: encode RPC response %d: %v", res.SeqNo(), err)
		failure := res.CloneHeader()
		failure.SetStatusType(protocol.StatusNoMemory)
		frame, err = failure.Encode(protocol.ChannelNormal)
	}
	if err != nil {
		log.Printf("VSOA: encode response: %v", err)
		_ = conn.Close()
		return
	}
	var deadline time.Time
	if s.writeTimeout > 0 {
		deadline = time.Now().Add(s.writeTimeout)
	}
	if err := writeStream(conn, frame, deadline); err != nil {
		_ = conn.Close()
		log.Printf("VSOA: write response: %v", err)
	}
}

func (s *Server) processOneRequest(req *protocol.Message, conn net.Conn, uid uint32) {
	if stream, ok := conn.(*streamConn); ok && stream.closed.Load() {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			buf := make([]byte, 64<<10)
			log.Printf("VSOA: request handler panic: %v, stack:\n%s", r, buf[:runtime.Stack(buf, false)])
		}
	}()

	atomic.AddInt32(&s.handlerMsgNum, 1)
	defer atomic.AddInt32(&s.handlerMsgNum, -1)

	res := req.CloneHeader()
	if req.IsServInfo() {
		if err := s.servInfoHandler(req, res, uid); err != nil {
			log.Printf("VSOA: client %d handshake: %v", uid, err)
		}
		s.sendResponse(res, conn)
		return
	}

	res.SetReply(true)
	switch {
	case req.IsNoop():
		return
	case req.IsPingEcho():
	case req.IsRPC():
		key := "RPC." + req.MessageRpcMethodText() + "." + string(req.URL)
		if handler := s.route(key, key+"/", false); handler != nil {
			res.SetStatusType(protocol.StatusSuccess)
			handler(req, res)
		} else {
			res.SetStatusType(protocol.StatusInvalidUrl)
		}
	case req.IsSubscribe(), req.IsUnSubscribe():
		res.SetStatusType(s.updateSubscriptions(uid, string(req.URL), req.IsSubscribe()))
	case req.IsOneway():
		if handler := s.route("DATAGRAME."+string(req.URL), "DATAGRAME."+req.MessageRpcMethodText()+"."+string(req.URL)+"/", true); handler != nil {
			handler(req, res)
		}
		return
	default:
		res.SetStatusType(protocol.StatusInvalidUrl)
	}
	s.sendResponse(res, conn)
}

func (s *Server) route(key, slashKey string, datagram bool) Handler {
	s.routerMapMu.RLock()
	defer s.routerMapMu.RUnlock()
	if h := s.routeMap[key].handler; h != nil {
		return h
	}
	if h := s.routeMap[slashKey].handler; h != nil {
		return h
	}
	for route, h := range s.routeMap {
		if strings.HasSuffix(route, "/") && strings.HasPrefix(key, route) {
			return h.handler
		}
	}
	if datagram {
		return s.routeMap["DATAGRAME.DEFAULT"].handler
	}
	return nil
}

func (s *Server) servInfoHandler(req *protocol.Message, resp *protocol.Message, uid uint32) error {
	info := protocol.ServInfoResParam{Info: s.Name}
	if s.option.Password != "" {
		var param protocol.ServInfoReqParam
		if err := json.Unmarshal(req.Param, &param); err != nil {
			info.NewErrMessage(resp)
			return err
		}
		if param.Password != s.option.Password {
			info.NewErrMessage(resp)
			return protocol.ErrMessagePasswd
		}
	}

	s.mu.Lock()
	cl := s.clients[uid]
	if cl == nil {
		s.mu.Unlock()
		info.NewErrMessage(resp)
		return ErrServerClosed
	}
	s.removeQuickAddressLocked(cl)
	cl.Active, cl.Authed = true, false
	cl.Subscribes = make(map[string]struct{})
	handler := s.HandleOnClient
	s.mu.Unlock()

	authed := s.option.AutoAuth
	if handler != nil {
		var err error
		authed, err = handler(uid)
		if err != nil {
			log.Printf("VSOA: client %d authorization callback: %v", uid, err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clients[uid] != cl {
		info.NewErrMessage(resp)
		return ErrServerClosed
	}
	cl.Authed = authed
	if remote, ok := cl.Conn.RemoteAddr().(*net.TCPAddr); ok && req.TunID() != 0 {
		cl.QAddr = &net.UDPAddr{IP: append(net.IP(nil), remote.IP...), Port: int(req.TunID()), Zone: remote.Zone}
		s.quickChannel[cl.QAddr.String()] = uid
	}
	info.NewGoodMessage(protocol.ServInfoResAsString, resp, uid)
	return nil
}

func (s *Server) OnClient(handler func(clientUid uint32) (authed bool, err error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.HandleOnClient = handler
}

// TODO: add both GET&SET with same handler!
// On adds an RPC handler to the VsoaServer.
//
// It takes in the following parameters:
// - servicePath: the path of the service
// - serviceMethod: the type of the RPC message
// - handler: the function to handle the RPC message
//
// It returns an error.
func (s *Server) On(servicePath string, serviceMethod protocol.RpcMessageType, handler func(*protocol.Message, *protocol.Message)) (err error) {
	if handler == nil {
		return ErrNilHandler
	}
	s.routerMapMu.Lock()
	defer s.routerMapMu.Unlock()
	if _, ok := s.routeMap["RPC."+protocol.RpcMethodText(serviceMethod)+"."+servicePath]; !ok {
		s.routeMap["RPC."+protocol.RpcMethodText(serviceMethod)+"."+servicePath] = serverHandler{handler: handler}
	} else {
		return ErrAlreadyRegistered
	}
	return nil
}

// OnDatagram adds a DATAGRAME handler to the VsoaServer.
//
// It takes in the servicePath string and the handler function, and returns an error.
func (s *Server) OnDatagram(servicePath string, handler func(*protocol.Message, *protocol.Message)) (err error) {
	if handler == nil {
		return ErrNilHandler
	}
	s.routerMapMu.Lock()
	defer s.routerMapMu.Unlock()
	if _, ok := s.routeMap["DATAGRAME."+servicePath]; !ok {
		s.routeMap["DATAGRAME."+servicePath] = serverHandler{handler: handler}
	} else {
		return ErrAlreadyRegistered
	}
	return nil
}

// OnDatagramDefault adds a default DATAGRAME handler to the VsoaServer.
//
// The handler parameter is a function that takes two parameters: a pointer to a protocol.Message
// and a pointer to another protocol.Message. It is responsible for handling the ondata event.
// This function does not return anything.
func (s *Server) OnDatagramDefault(handler func(*protocol.Message, *protocol.Message)) (err error) {
	if handler == nil {
		return ErrNilHandler
	}
	s.routerMapMu.Lock()
	defer s.routerMapMu.Unlock()
	s.routeMap["DATAGRAME.DEFAULT"] = serverHandler{handler: handler}
	return nil
}

// Publish adds a publisher to the VsoaServer.
// Use this function to register a publish handler after Subs calls.
//
// The function takes the following parameter(s):
// - servicePath: a string representing the service path
// - timeOrTrigger: a time duration representing the time duration or a trigger to send pubs in raw ways.
// - pubs: a function that takes two pointers to protocol.Message and returns nothing
//
// It returns an error.
func (s *Server) Publish(servicePath string, timeOrTrigger any, pubs func(*protocol.Message, *protocol.Message)) error {
	return s.registerPublisher(servicePath, timeOrTrigger, pubs, false)
}

// QuickPublish adds a quick channel publisher to the server.
func (s *Server) QuickPublish(servicePath string, timeOrTrigger any, pubs func(*protocol.Message, *protocol.Message)) error {
	return s.registerPublisher(servicePath, timeOrTrigger, pubs, true)
}

const subscriptionPrefix = "SUBS/UNSUBS."

func (s *Server) updateSubscriptions(uid uint32, url string, subscribe bool) protocol.StatusType {
	path := subpath.Normalize(url)
	if path != "/" {
		s.routerMapMu.RLock()
		registered := s.routeMap[subscriptionPrefix+path].handler != nil ||
			s.routeMap[subscriptionPrefix+subpath.Alternate(path)].handler != nil
		s.routerMapMu.RUnlock()
		if !registered {
			return protocol.StatusInvalidUrl
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	cl := s.clients[uid]
	if cl == nil || !cl.Active {
		return protocol.StatusNoResponding
	}
	if subscribe {
		cl.Subscribes[path] = struct{}{}
	} else {
		delete(cl.Subscribes, subpath.RemovalKey(cl.Subscribes, path))
	}
	return protocol.StatusSuccess
}

// IsShutdown checks if the VsoaServer is in the shutdown state.
//
// It returns a boolean value indicating whether the VsoaServer is in the
// shutdown state or not.
func (s *Server) IsShutdown() bool {
	return s.isShutdown.Load()
}

// closeConn closes the connection for a given client in the VsoaServer.
//
// It takes the ClientUid as a parameter, which is the unique identifier of the client.
// There is no return type for this function.
func (s *Server) closeConn(uid uint32) {
	s.mu.Lock()
	cl := s.clients[uid]
	if cl != nil {
		delete(s.clients, uid)
		s.removeQuickAddressLocked(cl)
	}
	s.mu.Unlock()
	if cl != nil {
		_ = cl.Conn.Close()
	}
}

func (s *Server) removeQuickAddressLocked(cl *client) {
	if cl.QAddr != nil {
		address := cl.QAddr.String()
		if s.quickChannel[address] == cl.Uid {
			delete(s.quickChannel, address)
		}
		cl.QAddr = nil
	}
}

// Option contains all options for creating server.
type Option struct {
	Password string
	// TLSConfig for tcp and quic
	TLSConfig *tls.Config
	// automatic auth all clients to get pubs
	AutoAuth bool
}
