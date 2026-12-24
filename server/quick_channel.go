package server

import (
	"errors"
	"fmt"
	"log"
	"net"
	"runtime"

	"github.com/acoinfo/vsoa/internal/quickframe"
	"github.com/acoinfo/vsoa/protocol"
)

func openQuickListener(ln net.Listener) (*net.UDPConn, error) {
	addr, err := net.ResolveUDPAddr("udp", ln.Addr().String())
	if err != nil {
		return nil, err
	}
	udp, err := net.ListenUDP("udp", addr)
	if err != nil {
		return nil, err
	}
	if err := udp.SetWriteBuffer(protocol.MaxQMessageLength); err != nil {
		_ = udp.Close()
		return nil, err
	}
	return udp, nil
}

func (s *Server) serveQuickListener(_ string) error {
	s.mu.Lock()
	ln := s.ln
	if ln == nil || s.IsShutdown() {
		s.mu.Unlock()
		return ErrServerClosed
	}
	qln, err := openQuickListener(ln)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	s.qln = qln
	s.mu.Unlock()
	return s.readQuick(qln)
}

func (s *Server) readQuick(qln *net.UDPConn) error {
	defer qln.Close()
	buf := make([]byte, protocol.MaxQMessageLength)
	for {
		n, addr, err := qln.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return ErrServerClosed
			}
			return err
		}

		s.mu.RLock()
		uid := s.quickChannel[addr.String()]
		cl := s.clients[uid]
		active := s.qln == qln && cl != nil && cl.Active
		s.mu.RUnlock()
		if !active {
			continue
		}

		req, err := quickframe.Decode(buf[:n])
		if err != nil {
			s.reportClientError(uid, fmt.Errorf("invalid quick-channel frame: %w", err))
			continue
		}
		go s.processOneQuickRequest(req, uid, cl, qln)
	}
}

func (s *Server) processOneQuickRequest(req *protocol.Message, uid uint32, cl *client, qln *net.UDPConn) {
	defer func() {
		if r := recover(); r != nil {
			buf := make([]byte, 64<<10)
			log.Printf("VSOA: quick request handler panic: %v, stack:\n%s", r, buf[:runtime.Stack(buf, false)])
		}
	}()

	s.mu.RLock()
	active := s.qln == qln && s.clients[uid] == cl && cl.Active
	s.mu.RUnlock()
	if !active {
		return
	}
	s.routerMapMu.RLock()
	handler := s.routeMap["DATAGRAME."+string(req.URL)].handler
	if handler == nil {
		handler = s.routeMap["DATAGRAME.DEFAULT"].handler
	}
	s.routerMapMu.RUnlock()
	if handler != nil {
		handler(req, protocol.NewMessage())
	}
}
