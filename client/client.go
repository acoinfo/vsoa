package client

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/acoinfo/vsoa/protocol"
)

// ServiceError is an error from server.
type ServiceError interface {
	Error() string
	IsServiceError() bool
}

var ClientErrorFunc func(e string) ServiceError

type strErr string

func (s strErr) Error() string {
	return string(s)
}

func (s strErr) IsServiceError() bool {
	return true
}

func defaultOnConnect(c *Client) {
	log.Printf("VSOA client connected (uid %d)", c.GetUid())
}

func defaultOnDisconnect(_ *Client) {
	log.Print("VSOA client disconnected")
}

// DefaultOption is a common option configuration for client.
var DefaultOption = Option{
	Password:          "",
	PingInterval:      3,
	PingTimeout:       1,
	PingLost:          1,
	PingTurbo:         0,
	ConnectTimeout:    3 * time.Second,
	ReconnectInterval: 3 * time.Second,
	AutoReconnect:     true,
	TLSConfig:         nil,
	OnConnect:         defaultOnConnect,
	OnDisconnect:      defaultOnDisconnect,
}

// ErrShutdown connection is closed.
var (
	ErrShutdown         = errors.New("connection is shut down")
	ErrUnAuthed         = errors.New("client is not Authed")
	ErrUnsupportedCodec = errors.New("unsupported codec")
	ErrPingEcho         = errors.New("PingEcho set error")
	ErrStartRegulator   = errors.New("regulator already started")
	ErrRegulatorTooFast = errors.New("regulator interval should be more than 1ms")
	ErrStopRegulator    = errors.New("regulator already stopped")
)

const (
	// ReaderBuffsize is used for bufio reader.
	ReaderBuffsize = 16 * 1024
	// WriterBuffsize is used for bufio writer.
	WriterBuffsize = 16 * 1024
)

// VsoaClient is interface that defines one client to call one server.
type VsoaClient interface {
	// connect & shack hand with VSOA server
	Connect(network, address string) error
	// async func for VSOA call
	Go(mt protocol.MessageType, URL string, serviceMethod protocol.RpcMessageType, param *json.RawMessage, data []byte, done chan *Call) *Call
	// sync func for VSOA call
	Call(ctx context.Context, servicePath, serviceMethod string, args interface{}, reply interface{}) error

	// Close the client & release the resources
	Close() error
	// Return Server URL/ip:port
	RemoteAddr() string

	// Subscribe server URL;
	// inject onPublish callback to the URL with father URL
	Subscribe(URL string, onPublish func(m *protocol.Message)) error

	// UnSubscribe server URL;
	// delete onPublish callback to the URL with father URL
	UnSubscribe(URL string) error

	// Regulator is used for server publish;
	// This init the slotList for server publish in lower sampling.
	StartRegulator(interval time.Duration) error

	// Regulator is used for server publish;
	// This init the slotList for server publish in lower sampling.
	StopRegulator() error

	// Slot is used for server publish;
	// this can be used after Subscribe, when you wants to handle server publish in lower sampling.
	// in this case put Subscribe callback be NoopPublish.
	Slot(URL string, onPublish func(m *protocol.Message)) error

	// UnSlot is used for server publish;
	// this is called automatically after UnSubscribe
	UnSlot(URL string) error

	// If server authed this client
	IsAuthed() bool
	// If client is closing or not
	IsClosing() bool
	// If client is shutdown or not
	IsShutdown() bool
}

// Client represents a VSOA client. (For NOW it's only RPC&ServInfo)
type Client struct {
	option Option
	mutex  sync.Mutex

	position string
	cycle    *connectCycle
	current  *connection
	uid      uint32
	shutdown bool
	deleted  bool

	Conn  net.Conn
	QConn *net.UDPConn

	SubscribeList     map[string]func(m *protocol.Message)
	ServerMessageChan chan<- *protocol.Message

	slotList  map[string]*clientSlot
	regulator chan struct{}
}

// NewClient returns a new Client with the option.
func NewClient(option Option) *Client {
	if option.ConnectTimeout == 0 {
		option.ConnectTimeout = DefaultOption.ConnectTimeout
	}
	if option.ReconnectInterval == 0 {
		option.ReconnectInterval = DefaultOption.ReconnectInterval
	}
	if option.PingInterval == 0 {
		option.PingInterval = DefaultOption.PingInterval
	}
	if option.PingTimeout == 0 {
		option.PingTimeout = DefaultOption.PingTimeout
	}
	if option.PingLost == 0 {
		option.PingLost = DefaultOption.PingLost
	}
	if option.PingTurbo == 0 {
		option.PingTurbo = DefaultOption.PingTurbo
	}
	if option.OnConnect == nil {
		option.OnConnect = DefaultOption.OnConnect
	}
	if option.OnDisconnect == nil {
		option.OnDisconnect = DefaultOption.OnDisconnect
	}

	return &Client{option: option}
}

