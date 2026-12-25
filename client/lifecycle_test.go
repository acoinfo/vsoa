package client_test

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoinfo/vsoa/client"
	"github.com/acoinfo/vsoa/protocol"
)

const testLimit = 2 * time.Second

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testLimit):
		t.Fatal("timed out waiting for peer or callback")
		var zero T
		return zero
	}
}

func testClient(t *testing.T, option client.Option) *client.Client {
	t.Helper()
	if option.ConnectTimeout == 0 {
		option.ConnectTimeout = testLimit
	}
	if option.OnConnect == nil {
		option.OnConnect = func(*client.Client) {}
	}
	if option.OnDisconnect == nil {
		option.OnDisconnect = func(*client.Client) {}
	}
	c := client.NewClient(option)
	t.Cleanup(func() { _ = c.Delete() })
	return c
}

func peerListener(t *testing.T) *net.TCPListener {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

func acceptPeer(t *testing.T, ln *net.TCPListener) net.Conn {
	t.Helper()
	if err := ln.SetDeadline(time.Now().Add(testLimit)); err != nil {
		t.Fatal(err)
	}
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(testLimit)); err != nil {
		t.Fatal(err)
	}
	return conn
}

func readFrame(t *testing.T, conn net.Conn) *protocol.Message {
	t.Helper()
	m := protocol.NewMessage()
	if err := m.Decode(conn); err != nil {
		t.Fatal(err)
	}
	return m
}

func encodeFrame(t *testing.T, m *protocol.Message, quick protocol.QuickChannelFlag) []byte {
	t.Helper()
	frame, err := m.Encode(quick)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func writeFrames(t *testing.T, conn net.Conn, messages ...*protocol.Message) {
	t.Helper()
	var frames []byte
	for _, m := range messages {
		frames = append(frames, encodeFrame(t, m, protocol.ChannelNormal)...)
	}
	if _, err := conn.Write(frames); err != nil {
		t.Fatal(err)
	}
}

func replyTo(req *protocol.Message) *protocol.Message {
	reply := req.CloneHeader()
	reply.SetReply(true)
	return reply
}

func publishFrame(url string, payload []byte) *protocol.Message {
	m := protocol.NewMessage()
	m.SetMessageType(protocol.TypePublish)
	m.URL = []byte(url)
	m.Data = payload
	return m
}

func connectAsync(c *client.Client, addr string) <-chan error {
	result := make(chan error, 1)
	go func() {
		_, err := c.Connect("vsoa", addr)
		result <- err
	}()
	return result
}

func acceptHandshake(t *testing.T, ln *net.TCPListener) (net.Conn, *protocol.Message) {
	t.Helper()
	conn := acceptPeer(t, ln)
	req := readFrame(t, conn)
	if !req.IsServInfo() {
		t.Fatalf("first frame = %s", req.MessageTypeText())
	}
	return conn, req
}

func confirmHandshake(t *testing.T, conn net.Conn, req *protocol.Message, uid uint32) {
	t.Helper()
	reply := replyTo(req)
	protocol.ServInfoResParam{Info: "peer"}.NewGoodMessage(protocol.ServInfoResAsJSON, reply, uid)
	writeFrames(t, conn, reply)
}

func TestCloseCancelsHandshakeAndAllowsExplicitConnect(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		name := "Close"
		if deleting {
			name = "Delete"
		}
		t.Run(name, func(t *testing.T) {
			ln := peerListener(t)
			c := testClient(t, client.Option{AutoReconnect: true, ConnectTimeout: 10 * time.Second})
			first := connectAsync(c, ln.Addr().String())
			conn, _ := acceptHandshake(t, ln)

			premature := c.Go("/early", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage(), nil, nil)
			if call := receive(t, premature.Done); !errors.Is(call.Error, client.ErrUnAuthed) {
				t.Fatalf("call during handshake = %v, want ErrUnAuthed", call.Error)
			}
			if err := receive(t, connectAsync(c, ln.Addr().String())); err == nil {
				t.Fatal("second connect replaced the current cycle")
			}
			var err error
			if deleting {
				err = c.Delete()
			} else {
				err = c.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := receive(t, first); !errors.Is(err, client.ErrShutdown) {
				t.Fatalf("canceled Connect = %v", err)
			}
			if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("peer did not receive EOF without application data: %v", err)
			}
			if deleting {
				if _, err := c.Connect("vsoa", ln.Addr().String()); !errors.Is(err, client.ErrShutdown) {
					t.Fatalf("Connect after Delete = %v", err)
				}
				return
			}
			if err := c.Close(); !errors.Is(err, client.ErrShutdown) {
				t.Fatalf("repeated Close = %v", err)
			}
			next := connectAsync(c, ln.Addr().String())
			conn, req := acceptHandshake(t, ln)
			confirmHandshake(t, conn, req, 12)
			if err := receive(t, next); err != nil || c.GetUid() != 12 {
				t.Fatalf("explicit reconnect = %v, uid %d", err, c.GetUid())
			}
		})
	}
}

