package client_test

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/acoinfo/vsoa/client"
	"github.com/acoinfo/vsoa/protocol"
)

func TestManualReconnectAtDisconnectNotification(t *testing.T) {
	for _, inCallback := range []bool{true, false} {
		t.Run(fmt.Sprintf("in-callback=%v", inCallback), func(t *testing.T) {
			ln := peerListener(t)
			reconnected := make(chan error, 1)
			disconnected := make(chan *client.Client, 1)
			address := ln.Addr().String()
			c := testClient(t, client.Option{
				OnDisconnect: func(c *client.Client) {
					if inCallback {
						_, err := c.Connect("vsoa", address)
						reconnected <- err
					} else {
						disconnected <- c
					}
				},
			})
			initial := connectAsync(c, address)
			first, hello := acceptHandshake(t, ln)
			confirmHandshake(t, first, hello, 41)
			if err := receive(t, initial); err != nil {
				t.Fatal(err)
			}
			if !inCallback {
				go func() {
					c := <-disconnected
					_, err := c.Connect("vsoa", address)
					reconnected <- err
				}()
			}
			_ = first.Close()
			peer, hello := acceptHandshake(t, ln)
			confirmHandshake(t, peer, hello, 42)
			if err := receive(t, reconnected); err != nil || c.GetUid() != 42 {
				t.Fatalf("manual reconnect: uid %d, err %v", c.GetUid(), err)
			}
			call := c.Go("/replacement", protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage(), nil, nil)
			req := readFrame(t, peer)
			res := replyTo(req)
			res.Data = []byte("new-connection")
			writeFrames(t, peer, res)
			got := receive(t, call.Done)
			if got.Error != nil || string(req.URL) != "/replacement" || string(got.Reply.Data) != "new-connection" {
				t.Fatalf("reconnect RPC: request %q, reply %+v", req.URL, got)
			}
		})
	}
}

