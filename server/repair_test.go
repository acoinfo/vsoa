package server

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	vsoaclient "github.com/acoinfo/vsoa/client"
	"github.com/acoinfo/vsoa/protocol"
)

func TestSubscriptionSpellingKeepsIndependentWireDelivery(t *testing.T) {
	for _, first := range []string{"/topic", "/topic/"} {
		t.Run(first, func(t *testing.T) {
			s := NewServer("fixture", Option{AutoAuth: true})
			for _, path := range []string{"/topic/", "/topic/child"} {
				var n int
				if err := s.Publish(path, make(chan struct{}), func(msg, _ *protocol.Message) {
					n++
					msg.Data = []byte(path + ":" + strconv.Itoa(n))
				}); err != nil {
					t.Fatal(err)
				}
			}
			address, _ := startLoopback(t, s, "127.0.0.1:0")
			control := rawSubscriber(t, address)
			setSubscription(t, control, "/", protocol.TypeSubscribe)
			peer := rawSubscriber(t, address)
			setSubscription(t, peer, "/topic/", protocol.TypeSubscribe)
			setSubscription(t, peer, "/topic", protocol.TypeSubscribe)
			setSubscription(t, peer, first, protocol.TypeUnsubscribe)

			second, path := "/topic", "/topic/"
			if first == "/topic" {
				second, path = "/topic/", "/topic/child"
			}
			publish := func(n string, expectPeer bool) {
				t.Helper()
				if err := s.TriggerPublisher(path); err != nil {
					t.Fatal(err)
				}
				want := path + ":" + n
				for _, conn := range []net.Conn{control, peer} {
					if err := conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
						t.Fatal(err)
					}
					frame := protocol.NewMessage()
					err := frame.Decode(conn)
					if conn == peer && !expectPeer {
						if !errors.Is(err, os.ErrDeadlineExceeded) {
							t.Fatalf("retired subscription received %q, err %v", frame.Data, err)
						}
					} else if err != nil || string(frame.Data) != want {
						t.Fatalf("expected %q, got data %q, err %v", want, frame.Data, err)
					}
					_ = conn.SetReadDeadline(time.Now().Add(time.Second))
				}
			}
			publish("1", true)
			setSubscription(t, peer, second, protocol.TypeUnsubscribe)
			publish("2", false)

			// Opposite spelling is accepted when only one corresponding subscription exists.
			setSubscription(t, peer, "/topic/", protocol.TypeSubscribe)
			setSubscription(t, peer, "/topic", protocol.TypeUnsubscribe)
			publish("3", false)
			setSubscription(t, peer, "/topic", protocol.TypeSubscribe)
			setSubscription(t, peer, "/topic/", protocol.TypeUnsubscribe)
			publish("4", false)
		})
	}
}

func TestQuickSubscriptionsFollowCurrentRoutesAndWireNames(t *testing.T) {
	s := NewServer("fixture", Option{AutoAuth: true})
	if err := s.QuickPublish("/q/", make(chan struct{}), func(*protocol.Message, *protocol.Message) {}); err != nil {
		t.Fatal(err)
	}
	address, _ := startLoopback(t, s, "127.0.0.1:0")
	rawUDP, rawTCP := subscribeQuickWire(t, address, "/q")
	withoutUDP := rawSubscriber(t, address)
	root := dialLoopback(t, address, vsoaclient.Option{})
	prefix := dialLoopback(t, address, vsoaclient.Option{})
	exact := dialLoopback(t, address, vsoaclient.Option{})
	all, byPrefix, byExact := make(chan string, 4), make(chan string, 4), make(chan string, 4)
	sub := func(c *vsoaclient.Client, path string, out chan<- string) {
		t.Helper()
		if err := c.Subscribe(path, func(m *protocol.Message) { out <- string(m.Data) }); err != nil {
			t.Fatal(err)
		}
	}
	sub(exact, "/q", byExact)
	if s.IsSubscribed("/q/child") {
		t.Fatal("exact parent subscription covered an unregistered child")
	}
	setSubscription(t, withoutUDP, "/", protocol.TypeSubscribe)
	sub(root, "/", all)
	sub(prefix, "/q/", byPrefix)
	var n int
	if err := s.QuickPublish("/q/child", make(chan struct{}), func(m, _ *protocol.Message) {
		n++
		m.Data = []byte(fmt.Sprintf("child-%d", n))
	}); err != nil {
		t.Fatal(err)
	}
	publish := func(want string, prefixDelivery bool) {
		t.Helper()
		if err := s.TriggerPublisher("/q/child"); err != nil {
			t.Fatal(err)
		}
		if got := resultWithin(t, all); got != want {
			t.Fatalf("root got %q, want %q", got, want)
		}
		if prefixDelivery {
			if got := resultWithin(t, byPrefix); got != want {
				t.Fatalf("prefix/child got %q, want %q", got, want)
			}
		}
		if err := rawUDP.SetReadDeadline(time.Now().Add(80 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if n, err := rawUDP.Read(make([]byte, protocol.MaxQMessageLength)); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("exact wire subscriber got %d bytes, err %v", n, err)
		}
		// Both peers stay usable, including the subscriber without a quick address.
		for _, peer := range []net.Conn{rawTCP, withoutUDP} {
			ping := protocol.NewMessage()
			ping.SetMessageType(protocol.TypePingEcho)
			if reply := rawFrame(t, peer, ping); !reply.IsPingEcho() {
				t.Fatalf("expected heartbeat reply, got %s", reply.MessageTypeText())
			}
		}
		select {
		case got := <-byExact:
			t.Fatalf("exact parent got child %q", got)
		case got := <-byPrefix:
			t.Fatalf("duplicate or retired delivery %q", got)
		case <-time.After(80 * time.Millisecond):
		}
	}
	publish("child-1", true)
	sub(prefix, "/q/child", byPrefix)
	publish("child-2", true)
	if err := prefix.UnSubscribe("/q/"); err != nil {
		t.Fatal(err)
	}
	publish("child-3", true)
	if err := prefix.UnSubscribe("/q/child"); err != nil {
		t.Fatal(err)
	}
	publish("child-4", false)
}

func subscribeQuickWire(t *testing.T, address, path string) (*net.UDPConn, net.Conn) {
	t.Helper()
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp.Close() })
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	hello := protocol.NewMessage()
	protocol.ServInfoReqParam{}.NewMessage(hello, udp.LocalAddr().String())
	if reply := rawFrame(t, conn, hello); reply.StatusType() != protocol.StatusSuccess {
		t.Fatalf("quick peer handshake: %s", reply.StatusTypeText())
	}
	setSubscription(t, conn, path, protocol.TypeSubscribe)
	return udp, conn
}