func TestPublishCallbackCanCallRPC(t *testing.T) {
	ln := peerListener(t)
	c := testClient(t, client.Option{})
	connected := connectAsync(c, ln.Addr().String())
	conn, hello := acceptHandshake(t, ln)
	confirmHandshake(t, conn, hello, 1)
	if err := receive(t, connected); err != nil {
		t.Fatal(err)
	}

	result := make(chan string, 1)
	sub := make(chan error, 1)
	go func() {
		sub <- c.Subscribe("/topic", func(m *protocol.Message) {
			r, err := c.Call("/nested", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage())
			if err != nil {
				result <- err.Error()
				return
			}
			result <- string(m.Data) + "/" + string(r.Data)
		})
	}()
	req := readFrame(t, conn)
	writeFrames(t, conn, replyTo(req), publishFrame("/topic", []byte("unique-first-frame")))
	if err := receive(t, sub); err != nil {
		t.Fatal(err)
	}
	nested := readFrame(t, conn)
	if string(nested.URL) != "/nested" {
		t.Fatalf("RPC URL = %q", nested.URL)
	}
	reply := replyTo(nested)
	reply.Data = []byte("nested-reply")
	writeFrames(t, conn, reply)
	if got := receive(t, result); got != "unique-first-frame/nested-reply" {
		t.Fatalf("callback = %q", got)
	}
}

func TestQuickPublishKeepsDatagramBoundaries(t *testing.T) {
	ln := peerListener(t)
	udp, err := net.ListenUDP("udp", (*net.UDPAddr)(ln.Addr().(*net.TCPAddr)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp.Close() })
	if err := udp.SetWriteBuffer(protocol.MaxQMessageLength); err != nil {
		t.Fatal(err)
	}
	c := testClient(t, client.Option{})
	connected := connectAsync(c, ln.Addr().String())
	conn, hello := acceptHandshake(t, ln)
	confirmHandshake(t, conn, hello, 7)
	if err := receive(t, connected); err != nil {
		t.Fatal(err)
	}
	got := make(chan []byte, 2)
	sub := make(chan error, 1)
	go func() { sub <- c.Subscribe("/quick", func(m *protocol.Message) { got <- m.Data }) }()
	writeFrames(t, conn, replyTo(readFrame(t, conn)))
	if err := receive(t, sub); err != nil {
		t.Fatal(err)
	}
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(hello.TunID())}
	large := bytes.Repeat([]byte{0x42}, 20*1024)
	for _, data := range [][]byte{large, []byte("small")} {
		frame := encodeFrame(t, publishFrame("/quick", data), protocol.ChannelQuick)
		if _, err := udp.WriteToUDP(frame, addr); err != nil {
			t.Fatal(err)
		}
	}
	seen := make(map[string]bool)
	for range 2 {
		seen[string(receive(t, got))] = true
	}
	if !seen[string(large)] || !seen["small"] {
		t.Fatal("received payloads did not match both datagrams")
	}
}

