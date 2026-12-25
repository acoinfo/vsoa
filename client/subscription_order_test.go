package client_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/acoinfo/vsoa/client"
	"github.com/acoinfo/vsoa/protocol"
)

func TestConcurrentSubscriptionsFollowWireOrder(t *testing.T) {
	ln := peerListener(t)
	c := testClient(t, client.Option{PingInterval: 30})
	initial := connectAsync(c, ln.Addr().String())
	conn, hello := acceptHandshake(t, ln)
	confirmHandshake(t, conn, hello, 1)
	if err := receive(t, initial); err != nil {
		t.Fatal(err)
	}
	events := make(chan string, 4)
	start := func(path string, remove bool, begin <-chan struct{}) <-chan error {
		finished := make(chan error, 1)
		go func() {
			<-begin
			if remove {
				finished <- c.UnSubscribe(path)
			} else {
				finished <- c.Subscribe(path, func(m *protocol.Message) { events <- string(m.Data) })
			}
		}()
		return finished
	}
	begin := make(chan struct{})
	close(begin)
	control := start("/control", false, begin)
	writeFrames(t, conn, replyTo(readFrame(t, conn)))
	if err := receive(t, control); err != nil {
		t.Fatal(err)
	}
	subscribeLast, unsubscribeLast := 0, 0
	for round := 1; round <= 400; round++ {
		if err := conn.SetDeadline(time.Now().Add(testLimit)); err != nil {
			t.Fatal(err)
		}
		begin := make(chan struct{})
		sub := start("/topic", false, begin)
		unsub := start("/topic", true, begin)
		close(begin)
		first, second := readFrame(t, conn), readFrame(t, conn)
		if string(first.URL) != "/topic" || string(second.URL) != "/topic" ||
			first.IsSubscribe() == second.IsSubscribe() {
			t.Fatalf("round %d unexpected requests %s, %s", round, first.MessageTypeText(), second.MessageTypeText())
		}

		// Ordinary RPC can finish while both subscription replies are still held.
		if round == 1 {
			call := c.Go("/rpc", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage(), nil, nil)
			rpc := readFrame(t, conn)
			if !rpc.IsRPC() || string(rpc.URL) != "/rpc" {
				t.Fatalf("ordinary RPC was not written: %s %q", rpc.MessageTypeText(), rpc.URL)
			}
			respond := replyTo(rpc)
			respond.Data = []byte("parallel")
			writeFrames(t, conn, respond)
			if got := receive(t, call.Done); got.Error != nil || string(got.Reply.Data) != "parallel" {
				t.Fatalf("parallel RPC reply: %+v", got)
			}
		}
		writeFrames(t, conn, replyTo(first), replyTo(second))
		if err := receive(t, sub); err != nil {
			t.Fatal(err)
		}
		if err := receive(t, unsub); err != nil {
			t.Fatal(err)
		}
		live := fmt.Sprintf("topic-%d", round)
		fence := fmt.Sprintf("fence-%d", round)
		writeFrames(t, conn, publishFrame("/topic", []byte(live)), publishFrame("/control", []byte(fence)))
		want := fence
		if second.IsSubscribe() {
			subscribeLast++
			want = live
		} else {
			unsubscribeLast++
		}
		if got := receive(t, events); got != want {
			t.Fatalf("round %d: wire %s #%d then %s #%d, got %q, want %q",
				round, first.MessageTypeText(), first.SeqNo(), second.MessageTypeText(), second.SeqNo(), got, want)
		}
		if second.IsSubscribe() && receive(t, events) != fence {
			t.Fatalf("round %d missed the control publication", round)
		}
		if first.SeqNo() >= second.SeqNo() {
			t.Fatalf("round %d: wire order reversed accepted sequences %d and %d", round, first.SeqNo(), second.SeqNo())
		}
	}
	t.Logf("400 pairs, subscribe last %d and unsubscribe last %d", subscribeLast, unsubscribeLast)
}

