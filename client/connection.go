package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/acoinfo/vsoa/internal/positionlookup"
	"github.com/acoinfo/vsoa/position"
	"github.com/acoinfo/vsoa/protocol"
)

var Type_URL = "VSOA_URL"

type connectCycle struct {
	ctx     context.Context
	cancel  context.CancelFunc
	network string
	target  string
}

type connection struct {
	cycle    *connectCycle
	tcp      net.Conn
	quick    *net.UDPConn
	reader   *bufio.Reader
	address  string
	uid      uint32
	done     chan struct{}
	notified chan struct{}
	publish  chan publication
	write    sync.Mutex

	// Protected by Client.mutex.
	pending               map[uint32]*pendingCall
	seq                   uint32
	noseq                 uint32
	subs                  map[string]*subscription
	lastSubscriptionWrite chan struct{}
	subscriptionChanges   map[string]*subscriptionJournal
}

func (conn *connection) close() error {
	if conn == nil {
		return nil
	}
	quickErr := conn.quick.Close()
	return errors.Join(conn.tcp.Close(), quickErr)
}

func (c *Client) SetPosition(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if net.ParseIP(host) == nil && host != "localhost" {
		return errors.New("invalid position address should be IPv4/IPv6 address")
	}
	c.mutex.Lock()
	c.position = address
	c.mutex.Unlock()
	return nil
}

// Connect establishes a connection and authenticates it before exposing it.
func (c *Client) Connect(network, target string) (string, error) {
	c.mutex.Lock()
	if c.deleted {
		c.mutex.Unlock()
		return "", ErrShutdown
	}
	if c.cycle != nil {
		c.mutex.Unlock()
		return "", errors.New("VSOA: connection already active or connecting")
	}
	if turbo := c.option.PingTurbo; turbo != 0 &&
		(turbo < 25 || turbo > 1000 || c.option.PingInterval <= 0 || c.option.PingInterval*1000%turbo != 0) {
		c.mutex.Unlock()
		return "", errors.New("VSOA: invalid PingTurbo interval")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cycle := &connectCycle{ctx: ctx, cancel: cancel, network: network, target: target}
	c.cycle = cycle
	c.shutdown = false
	c.mutex.Unlock()

	return c.connect(cycle)
}

func (c *Client) connect(cycle *connectCycle) (string, error) {
	for {
		info, err := c.connectOnce(cycle)
		if err == nil {
			return info, nil
		}
		if cycle.ctx.Err() != nil {
			return "", ErrShutdown
		}
		if !c.option.AutoReconnect {
			c.finishCycle(cycle)
			return "", err
		}
		timer := time.NewTimer(c.option.ReconnectInterval)
		select {
		case <-timer.C:
		case <-cycle.ctx.Done():
			timer.Stop()
			return "", ErrShutdown
		}
	}
}

func (c *Client) finishCycle(cycle *connectCycle) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.cycle == cycle {
		c.cycle = nil
		cycle.cancel()
	}
}

