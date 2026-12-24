package server

import (
	"errors"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acoinfo/vsoa/internal/subpath"
	"github.com/acoinfo/vsoa/protocol"
)

type publisher struct {
	handler  Handler
	interval time.Duration
	external <-chan struct{}
	raw      bool
	quick    bool
	trigger  chan struct{} // protected by routerMapMu
	invoke   chan struct{} // serializes the same callback across Serve runs
}

func (s *Server) registerPublisher(path string, timeOrTrigger any, handler Handler, quick bool) error {
	if handler == nil {
		return ErrNilPublishHandler
	}
	path = normalizePublisherPath(path)
	pub := &publisher{handler: handler, quick: quick, invoke: make(chan struct{}, 1)}
	switch source := timeOrTrigger.(type) {
	case time.Duration:
		if source <= 0 {
			return ErrWrongPublishTriger
		}
		pub.interval = source
	case chan struct{}:
		pub.raw = true
		pub.external = source
	default:
		return ErrWrongPublishTriger
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	s.routerMapMu.Lock()
	defer s.routerMapMu.Unlock()
	if s.publishers[path] != nil {
		return ErrAlreadyRegistered
	}
	s.routeMap[subscriptionPrefix+path] = serverHandler{handler: handler}
	s.publishers[path] = pub
	if s.isStarted.Load() && !s.isShutdown.Load() {
		s.startPublisher(path, pub, s.doneChan)
	}
	return nil
}

func normalizePublisherPath(path string) string {
	if strings.HasPrefix(path, "/") {
		return path
	}
	return "/" + path
}

func (s *Server) TriggerPublisher(path string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	s.routerMapMu.RLock()
	defer s.routerMapMu.RUnlock()

	pub := s.publishers[normalizePublisherPath(path)]
	switch {
	case pub == nil:
		return ErrNilPublishHandler
	case !pub.raw:
		return ErrNotRawPublishURL
	case s.doneChan == nil || s.isShutdown.Load() || !s.isStarted.Load() || pub.trigger == nil:
		return ErrServerClosed
	}

	select {
	case pub.trigger <- struct{}{}:
		return nil
	default:
		return ErrReqReachLimit
	}
}

func (s *Server) startPublisher(path string, pub *publisher, done <-chan struct{}) {
	var input chan struct{}
	if pub.raw {
		input = make(chan struct{}, 1)
		pub.trigger = input
	}
	go s.runPublisher(path, pub, done, input)
}

func (s *Server) runPublisher(path string, pub *publisher, done <-chan struct{}, input chan struct{}) {
	var ticks <-chan time.Time
	if !pub.raw {
		ticker := time.NewTicker(pub.interval)
		defer ticker.Stop()
		ticks = ticker.C
	}

	req := protocol.NewMessage()
	for {
		var deadline time.Time
		select {
		case <-done:
			return
		case tick := <-ticks:
			deadline = tick.Add(pub.interval - pub.interval/5)
		case <-input:
		case _, ok := <-pub.external:
			if !ok {
				s.routerMapMu.Lock()
				if pub.trigger == input {
					pub.trigger = nil
				}
				s.routerMapMu.Unlock()
				return
			}
		}
		select {
		case <-done:
			return
		case pub.invoke <- struct{}{}:
		}
		select {
		case <-done:
			<-pub.invoke
			return
		default:
		}
		pub.handler(req, nil)
		req.URL = []byte(path)
		req.SetMessageType(protocol.TypePublish)
		req.SetReply(false)
		frame, err := req.Encode(protocol.QuickChannelFlag(pub.quick))
		<-pub.invoke
		if err != nil {
			log.Printf("VSOA: encode publish %q: %v", path, err)
			continue
		}
		now := time.Now()
		if pub.raw {
			deadline = now.Add(time.Second)
		}
		if s.writeTimeout > 0 && now.Add(s.writeTimeout).Before(deadline) {
			deadline = now.Add(s.writeTimeout)
		}
		s.broadcast(path, frame, pub.quick, done, deadline)
	}
}

func (s *Server) broadcast(path string, frame []byte, quick bool, done <-chan struct{}, deadline time.Time) {
	s.mu.RLock()
	if s.doneChan != done || s.isShutdown.Load() {
		s.mu.RUnlock()
		return
	}
	udp := s.qln
	var streams []net.Conn
	var addrs []*net.UDPAddr
	for _, cl := range s.clients {
		if !cl.Authed || !cl.Active || !s.isSubscribedToPathLocked(cl, path) {
			continue
		}
		if quick {
			if cl.QAddr != nil {
				addrs = append(addrs, cl.QAddr)
			}
		} else {
			streams = append(streams, cl.Conn)
		}
	}
	s.mu.RUnlock()

	var sends sync.WaitGroup
	for _, conn := range streams {
		sends.Add(1)
		go func() {
			defer sends.Done()
			if err := writeStream(conn, frame, deadline); err != nil {
				log.Printf("VSOA: write publish %q: %v", path, err)
			}
		}()
	}
	if udp != nil {
		for _, addr := range addrs {
			if time.Now().After(deadline) {
				log.Printf("VSOA: quick publish %q expired", path)
				break
			}
			if _, err := udp.WriteToUDP(frame, addr); err != nil {
				log.Printf("VSOA: write quick publish %q: %v", path, err)
			}
		}
	}
	sends.Wait()
}

// A connection serializes complete stream frames and the associated deadlines.
type streamConn struct {
	net.Conn
	writers chan struct{}
	closed  atomic.Bool
}

func (conn *streamConn) Close() error {
	conn.closed.Store(true)
	return conn.Conn.Close()
}

func writeStream(conn net.Conn, frame []byte, deadline time.Time) error {
	if stream, ok := conn.(*streamConn); ok {
		var timeout <-chan time.Time
		if !deadline.IsZero() {
			if !time.Now().Before(deadline) {
				return os.ErrDeadlineExceeded
			}
			timer := time.NewTimer(time.Until(deadline))
			defer timer.Stop()
			timeout = timer.C
		}
		select {
		case stream.writers <- struct{}{}:
			defer func() { <-stream.writers }()
		case <-timeout:
			return os.ErrDeadlineExceeded
		}
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return os.ErrDeadlineExceeded
	}
	if err := conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	n, err := conn.Write(frame)
	if err == nil && n != len(frame) {
		err = io.ErrShortWrite
	}
	if err != nil && (n != 0 || !errors.Is(err, os.ErrDeadlineExceeded)) {
		_ = conn.Close()
	}
	return err
}

func (s *Server) isSubscribedToPathLocked(cl *client, path string) bool {
	for sub := range cl.Subscribes {
		if subpath.Matches(sub, path) {
			return true
		}
	}
	return false
}