func TestLossCompletesCallsAndReconnectsOnce(t *testing.T) {
	for _, automatic := range []bool{true, false} {
		for _, loss := range []string{"TCP", "UDP", "both"} {
			t.Run(fmt.Sprintf("%s/auto=%t", loss, automatic), func(t *testing.T) {
				ln := peerListener(t)
				up := make(chan uint32, 4)
				down := make(chan struct{}, 4)
				c := testClient(t, client.Option{
					AutoReconnect: automatic, ReconnectInterval: 10 * time.Millisecond,
					OnConnect:    func(c *client.Client) { up <- c.GetUid() },
					OnDisconnect: func(*client.Client) { down <- struct{}{} },
				})
				first := connectAsync(c, ln.Addr().String())
				peer, hello := acceptHandshake(t, ln)
				confirmHandshake(t, peer, hello, 1)
				if err := receive(t, first); err != nil {
					t.Fatal(err)
				}
				if uid := receive(t, up); uid != 1 {
					t.Fatalf("connected uid = %d", uid)
				}
				done := make(chan *client.Call, 2)
				for cycle := uint32(1); cycle <= 2; cycle++ {
					q := c.QConn
					old := c.Go("/slow", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage(), nil, done)
					req := readFrame(t, peer)
					if string(req.URL) != "/slow" {
						t.Fatalf("sent %q", req.URL)
					}
					if loss != "TCP" {
						if err := q.Close(); err != nil {
							t.Fatal(err)
						}
					}
					if loss != "UDP" {
						_ = peer.Close()
					}
					if got := receive(t, done); got != old || !errors.Is(got.Error, client.ErrShutdown) {
						t.Fatalf("old call completion = %p, %v", got, got.Error)
					}
					receive(t, down)
					var manual <-chan error
					if !automatic {
						if !c.IsShutdown() || c.IsAuthed() {
							t.Fatal("passive loss did not clear authentication")
						}
						if err := ln.SetDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
							t.Fatal(err)
						}
						if extra, err := ln.Accept(); !errors.Is(err, os.ErrDeadlineExceeded) {
							if extra != nil {
								_ = extra.Close()
							}
							t.Fatalf("dial after loss with auto-reconnect disabled: %v", err)
						}
						manual = connectAsync(c, ln.Addr().String())
					}
					peer, hello = acceptHandshake(t, ln)
					confirmHandshake(t, peer, hello, cycle+1)
					if manual != nil {
						if err := receive(t, manual); err != nil {
							t.Fatal(err)
						}
					}
					if uid := receive(t, up); uid != cycle+1 {
						t.Fatalf("reconnect uid = %d", uid)
					}
					next := c.Go("/new", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage(), nil, done)
					req = readFrame(t, peer)
					if string(req.URL) != "/new" {
						t.Fatalf("new peer received old request %q", req.URL)
					}
					r := replyTo(req)
					r.SetStatusType(protocol.StatusNoPermissions)
					r.Data = []byte("new-peer")
					writeFrames(t, peer, r)
					if got := receive(t, done); got != next || got.Error == nil ||
						got.Reply.StatusType() != protocol.StatusNoPermissions || string(got.Reply.Data) != "new-peer" {
						t.Fatalf("new call completion = %+v", got)
					}
				}
				select {
				case <-down:
					t.Fatal("duplicate disconnect notification")
				case <-done:
					t.Fatal("duplicate call completion")
				default:
				}
			})
		}
	}
}

