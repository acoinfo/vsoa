package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	vsoaclient "github.com/acoinfo/vsoa/client"
	"github.com/acoinfo/vsoa/protocol"
)

func TestTriggerBeforeServeReturnsServerClosed(t *testing.T) {
	s := NewServer("test", Option{})
	if err := s.Publish("/topic", make(chan struct{}), func(*protocol.Message, *protocol.Message) {}); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- s.TriggerPublisher("/topic") }()
	select {
	case err := <-result:
		if !errors.Is(err, ErrServerClosed) {
			t.Fatalf("trigger before Serve = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("trigger before Serve blocked")
	}
}

func resultWithin[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for loopback result")
		var zero T
		return zero
	}
}

func startLoopback(t *testing.T, s *Server, address string) (string, func()) {
	t.Helper()
	stopped := make(chan error, 1)
	go func() { stopped <- s.Serve(address) }()
	stop := sync.OnceFunc(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if err := resultWithin(t, stopped); !errors.Is(err, ErrServerClosed) {
			t.Errorf("Serve exit = %v", err)
		}
	})
	t.Cleanup(stop)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for {
		s.mu.RLock()
		ln, qln := s.ln, s.qln
		s.mu.RUnlock()
		if ln != nil && qln != nil {
			return ln.Addr().String(), stop
		}
		select {
		case <-tick.C:
		case <-timeout.C:
			t.Fatal("Serve did not start both loopback sockets")
		}
	}
}

