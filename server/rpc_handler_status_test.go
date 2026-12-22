package server

import (
	"net"
	"testing"
	"time"

	"github.com/acoinfo/vsoa/protocol"
)

func TestRPCHandlerStatusReachesClient(t *testing.T) {
	for _, tc := range []struct {
		name  string
		route string
		url   string
	}{
		{name: "exact", route: "/exact", url: "/exact"},
		{name: "trailing slash", route: "/slash/", url: "/slash"},
		{name: "prefix", route: "/prefix/", url: "/prefix/child"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer("test", Option{})
			const want = protocol.StatusNoPermissions
			if err := s.On(tc.route, protocol.RpcMethodGet, func(_ *protocol.Message, reply *protocol.Message) {
				reply.SetStatusType(want)
			}); err != nil {
				t.Fatalf("register RPC handler: %v", err)
			}

			serverConn, clientConn := net.Pipe()
			defer serverConn.Close()
			defer clientConn.Close()
			if err := clientConn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatalf("set client read deadline: %v", err)
			}
			req := protocol.NewMessage()
			req.SetMessageType(protocol.TypeRPC)
			req.SetMessageRpcMethod(protocol.RpcMethodGet)
			req.URL = []byte(tc.url)
			go s.processOneRequest(req, serverConn, 1)

			reply := protocol.NewMessage()
			if err := reply.Decode(clientConn); err != nil {
				t.Fatalf("decode client reply: %v", err)
			}
			if got := reply.StatusType(); got != want {
				t.Fatalf("client received status %d (%s), want %d (%s)", got, protocol.StatusText(got), want, protocol.StatusText(want))
			}
		})
	}
}