type delayedCloseConn struct {
	net.Conn
	entered chan struct{}
	release <-chan struct{}
}

func (c delayedCloseConn) Close() error {
	close(c.entered)
	<-c.release
	return c.Conn.Close()
}

func TestAsyncCloseServeExitAllowsImmediateSameAddressRestart(t *testing.T) {
	s := NewServer("fixture", Option{})
	t.Cleanup(func() { _ = s.Close() })
	if err := s.On("/echo", protocol.RpcMethodGet, func(req, res *protocol.Message) {
		res.Data = req.Data
	}); err != nil {
		t.Fatal(err)
	}
	address := "127.0.0.1:0"
	for round := range 21 {
		exited := make(chan error, 1)
		go func(addr string) { exited <- s.Serve(addr) }(address)
		deadline := time.Now().Add(time.Second)
		for {
			s.mu.RLock()
			ln, udp := s.ln, s.qln
			s.mu.RUnlock()
			if ln != nil && udp != nil {
				address = ln.Addr().String()
				break
			}
			select {
			case err := <-exited:
				t.Fatalf("round %d restart exited early: %v", round+1, err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("round %d did not start", round+1)
			}
			time.Sleep(time.Millisecond)
		}
		c := dialLoopback(t, address, vsoaclient.Option{})
		req := protocol.NewMessage()
		req.Data = []byte(strconv.Itoa(round + 1))
		reply, err := c.Call("/echo", protocol.TypeRPC, protocol.RpcMethodGet, req)
		if err != nil || !bytes.Equal(reply.Data, req.Data) {
			t.Fatalf("round %d RPC: %v, reply %+v", round+1, err, reply)
		}

		if round == 0 {
			// Hold the closer after it wakes Accept, while an owned connection is still open.
			conn, peer := net.Pipe()
			defer peer.Close()
			entered := make(chan struct{})
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			s.mu.Lock()
			s.clients[0] = &client{Conn: delayedCloseConn{Conn: conn, entered: entered, release: release}}
			s.mu.Unlock()
			go s.Close()
			resultWithin(t, entered)
			select {
			case err := <-exited:
				t.Fatalf("Serve returned before releasing its owned connection: %v", err)
			case <-time.After(35 * time.Millisecond):
			}
			unblock()
		} else {
			go s.Close()
		}
		if err := resultWithin(t, exited); !errors.Is(err, ErrServerClosed) {
			t.Fatalf("round %d Serve returned %v", round+1, err)
		}
	}
}

func TestOversizeRPCCompletesWithStatusAndKeepsConnection(t *testing.T) {
	s := NewServer("fixture", Option{})
	if err := s.On("/large", protocol.RpcMethodGet, func(_, res *protocol.Message) {
		res.Data = make([]byte, protocol.MaxMessageLength)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.On("/small", protocol.RpcMethodGet, func(_, res *protocol.Message) {
		res.Data = []byte("small-result")
	}); err != nil {
		t.Fatal(err)
	}
	address, _ := startLoopback(t, s, "127.0.0.1:0")
	c := dialLoopback(t, address, vsoaclient.Option{})
	done := make(chan *vsoaclient.Call, 2)
	large := c.Go("/large", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage(), nil, done)
	got := resultWithin(t, done)
	if got != large || got.Error == nil || got.Reply == nil || !got.Reply.IsReply() ||
		!got.Reply.IsRPC() || got.Reply.StatusType() != protocol.StatusNoMemory || len(got.Reply.Data) != 0 {
		t.Fatalf("oversized result: call %+v", got)
	}
	small := c.Go("/small", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage(), nil, done)
	if got := resultWithin(t, done); got != small || got.Error != nil || string(got.Reply.Data) != "small-result" {
		t.Fatalf("small RPC after oversized result: %+v", got)
	}
	select {
	case got := <-done:
		t.Fatalf("unexpected duplicate completion: %+v", got)
	default:
	}
}