func dialLoopback(t *testing.T, address string, option vsoaclient.Option) *vsoaclient.Client {
	t.Helper()
	option.ConnectTimeout = time.Second
	option.OnConnect = func(*vsoaclient.Client) {}
	option.OnDisconnect = func(*vsoaclient.Client) {}
	c := vsoaclient.NewClient(option)
	t.Cleanup(func() { _ = c.Delete() })
	if _, err := c.Connect("vsoa", address); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestTriggerReentryAndQuickFramesAcrossRestart(t *testing.T) {
	s := NewServer("fixture", Option{AutoAuth: true, Password: "test-password"})
	normalSource := make(chan struct{})
	quickSource := make(chan struct{})
	entered := make(chan struct{}, 1)
	unblock := make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(release)
	reentry := make(chan error, 1)
	var sequence atomic.Int32
	if err := s.Publish("normal", normalSource, func(m, _ *protocol.Message) {
		n := sequence.Add(1)
		m.Data = []byte(strconv.Itoa(int(n)))
		if n == 1 {
			reentry <- s.TriggerPublisher("normal")
			entered <- struct{}{}
			<-unblock
		}
	}); err != nil {
		t.Fatal(err)
	}
	quickPayload := bytes.Repeat([]byte{0x65}, 20*1024)
	var quickSequence atomic.Int32
	if err := s.QuickPublish("quick", quickSource, func(m, _ *protocol.Message) {
		m.Data = quickPayload
		if quickSequence.Add(1)%2 == 0 {
			m.Data = []byte("small-quick")
		}
	}); err != nil {
		t.Fatal(err)
	}
	datagrams := make(chan string, 4)
	if err := s.OnDatagram("/ingest", func(req, _ *protocol.Message) {
		datagrams <- string(req.Data)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.On("/denied", protocol.RpcMethodGet, func(_ *protocol.Message, res *protocol.Message) {
		res.SetStatusType(protocol.StatusNoPermissions)
		res.Data = []byte("denied-body")
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.On("/echo", protocol.RpcMethodGet, func(req *protocol.Message, res *protocol.Message) {
		res.Data = req.Data
	}); err != nil {
		t.Fatal(err)
	}
	slowEntered := make(chan chan struct{}, 2)
	abortSlow := make(chan struct{})
	t.Cleanup(func() { close(abortSlow) })
	if err := s.On("/slow", protocol.RpcMethodGet, func(req, res *protocol.Message) {
		release := make(chan struct{})
		slowEntered <- release
		select {
		case <-release:
		case <-abortSlow:
		}
		res.Data = req.Data
	}); err != nil {
		t.Fatal(err)
	}

	address := "127.0.0.1:0"
	for run := 1; run <= 2; run++ {
		bound, stop := startLoopback(t, s, address)
		address = bound
		type feeds struct{ normal, quick chan string }
		receivers := make([]feeds, 2)
		var a *vsoaclient.Client
		for i := range receivers {
			c := dialLoopback(t, address, vsoaclient.Option{Password: "test-password"})
			if a == nil {
				a = c
			}
			f := feeds{make(chan string, 3), make(chan string, 3)}
			receivers[i] = f
			if err := c.Subscribe("/normal", func(m *protocol.Message) { f.normal <- string(m.Data) }); err != nil {
				t.Fatal(err)
			}
			if err := c.Subscribe("/quick", func(m *protocol.Message) { f.quick <- string(m.Data) }); err != nil {
				t.Fatal(err)
			}
		}

		if err := s.TriggerPublisher("normal"); err != nil {
			t.Fatal(err)
		}
		if run == 1 {
			receive := resultWithin(t, reentry)
			if receive != nil {
				t.Fatalf("trigger inside publisher: %v", receive)
			}
			resultWithin(t, entered)
			if err := s.TriggerPublisher("normal"); !errors.Is(err, ErrReqReachLimit) {
				t.Fatalf("trigger with occupied slot = %v", err)
			}
			release()
		}
		if err := s.TriggerPublisher("quick"); err != nil {
			t.Fatal(err)
		}

		req := protocol.NewMessage()
		req.Data = bytes.Repeat([]byte{0x2a}, 2*1024)
		if _, err := a.Call("/ingest", protocol.TypeDatagram, protocol.ChannelQuick, req); err != nil {
			t.Fatal(err)
		}
		if got := resultWithin(t, datagrams); got != string(req.Data) {
			t.Fatalf("quick datagram length = %d", len(got))
		}
		req.Data = []byte("small-datagram")
		if _, err := a.Call("/ingest", protocol.TypeDatagram, protocol.ChannelQuick, req); err != nil {
			t.Fatal(err)
		}
		if got := resultWithin(t, datagrams); got != "small-datagram" {
			t.Fatalf("second quick datagram = %q", got)
		}

		for _, f := range receivers {
			if result := resultWithin(t, f.quick); result != string(quickPayload) {
				t.Fatalf("quick payload length = %d", len(result))
			}
			if got := resultWithin(t, f.normal); got != map[int]string{1: "1", 2: "3"}[run] {
				t.Fatalf("normal payload on run %d = %q", run, got)
			}
			if run == 1 && resultWithin(t, f.normal) != "2" {
				t.Fatal("second publication did not come from reentry")
			}
		}
		select {
		case quickSource <- struct{}{}:
		case <-time.After(time.Second):
			t.Fatal("external trigger was not read")
		}
		for _, f := range receivers {
			if got := resultWithin(t, f.quick); got != "small-quick" {
				t.Fatalf("second quick publish = %q", got)
			}
		}
		slow := a.Go("/slow", protocol.TypeRPC, protocol.RpcMethodGet, req, nil, nil)
		releaseSlow := resultWithin(t, slowEntered)
		large := protocol.NewMessage()
		large.Data = bytes.Repeat([]byte{byte(run)}, 200*1024)
		fastSmall := a.Go("/echo", protocol.TypeRPC, protocol.RpcMethodGet, req, nil, nil)
		fastLarge := a.Go("/echo", protocol.TypeRPC, protocol.RpcMethodGet, large, nil, nil)
		if got := resultWithin(t, fastSmall.Done); got.Error != nil || !bytes.Equal(got.Reply.Data, req.Data) {
			t.Errorf("small RPC while slow RPC is pending: %v", got.Error)
		}
		if got := resultWithin(t, fastLarge.Done); got.Error != nil || !bytes.Equal(got.Reply.Data, large.Data) {
			t.Errorf("large RPC while slow RPC is pending: %v", got.Error)
		}
		select {
		case <-slow.Done:
			t.Fatal("slow RPC completed before its round was released")
		default:
		}
		close(releaseSlow)
		if got := resultWithin(t, slow.Done); got.Error != nil || string(got.Reply.Data) != "small-datagram" {
			t.Fatalf("slow RPC = %+v", got)
		}
		denied, err := a.Call("/denied", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage())
		if err == nil || denied.StatusType() != protocol.StatusNoPermissions || string(denied.Data) != "denied-body" {
			t.Fatalf("RPC refusal = %v, reply %+v", err, denied)
		}
		stop()
		if err := s.TriggerPublisher("quick"); !errors.Is(err, ErrServerClosed) {
			t.Fatalf("trigger after Close = %v", err)
		}
	}
}

func rawFrame(t *testing.T, conn net.Conn, m *protocol.Message) *protocol.Message {
	t.Helper()
	frame, err := m.Encode(protocol.ChannelNormal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(frame); err != nil {
		t.Fatal(err)
	}
	reply := protocol.NewMessage()
	if err := reply.Decode(conn); err != nil {
		t.Fatal(err)
	}
	return reply
}

func rawSubscriber(t *testing.T, address string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	hello := protocol.NewMessage()
	hello.SetMessageType(protocol.TypeServInfo)
	if reply := rawFrame(t, conn, hello); reply.StatusType() != protocol.StatusSuccess {
		t.Fatalf("handshake status = %s", reply.StatusTypeText())
	}
	return conn
}

func setSubscription(t *testing.T, conn net.Conn, path string, typ protocol.MessageType) {
	t.Helper()
	req := protocol.NewMessage()
	req.URL = []byte(path)
	req.SetMessageType(typ)
	if reply := rawFrame(t, conn, req); reply.StatusType() != protocol.StatusSuccess {
		t.Fatalf("%v %q: status %s", typ, path, reply.StatusTypeText())
	}
}

func TestUnsubscribeStopsWireDeliveryAndKeepsOtherCoverage(t *testing.T) {
	s := NewServer("fixture", Option{AutoAuth: true})
	for _, path := range []string{"/topic/", "/topic/child"} {
		if err := s.Publish(path, make(chan struct{}), func(m, _ *protocol.Message) {
			m.Data = []byte("published-after-confirmation")
		}); err != nil {
			t.Fatal(err)
		}
	}
	address, _ := startLoopback(t, s, "127.0.0.1:0")
	a, b := rawSubscriber(t, address), rawSubscriber(t, address)
	setSubscription(t, a, "/topic", protocol.TypeSubscribe)
	setSubscription(t, b, "/topic/", protocol.TypeSubscribe)
	setSubscription(t, a, "/topic", protocol.TypeUnsubscribe)
	if err := s.TriggerPublisher("/topic/"); err != nil {
		t.Fatal(err)
	}
	p := protocol.NewMessage()
	if err := p.Decode(b); err != nil || string(p.Data) != "published-after-confirmation" {
		t.Fatalf("control subscriber: %v, %q", err, p.Data)
	}
	if err := a.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := p.Decode(a); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("unsubscribed peer received frame or disconnected: %v", err)
	}
	if err := a.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	setSubscription(t, a, "/topic/", protocol.TypeSubscribe)
	setSubscription(t, a, "/topic/child", protocol.TypeUnsubscribe)
	if err := s.TriggerPublisher("/topic/child"); err != nil {
		t.Fatal(err)
	}
	for _, conn := range []net.Conn{a, b} {
		if err := p.Decode(conn); err != nil || string(p.URL) != "/topic/child" {
			t.Fatalf("remaining prefix subscription = %v, %q", err, p.URL)
		}
	}
	setSubscription(t, a, "/topic/child", protocol.TypeSubscribe)
	setSubscription(t, a, "/topic/", protocol.TypeUnsubscribe)
	if err := s.TriggerPublisher("/topic/child"); err != nil {
		t.Fatal(err)
	}
	if err := p.Decode(a); err != nil || string(p.URL) != "/topic/child" {
		t.Fatalf("explicit child after prefix removal = %v, %q", err, p.URL)
	}

}

func TestClosedTriggerSourceAndShutdownDuringHandshake(t *testing.T) {
	s := NewServer("fixture", Option{})
	source := make(chan struct{})
	if err := s.Publish("source", source, func(*protocol.Message, *protocol.Message) {}); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	left := make(chan struct{})
	s.OnClient(func(uint32) (bool, error) {
		close(entered)
		<-left
		return true, nil
	})
	address, stop := startLoopback(t, s, "127.0.0.1:0")
	close(source)
	deadline := time.Now().Add(time.Second)
	for {
		err := s.TriggerPublisher("/source")
		if errors.Is(err, ErrServerClosed) {
			break
		}
		if err != nil && !errors.Is(err, ErrReqReachLimit) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("closed trigger source was never retired")
		}
		runtime.Gosched()
	}
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	release := sync.OnceFunc(func() { close(left) })
	t.Cleanup(release)
	m := protocol.NewMessage()
	m.SetMessageType(protocol.TypeServInfo)
	buf, err := m.Encode(protocol.ChannelNormal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(buf); err != nil {
		t.Fatal(err)
	}
	resultWithin(t, entered)
	stop()
	release()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := protocol.NewMessage().Decode(conn); !errors.Is(err, io.EOF) {
		t.Fatalf("stopped server did not close the handshaking peer: %v", err)
	}
	if s.Count() != 0 {
		t.Fatal("stopped server still has an active client")
	}
}

func TestTriggerBudgetStartsAfterPreparationAndIsolatesSlowPeer(t *testing.T) {
	s := NewServer("fixture", Option{AutoAuth: true})
	preparing := make(chan struct{})
	prepared := make(chan struct{})
	if err := s.Publish("/slow-source", make(chan struct{}), func(m, _ *protocol.Message) {
		close(preparing)
		<-prepared
		m.Data = []byte("prepared-frame")
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.On("/echo", protocol.RpcMethodGet, func(_ *protocol.Message, res *protocol.Message) {
		res.Data = []byte("rpc-after-publish")
	}); err != nil {
		t.Fatal(err)
	}

	address, _ := startLoopback(t, s, "127.0.0.1:0")
	fast := rawSubscriber(t, address)
	setSubscription(t, fast, "/slow-source", protocol.TypeSubscribe)
	slow, delayedReader := net.Pipe()
	t.Cleanup(func() { _ = slow.Close() })
	t.Cleanup(func() { _ = delayedReader.Close() })
	uid := s.clientsCount.Add(1)
	s.mu.Lock()
	s.clients[uid] = &client{
		Conn: &streamConn{Conn: slow, writers: make(chan struct{}, 1)}, Uid: uid,
		Active: true, Authed: true, Subscribes: map[string]struct{}{"/slow-source": {}},
	}
	s.mu.Unlock()
	unblock := sync.OnceFunc(func() { close(prepared) })
	t.Cleanup(unblock)

	if err := s.TriggerPublisher("/slow-source"); err != nil {
		t.Fatal(err)
	}
	resultWithin(t, preparing)
	// This delay is part of the fixture. The previous trigger budget was
	// two milliseconds for the two connected recipients.
	<-time.After(25 * time.Millisecond)
	unblock()
	p := protocol.NewMessage()
	if err := p.Decode(fast); err != nil || string(p.Data) != "prepared-frame" {
		t.Fatalf("fast subscriber: %v, %q", err, p.Data)
	}
	req := protocol.NewMessage()
	req.SetMessageType(protocol.TypeRPC)
	req.URL = []byte("/echo")
	if reply := rawFrame(t, fast, req); string(reply.Data) != "rpc-after-publish" {
		t.Fatalf("fast RPC reply = %q", reply.Data)
	}
	if err := delayedReader.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := p.Decode(delayedReader); err != nil || string(p.Data) != "prepared-frame" {
		t.Fatalf("delayed reader: %v, %q", err, p.Data)
	}
}

func TestHandshakeCopiesRemoteAddressAndSupportsNonTCPPeer(t *testing.T) {
	for _, withPassword := range []bool{false, true} {
		for _, tcp := range []bool{false, true} {
			t.Run(fmt.Sprintf("password=%v/tcp=%v", withPassword, tcp), func(t *testing.T) {
				option := Option{AutoAuth: true}
				if withPassword {
					option.Password = "fixture"
				}
				s := NewServer("fixture", option)
				var peer, conn net.Conn
				if tcp {
					addr, _ := startLoopback(t, s, "127.0.0.1:0")
					var err error
					peer, err = net.DialTimeout("tcp", addr, time.Second)
					if err != nil {
						t.Fatal(err)
					}
				} else {
					conn, peer = net.Pipe()
					s.clients[1] = &client{Uid: 1, Conn: conn}
					go s.serveConn(conn, 1)
				}
				t.Cleanup(func() { _ = peer.Close() })
				if err := peer.SetDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				req := protocol.NewMessage()
				params := protocol.ServInfoReqParam{Password: option.Password}
				params.NewMessage(req, "127.0.0.1:32123")
				if peer.LocalAddr().String() == "127.0.0.1:32123" {
					req.SetTunId(32124)
				}
				reply := rawFrame(t, peer, req)
				if reply.StatusType() != protocol.StatusSuccess {
					t.Fatalf("handshake status = %v", reply.StatusType())
				}
				uid := protocol.GetClientUid(reply.Data)
				s.mu.RLock()
				cl := s.clients[uid]
				remote := cl.Conn.RemoteAddr().String()
				qaddr := cl.QAddr
				s.mu.RUnlock()
				if remote != peer.LocalAddr().String() {
					t.Fatalf("TCP remote address changed to %q", remote)
				}
				if tcp && (qaddr == nil || qaddr.Port != int(req.TunID())) {
					t.Fatalf("quick address = %v", qaddr)
				}
				if !tcp && qaddr != nil {
					t.Fatalf("non-TCP got quick address %v", qaddr)
				}
			})
		}
	}
}

func TestPeriodicPublisherRespectsAuthorization(t *testing.T) {
	s := NewServer("fixture", Option{})
	s.OnClient(func(uid uint32) (bool, error) { return uid == 1, nil })
	if err := s.Publish("/periodic", 20*time.Millisecond, func(m, _ *protocol.Message) {
		m.Data = []byte("periodic-payload")
	}); err != nil {
		t.Fatal(err)
	}
	address, _ := startLoopback(t, s, "127.0.0.1:0")
	allowed, denied := rawSubscriber(t, address), rawSubscriber(t, address)
	setSubscription(t, allowed, "/periodic", protocol.TypeSubscribe)
	setSubscription(t, denied, "/periodic", protocol.TypeSubscribe)
	for range 2 {
		m := protocol.NewMessage()
		if err := m.Decode(allowed); err != nil || string(m.Data) != "periodic-payload" {
			t.Fatalf("authorized subscriber = %v, %q", err, m.Data)
		}
	}
	if err := denied.SetReadDeadline(time.Now().Add(70 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := protocol.NewMessage().Decode(denied); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("unauthorized subscriber saw traffic or closed: %v", err)
	}
}

func TestSDKLoopsExitAfterRepeatedServeAndConnect(t *testing.T) {
	s := NewServer("fixture", Option{AutoAuth: true})
	if err := s.QuickPublish("/periodic", 10*time.Millisecond, func(*protocol.Message, *protocol.Message) {}); err != nil {
		t.Fatal(err)
	}
	address := "127.0.0.1:0"
	for range 6 {
		bound, closeServer := startLoopback(t, s, address)
		address = bound
		c := dialLoopback(t, address, vsoaclient.Option{PingInterval: 1, PingTurbo: 25})
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		closeServer()
	}
	deadline := time.Now().Add(time.Second)
	for {
		buf := make([]byte, 1<<20)
		stack := string(buf[:runtime.Stack(buf, true)])
		var active []string
		for _, fn := range []string{
			"client.(*Client).input(", "client.(*Client).qinput(",
			"client.(*Client).dispatchPublishes(", "client.(*Client).pingLoop(",
			"client.(*Client).pingTurboLoop(", "server.(*Server).runPublisher(",
			"server.(*Server).serveConn(", "server.(*Server).readQuick(",
		} {
			if strings.Contains(stack, fn) {
				active = append(active, fn)
			}
		}
		if len(active) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("SDK goroutines did not exit: %v", active)
		}
		runtime.Gosched()
	}
}

func TestPartialTCPWriteClosesOnlyThatStream(t *testing.T) {
	slow, peer := net.Pipe()
	t.Cleanup(func() { _ = slow.Close() })
	t.Cleanup(func() { _ = peer.Close() })
	stream := &streamConn{Conn: slow, writers: make(chan struct{}, 1)}
	errs := make(chan error, 1)
	go func() { errs <- writeStream(stream, []byte("partial-frame"), time.Now().Add(200*time.Millisecond)) }()
	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var prefix [1]byte
	if _, err := io.ReadFull(peer, prefix[:]); err != nil || prefix[0] != 'p' {
		t.Fatalf("partial frame prefix = %v, %q", err, prefix)
	}
	if err := resultWithin(t, errs); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("partial write error = %v", err)
	}
	if _, err := peer.Read(prefix[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("partial frame stream still open: %v", err)
	}

	healthy, other := net.Pipe()
	t.Cleanup(func() { _ = healthy.Close() })
	t.Cleanup(func() { _ = other.Close() })
	otherStream := &streamConn{Conn: healthy, writers: make(chan struct{}, 1)}
	go func() { errs <- writeStream(otherStream, []byte("healthy"), time.Now().Add(time.Second)) }()
	var payload [7]byte
	if err := other.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(other, payload[:]); err != nil || string(payload[:]) != "healthy" {
		t.Fatalf("other stream = %v, %q", err, payload)
	}
	if err := resultWithin(t, errs); err != nil {
		t.Fatal(err)
	}
}

func TestQuickPublishInProgressDoesNotEscapeClosedRun(t *testing.T) {
	s := NewServer("fixture", Option{AutoAuth: true})
	enter := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	var n atomic.Int32
	if err := s.QuickPublish("/overlap", make(chan struct{}), func(m, _ *protocol.Message) {
		if n.Add(1) == 1 {
			close(enter)
			<-resume
			m.Data = []byte("old-run")
		} else {
			m.Data = []byte("new-run")
		}
	}); err != nil {
		t.Fatal(err)
	}
	address, stop := startLoopback(t, s, "127.0.0.1:0")
	c := dialLoopback(t, address, vsoaclient.Option{})
	old := make(chan string, 1)
	if err := c.Subscribe("/overlap", func(m *protocol.Message) { old <- string(m.Data) }); err != nil {
		t.Fatal(err)
	}
	if err := s.TriggerPublisher("overlap"); err != nil {
		t.Fatal(err)
	}
	resultWithin(t, enter)
	stop()

	address, _ = startLoopback(t, s, address)
	c = dialLoopback(t, address, vsoaclient.Option{})
	fresh := make(chan string, 2)
	if err := c.Subscribe("/overlap", func(m *protocol.Message) { fresh <- string(m.Data) }); err != nil {
		t.Fatal(err)
	}
	if err := s.TriggerPublisher("overlap"); err != nil {
		t.Fatal(err)
	}
	release()
	if got := resultWithin(t, fresh); got != "new-run" {
		t.Fatalf("new subscriber received a retired frame: %q", got)
	}
	select {
	case stale := <-old:
		t.Fatalf("old subscriber received after shutdown: %q", stale)
	default:
	}
}

func TestConcurrentRegistrationAndSubscriptions(t *testing.T) {
	s := NewServer("fixture", Option{AutoAuth: true})
	const stable = "/stable"
	if err := s.Publish(stable, make(chan struct{}), func(msg, _ *protocol.Message) {
		msg.Data = []byte("stable")
	}); err != nil {
		t.Fatal(err)
	}
	address, _ := startLoopback(t, s, "127.0.0.1:0")
	a := dialLoopback(t, address, vsoaclient.Option{})
	b := dialLoopback(t, address, vsoaclient.Option{})
	for i := range 16 {
		path := fmt.Sprintf("/registered-%d", i)
		start := make(chan struct{})
		errors := make(chan error, 2)
		stableFeed, newFeed := make(chan string, 1), make(chan string, 1)
		go func() {
			<-start
			errors <- a.Subscribe(stable, func(m *protocol.Message) { stableFeed <- string(m.Data) })
		}()
		go func() {
			<-start
			errors <- s.Publish(path, make(chan struct{}), func(msg, _ *protocol.Message) { msg.Data = []byte(path) })
		}()
		close(start)
		for range 2 {
			if err := resultWithin(t, errors); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.Subscribe(path, func(m *protocol.Message) { newFeed <- string(m.Data) }); err != nil {
			t.Fatal(err)
		}
		if err := s.TriggerPublisher(stable); err != nil {
			t.Fatal(err)
		}
		if err := s.TriggerPublisher(path); err != nil {
			t.Fatal(err)
		}
		if got := resultWithin(t, stableFeed); got != "stable" {
			t.Fatalf("stable subscription payload = %q", got)
		}
		if got := resultWithin(t, newFeed); got != path {
			t.Fatalf("new subscription got %q, want %q", got, path)
		}
	}
}