func TestPingTurboResumesAfterIdle(t *testing.T) {
	ln := peerListener(t)
	c := testClient(t, client.Option{PingInterval: 10, PingTimeout: 1, PingLost: 1, PingTurbo: 25})
	active := connectAsync(c, ln.Addr().String())
	conn, hello := acceptHandshake(t, ln)
	confirmHandshake(t, conn, hello, 1)
	if err := receive(t, active); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"/first", "/second"} {
		if err := conn.SetReadDeadline(time.Now().Add(450 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		call := c.Go(label, protocol.TypeRPC, protocol.RpcMethodGet, protocol.NewMessage(), nil, nil)
		var req *protocol.Message
		for req == nil {
			if frame := readFrame(t, conn); frame.IsRPC() {
				req = frame
			}
		}
		if string(req.URL) != label {
			t.Fatalf("RPC = %q, want %q", req.URL, label)
		}
		if probe := readFrame(t, conn); !probe.IsNoop() {
			t.Fatalf("probe for %q: expected Noop, got %s", label, probe.MessageTypeText())
		}
		writeFrames(t, conn, replyTo(req))
		if got := receive(t, call.Done); got.Error != nil {
			t.Fatal(got.Error)
		}
		if label == "/first" {
			// An idle interval lets the turbo loop receive the previous write's Done.
			if err := conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			for {
				frame := protocol.NewMessage()
				if err := frame.Decode(conn); err != nil {
					if !errors.Is(err, os.ErrDeadlineExceeded) {
						t.Fatal(err)
					}
					break
				}
				if !frame.IsNoop() {
					t.Fatalf("unexpected idle frame %s", frame.MessageTypeText())
				}
			}
		}
	}
}

func TestSubscriptionAcknowledgementsRespectNewerSuccess(t *testing.T) {
	for _, tc := range []struct {
		name          string
		olderRemoves  bool
		newerRejected bool
	}{
		{name: "late-subscribe", olderRemoves: false},
		{name: "late-unsubscribe", olderRemoves: true},
		{name: "newer-rejected", newerRejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln := peerListener(t)
			c := testClient(t, client.Option{})
			active := connectAsync(c, ln.Addr().String())
			peer, hello := acceptHandshake(t, ln)
			confirmHandshake(t, peer, hello, 1)
			if err := receive(t, active); err != nil {
				t.Fatal(err)
			}
			events := make(chan string, 8)
			start := func(path, label string, remove bool) <-chan error {
				finished := make(chan error, 1)
				go func() {
					if remove {
						finished <- c.UnSubscribe(path)
						return
					}
					finished <- c.Subscribe(path, func(m *protocol.Message) {
						events <- label + ":" + string(m.Data)
					})
				}()
				return finished
			}
			for _, sub := range []string{"/topic", "/control"} {
				done := start(sub, sub, false)
				writeFrames(t, peer, replyTo(readFrame(t, peer)))
				if err := receive(t, done); err != nil {
					t.Fatal(err)
				}
			}

			oldDone := start("/topic", "older", tc.olderRemoves)
			old := replyTo(readFrame(t, peer))
			newDone := start("/topic", "newer", !tc.olderRemoves && !tc.newerRejected)
			newer := replyTo(readFrame(t, peer))
			if newer.SeqNo() == old.SeqNo() {
				t.Fatal("two pending operations used the same wire sequence")
			}
			if tc.newerRejected {
				newer.SetStatusType(protocol.StatusNoPermissions)
			}
			writeFrames(t, peer, newer)
			if err := receive(t, newDone); (err != nil) != tc.newerRejected {
				t.Fatalf("newer acknowledgement = %v", err)
			}
			select {
			case err := <-oldDone:
				t.Fatalf("older request completed before its reply: %v", err)
			default:
			}
			writeFrames(t, peer, old, publishFrame("/topic", []byte("payload")), publishFrame("/control", []byte("fence")))
			if err := receive(t, oldDone); err != nil {
				t.Fatal(err)
			}

			switch {
			case tc.newerRejected:
				if got := receive(t, events); got != "older:payload" {
					t.Fatalf("rejected replacement suppressed earlier success: %q", got)
				}
			case tc.olderRemoves:
				if got := receive(t, events); got != "newer:payload" {
					t.Fatalf("stale removal erased newer callback: %q", got)
				}
			}
			if got := receive(t, events); got != "/control:fence" {
				t.Fatalf("expected control publication, got %q", got)
			}
		})
	}
}

func TestUnsubscribeAlternateSpellingClearsClientCallback(t *testing.T) {
	for _, path := range []string{"/topic", "/topic/"} {
		t.Run(path, func(t *testing.T) {
			ln := peerListener(t)
			c := testClient(t, client.Option{})
			active := connectAsync(c, ln.Addr().String())
			conn, hello := acceptHandshake(t, ln)
			confirmHandshake(t, conn, hello, 1)
			if err := receive(t, active); err != nil {
				t.Fatal(err)
			}
			seen := make(chan string, 2)
			for _, sub := range []string{path, "/control"} {
				finished := make(chan error, 1)
				go func() {
					finished <- c.Subscribe(sub, func(m *protocol.Message) { seen <- string(m.Data) })
				}()
				writeFrames(t, conn, replyTo(readFrame(t, conn)))
				if err := receive(t, finished); err != nil {
					t.Fatal(err)
				}
			}
			alternate := "/topic/"
			if path == alternate {
				alternate = "/topic"
			}
			finished := make(chan error, 1)
			go func() { finished <- c.UnSubscribe(alternate) }()
			writeFrames(t, conn, replyTo(readFrame(t, conn)),
				publishFrame(path, []byte("previous-subscription")), publishFrame("/control", []byte("control")))
			if err := receive(t, finished); err != nil {
				t.Fatal(err)
			}
			if got := receive(t, seen); got != "control" {
				t.Fatalf("alternate spelling left the old callback active: %q", got)
			}
		})
	}
}