func (c *Client) GetUid() uint32 {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.uid
}

// Option contains all options for creating clients.
type Option struct {
	Password          string
	PingInterval      int //second
	PingTimeout       int
	PingLost          int32
	PingTurbo         int //millisecond
	ConnectTimeout    time.Duration
	AutoReconnect     bool
	ReconnectInterval time.Duration
	// TLSConfig for tcp and quic
	TLSConfig    *tls.Config
	OnConnect    func(c *Client)
	OnDisconnect func(c *Client)
}

// Call represents an active RPC.
type Call struct {
	URL           string                    // The Server URL
	VsoaType      protocol.MessageType      // The real method when VSOA call out
	ServiceMethod protocol.RpcMessageType   // The name of the service and method to call.
	IsQuick       protocol.QuickChannelFlag //For Datagram/Publish to kown it's UDP channel or not
	Data          []byte
	Param         *json.RawMessage
	Reply         *protocol.Message
	Error         error      // After completion, the error status.
	Done          chan *Call // Strobes when call is complete.
}

func (call *Call) done() {
	select {
	case call.Done <- call:
		// ok
	default:
		log.Println("rpc: discarding Call reply due to insufficient Done chan capacity")
	}
}

// IsAuthed reports whether the client has completed the current handshake.
func (c *Client) IsAuthed() bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.current != nil
}

// IsClosing reports whether the client has been deleted.
func (c *Client) IsClosing() bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.deleted
}

// IsShutdown reports whether the client is shut down.
func (c *Client) IsShutdown() bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.shutdown
}

// Go invokes the function asynchronously. The same Call is delivered on Done.
// A supplied Done channel must be buffered.
func (c *Client) Go(url string, mt protocol.MessageType, flags any, req *protocol.Message, reply *protocol.Message, done chan *Call) *Call {
	return c.startCall(url, mt, flags, req, reply, done, nil, nil).call
}

// Call invokes the named function, waits for it to complete, and returns its error status.
func (c *Client) Call(url string, mt protocol.MessageType, flags any, req *protocol.Message) (*protocol.Message, error) {
	call := <-c.Go(url, mt, flags, req, protocol.NewMessage(), nil).Done
	return call.Reply, call.Error
}

type pendingCall struct {
	call          *Call
	conn          *connection
	seq           uint32
	previousWrite <-chan struct{}
	written       chan struct{}
	subscription  *subscriptionChange
}

func (c *Client) startCall(url string, mt protocol.MessageType, flags any, msg *protocol.Message, reply *protocol.Message, done chan *Call, owner *connection, change *subscriptionChange) *pendingCall {
	if done == nil {
		done = make(chan *Call, 10)
	} else if cap(done) == 0 {
		log.Panic("rpc: done channel is unbuffered")
	}
	call := &Call{
		URL: url, VsoaType: mt, ServiceMethod: protocol.RpcMethodGet,
		Param: &msg.Param, Data: msg.Data, Reply: reply, Done: done,
	}
	if method, ok := flags.(protocol.RpcMessageType); ok && mt == protocol.TypeRPC {
		call.ServiceMethod = method
	}
	if quick, ok := flags.(protocol.QuickChannelFlag); ok && mt == protocol.TypeDatagram {
		call.IsQuick = quick
	}

	request := &pendingCall{call: call, subscription: change}
	var frame []byte
	var tracked bool
	c.mutex.Lock()
	conn := c.current
	switch {
	case c.shutdown || (owner != nil && owner != conn):
		call.Error = ErrShutdown
	case conn == nil:
		call.Error = ErrUnAuthed
	case (mt == protocol.TypePingEcho || mt == protocol.TypeNoop) && !c.pingOptionsValid():
		call.Error = ErrPingEcho
	default:
		request.conn = conn
		switch mt {
		case protocol.TypeRPC, protocol.TypeSubscribe, protocol.TypeUnsubscribe, protocol.TypePingEcho, protocol.TypeServInfo:
			for conn.pending[conn.seq] != nil {
				conn.seq++
			}
			request.seq = conn.seq
			conn.seq++
			tracked = true
		case protocol.TypeNoop:
			request.seq = conn.noseq << 16
			conn.noseq = conn.noseq%65535 + 1
		case protocol.TypeDatagram:
			if call.IsQuick {
				request.seq = conn.uid
			}
		default:
			call.Error = ErrUnsupportedCodec
		}
		if call.Error == nil {
			frame, call.Error = c.encodeRequest(request)
			if call.Error == nil && tracked {
				if mt == protocol.TypeSubscribe || mt == protocol.TypeUnsubscribe {
					request.previousWrite = conn.lastSubscriptionWrite
					request.written = make(chan struct{})
					conn.lastSubscriptionWrite = request.written
				}
				if change != nil {
					c.trackSubscription(conn, change)
				}
				conn.pending[request.seq] = request
			}
		}
	}
	quick, rejected := call.IsQuick, call.Error != nil
	c.mutex.Unlock()

	if rejected {
		call.done()
		return request
	}
	go c.send(request, frame, quick, tracked)
	return request
}