func TestImmediateLossLetsOnConnectReturnBeforeDisconnect(t *testing.T) {
	ln := peerListener(t)
	first := make(chan error, 1)
	events := make(chan string, 2)
	c := testClient(t, client.Option{
		AutoReconnect: true, ReconnectInterval: 20 * time.Millisecond,
		OnConnect: func(c *client.Client) {
			first <- c.Subscribe("/topic", func(*protocol.Message) {})
			events <- "connected"
		},
		OnDisconnect: func(c *client.Client) {
			if err := c.Delete(); err != nil {
				events <- err.Error()
				return
			}
			events <- "disconnected"
		},
	})
	connected := connectAsync(c, ln.Addr().String())
	conn, hello := acceptHandshake(t, ln)
	confirmHandshake(t, conn, hello, 1)
	if err := receive(t, connected); err != nil {
		t.Fatal(err)
	}
	if req := readFrame(t, conn); !req.IsSubscribe() {
		t.Fatalf("OnConnect sent %v", req.MessageType())
	}
	_ = conn.Close()
	if err := receive(t, first); !errors.Is(err, client.ErrShutdown) {
		t.Fatalf("interrupted subscription = %v", err)
	}
	if a, b := receive(t, events), receive(t, events); a != "connected" || b != "disconnected" {
		t.Fatalf("callback order = %q, %q", a, b)
	}
	if err := receive(t, connectAsync(c, ln.Addr().String())); !errors.Is(err, client.ErrShutdown) {
		t.Fatalf("explicit Connect after callback Delete = %v", err)
	}
}

func TestPingLossStopsWithoutAutoReconnect(t *testing.T) {
	ln := peerListener(t)
	down := make(chan struct{}, 2)
	c := testClient(t, client.Option{
		PingInterval: 1, PingTimeout: 1, PingLost: 1, PingTurbo: 25,
		OnDisconnect: func(*client.Client) { down <- struct{}{} },
	})
	connected := connectAsync(c, ln.Addr().String())
	conn, hello := acceptHandshake(t, ln)
	confirmHandshake(t, conn, hello, 1)
	if err := receive(t, connected); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var heartbeat, turbo bool
	for !heartbeat || !turbo {
		req := readFrame(t, conn)
		switch {
		case req.IsPingEcho():
			heartbeat = true
		case req.IsNoop():
			turbo = true
		default:
			t.Fatalf("unexpected heartbeat frame type %v", req.MessageType())
		}
	}
	receive(t, down)
	if c.IsAuthed() || !c.IsShutdown() {
		t.Fatal("heartbeat loss left client authenticated")
	}
}

func TestTLSHandshakeCanBeCanceled(t *testing.T) {
	ln := peerListener(t)
	c := testClient(t, client.Option{TLSConfig: &tls.Config{ServerName: "localhost"}, ConnectTimeout: 10 * time.Second})
	connected := connectAsync(c, ln.Addr().String())
	conn := acceptPeer(t, ln)
	if _, err := io.ReadFull(conn, make([]byte, 5)); err != nil {
		t.Fatalf("read TLS record: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, connected); !errors.Is(err, client.ErrShutdown) {
		t.Fatalf("Connect after closing TLS handshake = %v", err)
	}
}

func TestQuickCallbackCanOutliveItsConnection(t *testing.T) {
	ln := peerListener(t)
	udp, err := net.ListenUDP("udp", (*net.UDPAddr)(ln.Addr().(*net.TCPAddr)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp.Close() })
	up := make(chan uint32, 2)
	c := testClient(t, client.Option{
		AutoReconnect: true, ReconnectInterval: 10 * time.Millisecond,
		OnConnect: func(c *client.Client) { up <- c.GetUid() },
	})
	connected := connectAsync(c, ln.Addr().String())
	peer, hello := acceptHandshake(t, ln)
	confirmHandshake(t, peer, hello, 1)
	if err := receive(t, connected); err != nil {
		t.Fatal(err)
	}
	receive(t, up)
	entered := make(chan struct{})
	release := make(chan struct{})
	released := sync.OnceFunc(func() { close(release) })
	t.Cleanup(released)
	exited := make(chan struct{})
	sub := make(chan error, 1)
	go func() {
		sub <- c.Subscribe("/quick", func(*protocol.Message) {
			close(entered)
			<-release
			close(exited)
		})
	}()
	writeFrames(t, peer, replyTo(readFrame(t, peer)))
	if err := receive(t, sub); err != nil {
		t.Fatal(err)
	}
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(hello.TunID())}
	if _, err := udp.WriteToUDP(encodeFrame(t, publishFrame("/quick", []byte("old")), protocol.ChannelQuick), addr); err != nil {
		t.Fatal(err)
	}
	receive(t, entered)
	_ = peer.Close()
	next, hello := acceptHandshake(t, ln)
	confirmHandshake(t, next, hello, 2)
	if uid := receive(t, up); uid != 2 {
		t.Fatalf("new uid = %d", uid)
	}
	released()
	receive(t, exited)
	first := make(chan string, 1)
	go func() {
		sub <- c.Subscribe("/quick", func(m *protocol.Message) { first <- string(m.Data) })
	}()
	writeFrames(t, next, replyTo(readFrame(t, next)), publishFrame("/quick", []byte("first-from-new-peer")))
	if err := receive(t, sub); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, first); got != "first-from-new-peer" {
		t.Fatalf("first publication after resubscription = %q", got)
	}
	call := c.Go("/new", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage(), nil, nil)
	res := replyTo(readFrame(t, next))
	res.Data = []byte("after-old-loop")
	writeFrames(t, next, res)
	if got := receive(t, call.Done); got.Error != nil || string(got.Reply.Data) != "after-old-loop" {
		t.Fatalf("RPC after releasing old callback = %+v", got)
	}
}

