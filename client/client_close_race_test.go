package client_test

import (
	"net"
	"testing"
	"time"

	vsoaclient "github.com/acoinfo/vsoa/client"
	"github.com/acoinfo/vsoa/server"
)

// startRaceStub starts a loopback VSOA server for client-side tests.
func startRaceStub(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("release port: %v", err)
	}

	s := server.NewServer("client-race-stub", server.Option{})
	errCh := make(chan error, 1)
	go func() { errCh <- s.Serve(addr) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("race stub did not start listening: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Cleanup(func() {
		_ = s.Close()
		select {
		case <-errCh:
		case <-time.After(3 * time.Second):
			t.Errorf("race stub did not stop in time")
		}
	})
	return addr
}

// Closing the client wakes both input goroutines while Close updates the
// shutdown state they check on exit.
func TestCloseAgainstInputShutdownStayRaceFree(t *testing.T) {
	addr := startRaceStub(t)

	for i := 0; i < 40; i++ {
		c := vsoaclient.NewClient(vsoaclient.Option{
			AutoReconnect:  false,
			ConnectTimeout: 2 * time.Second,
			// Silence the default log callbacks.
			OnConnect:    func(*vsoaclient.Client) {},
			OnDisconnect: func(*vsoaclient.Client) {},
		})
		if _, err := c.Connect("vsoa", addr); err != nil {
			t.Fatalf("connect iteration %d: %v", i, err)
		}
		// Let both input goroutines park in their decodes first, so Close and
		// their exit paths truly overlap.
		time.Sleep(5 * time.Millisecond)
		_ = c.Close()
	}
}
