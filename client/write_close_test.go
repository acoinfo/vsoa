package client

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/acoinfo/vsoa/protocol"
)

func TestCloseCompletesRequestDuringPartialWrite(t *testing.T) {
	tcp, peer := net.Pipe()
	defer peer.Close()
	defer tcp.Close()
	quick, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer quick.Close()

	c := NewClient(Option{})
	c.current = &connection{
		tcp: tcp, quick: quick, done: make(chan struct{}),
		pending: make(map[uint32]*pendingCall),
	}
	req := protocol.NewMessage()
	req.Data = make([]byte, 200*1024)
	call := c.Go("/pending", protocol.TypeRPC, protocol.RpcMethodGet, req, nil, nil)

	// The pipe acknowledges only bytes actually read. Leaving the body
	// unread keeps the frame's write in progress until Close wakes it.
	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(peer, make([]byte, protocol.HdrLength)); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-call.Done:
		if got != call || !errors.Is(got.Error, ErrShutdown) {
			t.Fatalf("completion after partial write: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("request did not complete during Close")
	}
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("partially written stream after Close: %v", err)
	}
	select {
	case got := <-call.Done:
		t.Fatalf("duplicate request completion: %+v", got)
	default:
	}
}