func (c *Client) connectOnce(cycle *connectCycle) (string, error) {
	ctx, cancel := context.WithTimeout(cycle.ctx, c.option.ConnectTimeout)
	defer cancel()
	address := cycle.target
	if cycle.network == "VSOA_URL" {
		c.mutex.Lock()
		server := c.position
		c.mutex.Unlock()
		if server == "" {
			return "", errors.New("position server not set with client.SetPosition()")
		}
		name := cycle.target
		if _, service, ok := strings.Cut(name, "://"); ok {
			name = service
		}
		var result position.Position
		lookupCtx, lookupCancel := context.WithTimeout(ctx, 500*time.Millisecond)
		err := positionlookup.Lookup(lookupCtx, server, position.LookUpRequest{Name: name}, &result)
		lookupCancel()
		if err != nil {
			return "", err
		}
		address = net.JoinHostPort(result.IP, strconv.Itoa(result.Port))
	}

	var dialer net.Dialer
	var tcp net.Conn
	var err error
	if c.option.TLSConfig != nil {
		tlsDialer := tls.Dialer{NetDialer: &dialer, Config: c.option.TLSConfig}
		tcp, err = tlsDialer.DialContext(ctx, "tcp", address)
	} else {
		tcp, err = dialer.DialContext(ctx, "tcp", address)
	}
	if err != nil {
		return "", err
	}
	keep := false
	defer func() {
		if !keep {
			_ = tcp.Close()
		}
	}()

	// Use the same peer IP as TCP, including when DNS has multiple answers.
	socket, err := dialer.DialContext(ctx, "udp", tcp.RemoteAddr().String())
	if err != nil {
		return "", err
	}
	quick := socket.(*net.UDPConn)
	defer func() {
		if !keep {
			_ = quick.Close()
		}
	}()
	if err := quick.SetWriteBuffer(protocol.MaxQMessageLength); err != nil {
		return "", err
	}

	interrupt := context.AfterFunc(ctx, func() { _ = tcp.Close() })
	defer interrupt()
	deadline, _ := ctx.Deadline()
	if err := tcp.SetDeadline(deadline); err != nil {
		return "", err
	}
	reader := bufio.NewReaderSize(tcp, ReaderBuffsize)
	info, uid, err := c.handshake(tcp, quick, reader)
	if err != nil {
		return "", err
	}
	if !interrupt() {
		return "", ctx.Err()
	}
	if err := tcp.SetDeadline(time.Time{}); err != nil {
		return "", err
	}

	conn := &connection{
		cycle: cycle, tcp: tcp, quick: quick, reader: reader, address: address, uid: uid,
		done: make(chan struct{}), notified: make(chan struct{}), publish: make(chan publication, 64),
		pending: make(map[uint32]*pendingCall), seq: 1, noseq: 1, subs: make(map[string]*subscription),
	}

	c.mutex.Lock()
	if c.cycle != cycle || ctx.Err() != nil {
		c.mutex.Unlock()
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return "", ErrShutdown
	}
	c.current = conn
	c.Conn, c.QConn, c.uid = tcp, quick, uid
	c.shutdown = false
	keep = true
	c.mutex.Unlock()

	go c.input(conn)
	go c.qinput(conn)
	go c.dispatchPublishes(conn)
	go c.pingLoop(conn)
	go func() {
		defer close(conn.notified)
		if cycle.ctx.Err() == nil && c.option.OnConnect != nil {
			c.option.OnConnect(c)
		}
	}()
	return info, nil
}

func (c *Client) servInfoRequest(req *protocol.Message, quick *net.UDPConn) {
	params := protocol.ServInfoReqParam{
		Password: c.option.Password, PingInterval: c.option.PingInterval,
		PingTimeout: c.option.PingTimeout, PingLost: c.option.PingLost,
	}
	params.NewMessage(req, quick.LocalAddr().String())
}

func (c *Client) handshake(tcp net.Conn, quick *net.UDPConn, reader *bufio.Reader) (string, uint32, error) {
	req := protocol.NewMessage()
	c.servInfoRequest(req, quick)
	frame, err := req.Encode(protocol.ChannelNormal)
	if err != nil {
		return "", 0, err
	}
	if err := writeFrame(tcp, frame); err != nil {
		return "", 0, err
	}
	reply := protocol.NewMessage()
	if err := reply.Decode(reader); err != nil {
		return "", 0, err
	}
	if !reply.IsServInfo() || !reply.IsReply() || reply.SeqNo() != req.SeqNo() {
		return "", 0, errors.New("VSOA: unexpected handshake reply")
	}
	if reply.StatusType() != protocol.StatusSuccess {
		return "", 0, strErr(reply.StatusTypeText())
	}
	if len(reply.Data) < 4 {
		return "", 0, io.ErrUnexpectedEOF
	}
	return protocol.DecodeServInfo(reply.Param), protocol.GetClientUid(reply.Data), nil
}

func (c *Client) connectionLost(conn *connection, cause error) {
	c.mutex.Lock()
	if c.current != conn {
		c.mutex.Unlock()
		return
	}
	c.detachLocked(conn)
	c.shutdown = true
	msg := protocol.NewMessage()
	msg.SetMessageType(protocol.TypePublish)
	msg.SetStatusType(protocol.StatusNoResponding)
	c.notifyServerMessageLocked(msg)
	c.mutex.Unlock()
	if err := conn.close(); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Printf("VSOA: close disconnected client: %v", err)
	}
	log.Printf("VSOA: client disconnected: %v", cause)

	go func() {
		cycle := conn.cycle
		select {
		case <-conn.notified:
		case <-cycle.ctx.Done():
			return
		}
		c.mutex.Lock()
		if c.cycle != cycle || cycle.ctx.Err() != nil {
			c.mutex.Unlock()
			return
		}
		autoReconnect := c.option.AutoReconnect
		if !autoReconnect {
			c.cycle = nil
			cycle.cancel()
		}
		c.mutex.Unlock()

		if c.option.OnDisconnect != nil {
			c.option.OnDisconnect(c)
		}
		if !autoReconnect || cycle.ctx.Err() != nil {
			return
		}
		timer := time.NewTimer(c.option.ReconnectInterval)
		defer timer.Stop()
		select {
		case <-cycle.ctx.Done():
		case <-timer.C:
			_, _ = c.connect(cycle)
		}
	}()
}
