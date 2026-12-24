package server

import (
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"

	vsoaclient "github.com/acoinfo/vsoa/client"
	"github.com/acoinfo/vsoa/protocol"
)

func TestConcurrentSubscriptionClientAndServerAgree(t *testing.T) {
	const path = "/topic"
	s := NewServer("fixture", Option{AutoAuth: true})
	var index atomic.Int64
	if err := s.Publish(path, make(chan struct{}), func(m, _ *protocol.Message) {
		m.Data = []byte(path + ":" + strconv.FormatInt(index.Load(), 10))
	}); err != nil {
		t.Fatal(err)
	}
	address, _ := startLoopback(t, s, "127.0.0.1:0")
	c := dialLoopback(t, address, vsoaclient.Option{PingInterval: 30})
	control := dialLoopback(t, address, vsoaclient.Option{PingInterval: 30})
	uid := c.GetUid()
	events, fences := make(chan string, 8), make(chan string, 8)
	if err := control.Subscribe(path, func(m *protocol.Message) { fences <- string(m.Data) }); err != nil {
		t.Fatal(err)
	}
	active := 0
	for round := 1; round <= 400; round++ {
		index.Store(int64(round))
		begin := make(chan struct{})
		results := make(chan error, 2)
		go func() {
			<-begin
			results <- c.Subscribe(path, func(m *protocol.Message) { events <- string(m.Data) })
		}()
		go func() {
			<-begin
			results <- c.UnSubscribe(path)
		}()
		close(begin)
		for range 2 {
			if err := resultWithin(t, results); err != nil {
				t.Fatal(err)
			}
		}
		_, clientActive := c.SubscribeList[path]
		s.mu.RLock()
		peer := s.clients[uid]
		serverActive := peer != nil && s.isSubscribedToPathLocked(peer, path)
		s.mu.RUnlock()
		if clientActive != serverActive {
			t.Fatalf("round %d: client active=%v, server active=%v", round, clientActive, serverActive)
		}
		if err := s.TriggerPublisher(path); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("%s:%d", path, round)
		// Receiving on the control connection proves that broadcast already
		// selected its recipients for this round before the next mutation.
		if got := resultWithin(t, fences); got != want {
			t.Fatalf("continuous control = %q, want %q", got, want)
		}
		if clientActive {
			active++
			if got := resultWithin(t, events); got != want {
				t.Fatalf("post-confirmation publication = %q, want %q", got, want)
			}
		} else {
			select {
			case stray := <-events:
				t.Fatalf("unexpected topic after retiring subscription in round %d: %q", round, stray)
			default:
			}
		}
	}
	t.Logf("400 pairs, active %d, inactive %d", active, 400-active)
}