func TestAlternateUnsubscribeWaitsForEarlierSpellingOutcome(t *testing.T) {
	for _, pendingPath := range []string{"/topic", "/topic/"} {
		for _, rejected := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q/rejected=%v", pendingPath, rejected), func(t *testing.T) {
				existing := "/topic"
				if pendingPath == existing {
					existing = "/topic/"
				}
				ln := peerListener(t)
				c := testClient(t, client.Option{})
				initial := connectAsync(c, ln.Addr().String())
				conn, hello := acceptHandshake(t, ln)
				confirmHandshake(t, conn, hello, 1)
				if err := receive(t, initial); err != nil {
					t.Fatal(err)
				}
				events, slots := make(chan string, 8), make(chan string, 4)
				add := func(path, label string) <-chan error {
					finished := make(chan error, 1)
					go func() {
						finished <- c.Subscribe(path, func(m *protocol.Message) {
							events <- label + ":" + string(m.Data)
						})
					}()
					return finished
				}
				for _, input := range []struct{ path, label string }{{"/control", "control"}, {existing, "original"}} {
					finished := add(input.path, input.label)
					writeFrames(t, conn, replyTo(readFrame(t, conn)))
					if err := receive(t, finished); err != nil {
						t.Fatal(err)
					}
				}
				if err := c.Slot(existing, func(m *protocol.Message) { slots <- string(m.Data) }); err != nil {
					t.Fatal(err)
				}
				if err := c.StartRegulator(5 * time.Millisecond); err != nil {
					t.Fatal(err)
				}

				older := add(pendingPath, "older")
				hold := replyTo(readFrame(t, conn))
				newer := make(chan error, 1)
				go func() { newer <- c.UnSubscribe(pendingPath) }()
				writeFrames(t, conn, replyTo(readFrame(t, conn)))
				if err := receive(t, newer); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-older:
					t.Fatalf("the first operation completed before its own reply: %v", err)
				default:
				}
				if rejected {
					hold.SetStatusType(protocol.StatusNoPermissions)
				} else {
					// The peer processed the older request already. It can still
					// send the independent topic before its held reply is read.
					writeFrames(t, conn, publishFrame(existing, []byte("before")), publishFrame("/control", []byte("before")))
					if got := receive(t, events); got != "original:before" {
						t.Fatalf("independent callback before earlier reply received %q", got)
					}
					if got := receive(t, events); got != "control:before" {
						t.Fatalf("control before earlier reply: %q", got)
					}
					if got := receive(t, slots); got != "before" {
						t.Fatalf("independent slot before earlier reply: %q", got)
					}
				}
				writeFrames(t, conn, hold, publishFrame(existing, []byte("kept")), publishFrame("/control", []byte("fence")))
				if err := receive(t, older); (err != nil) != rejected {
					t.Fatalf("earlier reply: %v", err)
				}
				if !rejected {
					if got := receive(t, events); got != "original:kept" {
						t.Fatalf("independent callback received %q", got)
					}
					if got := receive(t, slots); got != "kept" {
						t.Fatalf("independent slot received %q", got)
					}
				}
				if got := receive(t, events); got != "control:fence" {
					t.Fatalf("control publication: %q", got)
				}
				if rejected {
					select {
					case got := <-slots:
						t.Fatalf("compatibility unsubscribe left an active slot: %q", got)
					case <-time.After(30 * time.Millisecond):
					}
				}

				fresh := add(pendingPath, "fresh")
				writeFrames(t, conn, replyTo(readFrame(t, conn)),
					publishFrame(pendingPath, []byte("first")), publishFrame("/control", []byte("after")))
				if err := receive(t, fresh); err != nil {
					t.Fatal(err)
				}
				if got := receive(t, events); got != "fresh:first" {
					t.Fatalf("first frame for the new operation: %q", got)
				}
				if got := receive(t, events); got != "control:after" {
					t.Fatalf("final control frame: %q", got)
				}
			})
		}
	}
}

func TestNewSubscriptionFirstFrameWithOlderSpellingReplyPending(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		t.Run(fmt.Sprintf("older-rejected=%v", rejected), func(t *testing.T) {
			ln := peerListener(t)
			c := testClient(t, client.Option{})
			connected := connectAsync(c, ln.Addr().String())
			peer, hello := acceptHandshake(t, ln)
			confirmHandshake(t, peer, hello, 1)
			if err := receive(t, connected); err != nil {
				t.Fatal(err)
			}
			events := make(chan string, 4)
			add := func(path, label string) <-chan error {
				done := make(chan error, 1)
				go func() {
					done <- c.Subscribe(path, func(m *protocol.Message) {
						events <- label + ":" + string(m.Data)
					})
				}()
				return done
			}
			original := add("/topic", "original")
			writeFrames(t, peer, replyTo(readFrame(t, peer)))
			if err := receive(t, original); err != nil {
				t.Fatal(err)
			}
			older := add("/topic/", "older")
			hold := replyTo(readFrame(t, peer))
			newer := make(chan error, 1)
			go func() { newer <- c.UnSubscribe("/topic/") }()
			writeFrames(t, peer, replyTo(readFrame(t, peer)))
			if err := receive(t, newer); err != nil {
				t.Fatal(err)
			}
			fresh := add("/topic", "fresh")
			writeFrames(t, peer, replyTo(readFrame(t, peer)), publishFrame("/topic", []byte("first")))
			if err := receive(t, fresh); err != nil {
				t.Fatal(err)
			}
			if got := receive(t, events); got != "fresh:first" {
				t.Fatalf("first publication was delayed or sent to an old callback: %q", got)
			}
			if rejected {
				hold.SetStatusType(protocol.StatusNoPermissions)
			}
			writeFrames(t, peer, hold, publishFrame("/topic", []byte("after-older")))
			if err := receive(t, older); (err != nil) != rejected {
				t.Fatalf("older result: %v", err)
			}
			if got := receive(t, events); got != "fresh:after-older" {
				t.Fatalf("late confirmation changed the new callback: %q", got)
			}
		})
	}
}
