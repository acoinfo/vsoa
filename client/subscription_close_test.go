package client

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/acoinfo/vsoa/protocol"
)

func TestSubscriptionWriteWaitersExitWithConnection(t *testing.T) {
	for _, closeClient := range []bool{true, false} {
		name := "peer-closed"
		if closeClient {
			name = "client-closed"
		}
		t.Run(name, func(t *testing.T) {
			tcp, peer := net.Pipe()
			defer tcp.Close()
			defer peer.Close()
			quick, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer quick.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c := NewClient(Option{OnDisconnect: func(*Client) {}})
			c.cycle = &connectCycle{ctx: ctx, cancel: cancel}
			notified := make(chan struct{})
			close(notified)
			conn := &connection{
				cycle: c.cycle, tcp: tcp, quick: quick, done: make(chan struct{}),
				notified: notified, pending: make(map[uint32]*pendingCall),
			}
			c.current = conn

			// The first valid frame is only partially read, leaving its write
			// in progress while newer subscription writes are waiting.
			first := c.startCall("/topic", protocol.TypeSubscribe, nil, protocol.NewMessage(), nil, nil, nil, nil)
			if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadFull(peer, make([]byte, protocol.HdrLength)); err != nil {
				t.Fatal(err)
			}
			second := c.startCall("/topic", protocol.TypeUnsubscribe, nil, protocol.NewMessage(), nil, nil, nil, nil)
			third := c.startCall("/other", protocol.TypeSubscribe, nil, protocol.NewMessage(), nil, nil, nil, nil)
			if closeClient {
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
			} else if err := peer.Close(); err != nil {
				t.Fatal(err)
			}
			for index, request := range []*pendingCall{first, second, third} {
				select {
				case <-request.written:
				case <-time.After(time.Second):
					t.Fatalf("write %d remained blocked on the old connection", index+1)
				}
				select {
				case got := <-request.call.Done:
					if got != request.call || got.Error == nil ||
						((closeClient || index != 0) && !errors.Is(got.Error, ErrShutdown)) {
						t.Fatalf("write %d finished as %+v", index+1, got)
					}
				case <-time.After(time.Second):
					t.Fatalf("request %d did not complete", index+1)
				}
				select {
				case <-request.call.Done:
					t.Fatalf("request %d completed twice", index+1)
				default:
				}
			}
			if closeClient {
				if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
					t.Fatalf("closed stream received a queued write: %v", err)
				}
			}
		})
	}
}