func TestReconnectLooksUpOriginalServiceName(t *testing.T) {
	a, b := peerListener(t), peerListener(t)
	position, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = position.Close() })
	up := make(chan uint32, 2)
	down := make(chan struct{}, 2)
	c := testClient(t, client.Option{
		AutoReconnect: true, ReconnectInterval: 20 * time.Millisecond,
		OnConnect:    func(c *client.Client) { up <- c.GetUid() },
		OnDisconnect: func(*client.Client) { down <- struct{}{} },
	})
	if err := c.SetPosition(position.LocalAddr().String()); err != nil {
		t.Fatal(err)
	}
	connected := make(chan error, 1)
	go func() {
		_, err := c.Connect("VSOA_URL", "vsoa://named-service")
		connected <- err
	}()
	replyPosition := func(listener *net.TCPListener) {
		t.Helper()
		if err := position.SetReadDeadline(time.Now().Add(testLimit)); err != nil {
			t.Fatal(err)
		}
		var buf [1024]byte
		n, remote, err := position.ReadFromUDP(buf[:])
		if err != nil {
			t.Fatal(err)
		}
		if string(buf[:n]) != `{"name":"named-service"}` {
			t.Fatalf("looked up %q", buf[:n])
		}
		addr := listener.Addr().(*net.TCPAddr)
		if _, err := position.WriteToUDP([]byte(fmt.Sprintf(`{"addr":"127.0.0.1","port":%d}`, addr.Port)), remote); err != nil {
			t.Fatal(err)
		}
	}
	replyPosition(a)
	peer, hello := acceptHandshake(t, a)
	confirmHandshake(t, peer, hello, 1)
	if err := receive(t, connected); err != nil {
		t.Fatal(err)
	}
	receive(t, up)
	_ = peer.Close()
	receive(t, down)
	replyPosition(b)
	peer, hello = acceptHandshake(t, b)
	confirmHandshake(t, peer, hello, 2)
	if uid := receive(t, up); uid != 2 {
		t.Fatalf("replacement peer did not handshake: uid %d", uid)
	}
	call := c.Go("/new", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage(), nil, nil)
	reply := replyTo(readFrame(t, peer))
	reply.Data = []byte("from-new-address")
	writeFrames(t, peer, reply)
	if got := receive(t, call.Done); got.Error != nil || string(got.Reply.Data) != "from-new-address" {
		t.Fatalf("replacement peer RPC = %+v", got)
	}
	_ = peer.Close()
	receive(t, down)
	var buf [1024]byte
	if _, _, err := position.ReadFromUDP(buf[:]); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := position.SetReadDeadline(time.Now().Add(600 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, _, err := position.ReadFromUDP(buf[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("position lookup after Close: %s, %v", buf[:n], err)
	}
}

func TestRejectedSubscriptionPreservesPreviousCallback(t *testing.T) {
	ln := peerListener(t)
	c := testClient(t, client.Option{})
	connected := connectAsync(c, ln.Addr().String())
	conn, hello := acceptHandshake(t, ln)
	confirmHandshake(t, conn, hello, 1)
	if err := receive(t, connected); err != nil {
		t.Fatal(err)
	}
	events := make(chan string, 3)
	sub := make(chan error, 1)
	install := func(name string, status protocol.StatusType, payload string) {
		t.Helper()
		go func() {
			sub <- c.Subscribe("/topic", func(m *protocol.Message) {
				events <- name + ":" + string(m.Data)
			})
		}()
		res := replyTo(readFrame(t, conn))
		res.SetStatusType(status)
		writeFrames(t, conn, res, publishFrame("/topic", []byte(payload)))
		if err := receive(t, sub); (err == nil) != (status == protocol.StatusSuccess) {
			t.Fatalf("subscribe status %v produced error %v", status, err)
		}
	}
	install("rejected", protocol.StatusNoPermissions, "ignored")
	install("current", protocol.StatusSuccess, "first")
	if got := receive(t, events); got != "current:first" {
		t.Fatalf("first accepted delivery = %q", got)
	}
	install("replacement", protocol.StatusNoPermissions, "existing")
	if got := receive(t, events); got != "current:existing" {
		t.Fatalf("rejected replacement delivery = %q", got)
	}
	go func() {
		sub <- c.Subscribe("/topic/", func(m *protocol.Message) {
			events <- "prefix:" + string(m.Data)
		})
	}()
	writeFrames(t, conn, replyTo(readFrame(t, conn)))
	if err := receive(t, sub); err != nil {
		t.Fatal(err)
	}
	go func() { sub <- c.UnSubscribe("/topic/") }()
	writeFrames(t, conn, replyTo(readFrame(t, conn)), publishFrame("/topic", []byte("after-prefix-removal")))
	if err := receive(t, sub); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, events); got != "current:after-prefix-removal" {
		t.Fatalf("exact subscription after prefix removal = %q", got)
	}

}

func TestPublishQueueOverloadKeepsRepliesAndAcceptedOrder(t *testing.T) {
	ln := peerListener(t)
	var disconnects atomic.Int32
	c := testClient(t, client.Option{
		OnDisconnect: func(*client.Client) { disconnects.Add(1) },
	})
	var logs lockedLog
	writer := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(writer) })

	connected := connectAsync(c, ln.Addr().String())
	peer, hello := acceptHandshake(t, ln)
	confirmHandshake(t, peer, hello, 1)
	if err := receive(t, connected); err != nil {
		t.Fatal(err)
	}
	enter := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	seen := make(chan string, 70)
	end := make(chan error, 1)
	sub := make(chan error, 1)
	go func() {
		sub <- c.Subscribe("/queue", func(m *protocol.Message) {
			if string(m.Data) == "block" {
				close(enter)
				<-release
				_, err := c.Call("/reentry", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage())
				end <- err
				return
			}
			seen <- string(m.Data)
		})
	}()
	writeFrames(t, peer, replyTo(readFrame(t, peer)), publishFrame("/queue", []byte("block")))
	if err := receive(t, sub); err != nil {
		t.Fatal(err)
	}
	receive(t, enter)
	burst := make([]*protocol.Message, 0, 66)
	for i := range 66 {
		burst = append(burst, publishFrame("/queue", []byte(strconv.Itoa(i))))
	}
	writeFrames(t, peer, burst...)
	call := c.Go("/inflight", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage(), nil, nil)
	req := readFrame(t, peer)
	if string(req.URL) != "/inflight" {
		t.Fatalf("first RPC got %q", req.URL)
	}
	writeFrames(t, peer, replyTo(req))
	if result := receive(t, call.Done); result.Error != nil {
		t.Fatal(result.Error)
	}
	if got := logs.count("client publish queue full"); got != 2 {
		t.Fatalf("overload logs = %d, want 2", got)
	}
	unblock()
	req = readFrame(t, peer)
	if string(req.URL) != "/reentry" {
		t.Fatalf("callback RPC got %q", req.URL)
	}
	writeFrames(t, peer, replyTo(req))
	if err := receive(t, end); err != nil {
		t.Fatal(err)
	}
	for i := range 64 {
		if got := receive(t, seen); got != strconv.Itoa(i) {
			t.Fatalf("dispatch at index %d = %q", i, got)
		}
	}
	writeFrames(t, peer, publishFrame("/queue", []byte("after-overload")))
	if got := receive(t, seen); got != "after-overload" || disconnects.Load() != 0 {
		t.Fatalf("after overload = %q, disconnects %d", got, disconnects.Load())
	}
}

