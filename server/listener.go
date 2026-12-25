package server

import (
	"crypto/tls"
	"fmt"
	"net"
	"sync"
)

var (
	makeListenersMu sync.RWMutex
	makeListeners   = make(map[string]MakeListener)
)

func init() {
	makeListeners["tcp"] = tcpMakeListener("tcp")
	makeListeners["tcp4"] = tcpMakeListener("tcp4")
	makeListeners["tcp6"] = tcpMakeListener("tcp6")
}

// RegisterMakeListener registers a MakeListener for network.
func RegisterMakeListener(network string, ml MakeListener) {
	makeListenersMu.Lock()
	defer makeListenersMu.Unlock()
	makeListeners[network] = ml
}

// MakeListener defines a listener generator.
type MakeListener func(s *Server, address string) (ln net.Listener, err error)

func (s *Server) makeListener(network, address string) (ln net.Listener, err error) {
	makeListenersMu.RLock()
	ml := makeListeners[network]
	makeListenersMu.RUnlock()
	if ml == nil {
		return nil, fmt.Errorf("can not make listener for %s", network)
	}

	return ml(s, address)
}

func tcpMakeListener(network string) MakeListener {
	return func(s *Server, address string) (ln net.Listener, err error) {
		if s.tlsConfig == nil {
			ln, err = net.Listen(network, address)
		} else {
			ln, err = tls.Listen(network, address, s.tlsConfig)
		}

		return ln, err
	}
}