func (c *Client) encodeRequest(request *pendingCall) ([]byte, error) {
	call := request.call
	req := protocol.NewMessage()
	if call.VsoaType == protocol.TypeServInfo {
		c.servInfoRequest(req, request.conn.quick)
	} else {
		req.SetMessageType(call.VsoaType)
		if call.VsoaType != protocol.TypeDatagram {
			req.SetMessageRpcMethod(call.ServiceMethod)
		}
		req.URL = []byte(call.URL)
		req.Param, req.Data = *call.Param, call.Data
	}
	req.SetSeqNo(request.seq)
	return req.Encode(call.IsQuick)
}

func (c *Client) send(request *pendingCall, frame []byte, quick protocol.QuickChannelFlag, tracked bool) {
	conn := request.conn
	if request.written != nil {
		defer close(request.written)
		if request.previousWrite != nil {
			select {
			case <-request.previousWrite:
			case <-conn.done:
				return
			}
		}
		select {
		case <-conn.done:
			return
		default:
		}
	}
	var err error
	if quick {
		_, err = conn.quick.Write(frame)
	} else {
		conn.write.Lock()
		err = writeFrame(conn.tcp, frame)
		conn.write.Unlock()
	}
	if !tracked {
		request.call.Error = err
		request.call.done()
	} else if err != nil {
		c.complete(request, nil, err)
	}
	if err != nil && !quick {
		c.connectionLost(conn, err)
	}
}

func writeFrame(conn net.Conn, frame []byte) error {
	n, err := conn.Write(frame)
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}

func (c *Client) complete(request *pendingCall, reply *protocol.Message, err error) {
	c.mutex.Lock()
	conn := request.conn
	if conn == nil || conn.pending[request.seq] != request {
		c.mutex.Unlock()
		return
	}
	c.finishLocked(conn, request, reply, err)
	c.mutex.Unlock()
}

func (c *Client) finishLocked(conn *connection, request *pendingCall, reply *protocol.Message, err error) {
	delete(conn.pending, request.seq)
	call := request.call
	if reply != nil {
		call.Reply = reply
		if reply.StatusType() != protocol.StatusSuccess {
			err = strErr(reply.StatusTypeText())
		}
	}
	if request.subscription != nil && c.current == conn {
		c.finishSubscription(conn, request.subscription, reply != nil && err == nil)
	}
	call.Error = err
	call.done()
}

func (c *Client) handleServerRequest(conn *connection, msg *protocol.Message) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.current != conn {
		return
	}
	c.notifyServerMessageLocked(msg)
}

func (c *Client) notifyServerMessageLocked(msg *protocol.Message) {
	ch := c.ServerMessageChan
	if ch == nil {
		return
	}
	// The caller owns the channel and can close it independently.
	defer func() {
		if r := recover(); r != nil {
			log.Printf("VSOA: client message channel closed: %v", r)
			c.ServerMessageChan = nil
		}
	}()
	select {
	case ch <- msg:
	default:
		log.Printf("VSOA: client message channel full, dropped sequence %d", msg.SeqNo())
	}
}

// Close stops the current connection cycle. A later Connect can start a new one.
func (c *Client) Close() error {
	c.mutex.Lock()
	if c.cycle == nil && c.shutdown {
		c.mutex.Unlock()
		return ErrShutdown
	}
	conn := c.stopLocked()
	c.mutex.Unlock()
	return conn.close()
}

// Delete permanently stops the client and releases its subscriptions and regulator.
func (c *Client) Delete() error {
	c.mutex.Lock()
	c.deleted = true
	conn := c.stopLocked()
	c.SubscribeList = nil
	c.slotList = nil
	c.ServerMessageChan = nil
	if c.regulator != nil {
		close(c.regulator)
		c.regulator = nil
	}
	c.mutex.Unlock()
	return conn.close()
}

func (c *Client) stopLocked() *connection {
	if c.cycle != nil {
		c.cycle.cancel()
		c.cycle = nil
	}
	c.shutdown = true
	conn := c.current
	if conn != nil {
		c.detachLocked(conn)
	}
	return conn
}

func (c *Client) detachLocked(conn *connection) {
	c.current = nil
	c.Conn, c.QConn, c.uid = nil, nil, 0
	close(conn.done)
	conn.subscriptionChanges = nil
	for _, request := range conn.pending {
		c.finishLocked(conn, request, nil, ErrShutdown)
	}
	for _, slot := range c.slotList {
		slot.raw, slot.conn, slot.sub = nil, nil, nil
	}
}