type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(data)
}

func (l *lockedLog) count(needle string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.buf.String(), needle)
}

func TestRegulatorCanRestartFromCallbackAndRejectsRetiredSlotSample(t *testing.T) {
	ln := peerListener(t)
	c := testClient(t, client.Option{})
	connected := connectAsync(c, ln.Addr().String())
	peer, hello := acceptHandshake(t, ln)
	confirmHandshake(t, peer, hello, 1)
	if err := receive(t, connected); err != nil {
		t.Fatal(err)
	}
	entered, proceed, barrier := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	t.Cleanup(release)
	result := make(chan string, 2)
	status := make(chan error, 1)
	subscribe := func(path string, cb func(*protocol.Message)) {
		t.Helper()
		go func() { status <- c.Subscribe(path, cb) }()
		writeFrames(t, peer, replyTo(readFrame(t, peer)))
		if err := receive(t, status); err != nil {
			t.Fatal(err)
		}
	}
	subscribe("/topic", func(*protocol.Message) {
		close(entered)
		<-proceed
	})
	subscribe("/barrier", func(*protocol.Message) { close(barrier) })
	if err := c.Slot("/topic", func(m *protocol.Message) { result <- string(m.Data) }); err != nil {
		t.Fatal(err)
	}
	if err := c.StartRegulator(5 * time.Millisecond); err != nil {
		t.Fatal(err)
	}

	writeFrames(t, peer, publishFrame("/topic", []byte("old")))
	receive(t, entered)
	go func() { status <- c.UnSubscribe("/topic") }()
	writeFrames(t, peer, replyTo(readFrame(t, peer)))
	if err := receive(t, status); err != nil {
		t.Fatal(err)
	}
	subscribe("/topic", func(*protocol.Message) {})
	if err := c.Slot("/topic", func(m *protocol.Message) {
		if err := c.StopRegulator(); err != nil {
			result <- err.Error()
			return
		}
		if err := c.StartRegulator(5 * time.Millisecond); err != nil {
			result <- err.Error()
			return
		}
		result <- string(m.Data)
	}); err != nil {
		t.Fatal(err)
	}
	release()
	writeFrames(t, peer, publishFrame("/barrier", nil))
	receive(t, barrier)
	select {
	case stale := <-result:
		t.Fatalf("retired slot delivered %q", stale)
	case <-time.After(30 * time.Millisecond):
	}
	for _, data := range []string{"new", "after-restart"} {
		writeFrames(t, peer, publishFrame("/topic", []byte(data)))
		if got := receive(t, result); got != data {
			t.Fatalf("regulator delivered %q, want %q", got, data)
		}
	}
}

