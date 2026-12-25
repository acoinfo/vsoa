package client_test

import (
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/acoinfo/vsoa/client"
	"github.com/acoinfo/vsoa/protocol"
)

func TestRetiredSubscriptionSlotStopsAtConfirmedRemoval(t *testing.T) {
	for _, detail := range []string{"/topic", "/topic/"} {
		alternate := "/topic/"
		if detail == alternate {
			alternate = "/topic"
		}
		for _, outcome := range []string{"success", "rejected", "reconnect", "replacement", "replacement-before-second"} {
			t.Run(fmt.Sprintf("%q/%s", detail, outcome), func(t *testing.T) {
				ln := peerListener(t)
				c := testClient(t, client.Option{})
				establish := func(uid uint32) net.Conn {
					t.Helper()
					connected := connectAsync(c, ln.Addr().String())
					conn, hello := acceptHandshake(t, ln)
					confirmHandshake(t, conn, hello, uid)
					if err := receive(t, connected); err != nil || c.GetUid() != uid {
						t.Fatalf("connect uid %d: got uid %d, err %v", uid, c.GetUid(), err)
					}
					return conn
				}
				peer := establish(11)
				publications, oldSamples, newSamples, controls := make(chan string, 8), make(chan string, 8), make(chan string, 4), make(chan string, 4)
				subscribe := func(path, label string) {
					t.Helper()
					result := make(chan error, 1)
					go func() {
						result <- c.Subscribe(path, func(m *protocol.Message) {
							publications <- label + ":" + string(m.Data)
						})
					}()
					writeFrames(t, peer, replyTo(readFrame(t, peer)))
					if err := receive(t, result); err != nil {
						t.Fatal(err)
					}
				}
				subscribe("/", "root")
				subscribe(detail, "detail")
				if err := c.Slot(detail, func(m *protocol.Message) { oldSamples <- string(m.Data) }); err != nil {
					t.Fatal(err)
				}
				if err := c.Slot("/control", func(m *protocol.Message) { controls <- string(m.Data) }); err != nil {
					t.Fatal(err)
				}
				if err := c.StartRegulator(5 * time.Millisecond); err != nil {
					t.Fatal(err)
				}

				writeFrames(t, peer, publishFrame(detail, []byte("before")))
				if got := receive(t, publications); got != "detail:before" {
					t.Fatalf("original detail callback = %q", got)
				}
				if got := receive(t, oldSamples); got != "before" {
					t.Fatalf("original detail slot = %q", got)
				}

				first := make(chan error, 1)
				go func() { first <- c.UnSubscribe(detail) }()
				held := replyTo(readFrame(t, peer))
				installReplacement := func() {
					t.Helper()
					if err := c.Slot(detail, func(m *protocol.Message) { newSamples <- string(m.Data) }); err != nil {
						t.Fatal(err)
					}
				}
				if outcome == "replacement-before-second" {
					installReplacement()
				}
				second := make(chan error, 1)
				go func() { second <- c.UnSubscribe(alternate) }()
				writeFrames(t, peer, replyTo(readFrame(t, peer)))
				if err := receive(t, second); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-first:
					t.Fatalf("older request finished before its own reply: %v", err)
				default:
				}
				if _, active := c.SubscribeList[detail]; active {
					t.Fatal("detail subscription remains active after the confirmed unsubscribe")
				}

				check := func(label string, replacement bool) {
					t.Helper()
					payload := "detail-" + label
					writeFrames(t, peer, publishFrame(detail, []byte(payload)))
					if got := receive(t, publications); got != "root:"+payload {
						t.Fatalf("root did not receive the new detail publication: %q", got)
					}
					// Two separately observed samples fence the single regulator
					// goroutine, even when it visits the detail slot after control.
					for i := range 2 {
						fence := fmt.Sprintf("control-%s-%d", label, i)
						writeFrames(t, peer, publishFrame("/control", []byte(fence)))
						if got := receive(t, publications); got != "root:"+fence {
							t.Fatalf("root control publication = %q", got)
						}
						if got := receive(t, controls); got != fence {
							t.Fatalf("regulator control sample = %q", got)
						}
					}
					select {
					case got := <-oldSamples:
						t.Errorf("retired slot received %q at uid %d", got, c.GetUid())
					default:
					}
					if replacement {
						if got := receive(t, newSamples); got != payload {
							t.Fatalf("replacement slot = %q, want %q", got, payload)
						}
					}
				}

				check("pending-"+outcome, outcome == "replacement-before-second")
				switch outcome {
				case "reconnect":
					if err := c.Close(); err != nil {
						t.Fatal(err)
					}
					if err := receive(t, first); !errors.Is(err, client.ErrShutdown) {
						t.Fatalf("unconfirmed unsubscribe on close = %v", err)
					}
					peer = establish(12)
					subscribe("/", "root")
					check("reconnected", false)
				case "replacement", "replacement-before-second":
					if outcome == "replacement" {
						installReplacement()
					}
					writeFrames(t, peer, held)
					if err := receive(t, first); err != nil {
						t.Fatal(err)
					}
					check("replacement", true)
				default:
					if outcome == "rejected" {
						held.SetStatusType(protocol.StatusNoPermissions)
					}
					writeFrames(t, peer, held)
					if err := receive(t, first); (err != nil) != (outcome == "rejected") {
						t.Fatalf("older unsubscribe reply = %v", err)
					}
					check("resolved-"+outcome, false)
				}
			})
		}
	}
}
