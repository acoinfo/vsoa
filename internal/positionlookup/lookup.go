package positionlookup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
)

var (
	ErrTimeout  = errors.New("Position: LookUp timeout")
	ErrNotFound = errors.New("Position: server not found")
)

func Lookup(ctx context.Context, address string, request, result any) error {
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "udp", address)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if _, err := conn.Write(data); err != nil {
		return err
	}
	var buf [1024]byte
	n, err := conn.Read(buf[:])
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ErrTimeout
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if bytes.Equal(bytes.TrimSpace(buf[:n]), []byte("null")) || json.Unmarshal(buf[:n], result) != nil {
		return ErrNotFound
	}
	return nil
}