func TestConcurrentCloseStopsRetryAfterHandshakeRejection(t *testing.T) {
	ln := peerListener(t)
	up := make(chan struct{}, 1)
	c := testClient(t, client.Option{
		AutoReconnect: true, ReconnectInterval: 150 * time.Millisecond,
		OnConnect: func(*client.Client) { up <- struct{}{} },
	})
	first := connectAsync(c, ln.Addr().String())
	conn, req := acceptHandshake(t, ln)
	res := replyTo(req)
	protocol.ServInfoResParam{}.NewErrMessage(res)
	writeFrames(t, conn, res)
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("rejected handshake was not closed: %v", err)
	}
	closed := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			closed <- c.Close()
		}()
	}
	close(start)
	a, b := receive(t, closed), receive(t, closed)
	if a == nil {
		a, b = b, a
	}
	if !errors.Is(a, client.ErrShutdown) || b != nil {
		t.Fatalf("concurrent Close results = %v, %v", a, b)
	}
	if err := receive(t, first); !errors.Is(err, client.ErrShutdown) {
		t.Fatalf("Connect retry result = %v", err)
	}
	if err := ln.SetDeadline(time.Now().Add(350 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if extra, err := ln.Accept(); !errors.Is(err, os.ErrDeadlineExceeded) {
		if extra != nil {
			_ = extra.Close()
		}
		t.Fatalf("unexpected dial after Close: %v", err)
	}
	select {
	case <-up:
		t.Fatal("rejected handshake invoked OnConnect")
	default:
	}
}

func TestQuickBurstDoesNotBlockTCPInFlightOrCallbackRPC(t *testing.T) {
	ln := peerListener(t)
	udp, err := net.ListenUDP("udp", (*net.UDPAddr)(ln.Addr().(*net.TCPAddr)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp.Close() })
	c := testClient(t, client.Option{})
	connected := connectAsync(c, ln.Addr().String())
	conn, hello := acceptHandshake(t, ln)
	confirmHandshake(t, conn, hello, 3)
	if err := receive(t, connected); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	seen := make(chan string, 8)
	sub := make(chan error, 1)
	reentry := make(chan error, 1)
	go func() {
		sub <- c.Subscribe("/quick", func(m *protocol.Message) {
			if string(m.Data) == "block" {
				close(entered)
				<-release
				_, err := c.Call("/reentry-quick", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage())
				reentry <- err
				return
			}
			seen <- string(m.Data)
		})
	}()
	writeFrames(t, conn, replyTo(readFrame(t, conn)))
	if err := receive(t, sub); err != nil {
		t.Fatal(err)
	}
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(hello.TunID())}
	publish := func(value string) {
		t.Helper()
		frame := encodeFrame(t, publishFrame("/quick", []byte(value)), protocol.ChannelQuick)
		if _, err := udp.WriteToUDP(frame, addr); err != nil {
			t.Fatal(err)
		}
	}
	publish("block")
	receive(t, entered)
	for i := range 8 {
		publish(strconv.Itoa(i))
	}
	call := c.Go("/in-flight", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage(), nil, nil)
	req := readFrame(t, conn)
	if string(req.URL) != "/in-flight" {
		t.Fatalf("first RPC = %q", req.URL)
	}
	writeFrames(t, conn, replyTo(req))
	if result := receive(t, call.Done); result.Error != nil {
		t.Fatal(result.Error)
	}
	unblock()
	req = readFrame(t, conn)
	if string(req.URL) != "/reentry-quick" {
		t.Fatalf("reentry RPC = %q", req.URL)
	}
	writeFrames(t, conn, replyTo(req))
	if err := receive(t, reentry); err != nil {
		t.Fatal(err)
	}
	got := make(map[string]bool)
	for range 8 {
		got[receive(t, seen)] = true
	}
	for i := range 8 {
		if !got[strconv.Itoa(i)] {
			t.Fatalf("quick frame %d missing from burst", i)
		}
	}
	if !c.IsAuthed() {
		t.Fatal("quick burst disconnected the client")
	}
}
