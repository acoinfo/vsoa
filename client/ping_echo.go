package client

import (
	"errors"
	"time"

	"github.com/acoinfo/vsoa/protocol"
)

func (c *Client) pingOptionsValid() bool {
	return c.option.PingTimeout > 0 && c.option.PingInterval >= c.option.PingTimeout && c.option.PingLost > 0
}

func (c *Client) pingLoop(conn *connection) {
	if c.option.PingInterval <= 0 {
		return
	}
	if c.option.PingTurbo > 0 {
		go c.pingTurboLoop(conn)
	}

	ticker := time.NewTicker(time.Duration(c.option.PingInterval) * time.Second)
	defer ticker.Stop()
	var misses int32
	for {
		select {
		case <-conn.done:
			return
		case <-ticker.C:
			request := c.startCall("", protocol.TypePingEcho, nil, protocol.NewMessage(), nil, nil, conn, nil)
			timer := time.NewTimer(time.Duration(c.option.PingTimeout) * time.Second)
			select {
			case <-conn.done:
				timer.Stop()
				return
			case <-timer.C:
				c.complete(request, nil, errors.New("VSOA: heartbeat timed out"))
				<-request.call.Done
			case <-request.call.Done:
				timer.Stop()
			}
			if request.call.Error == nil {
				misses = 0
				continue
			}
			misses++
			if misses >= c.option.PingLost {
				c.connectionLost(conn, errors.New("VSOA: heartbeat lost"))
				return
			}
		}
	}
}

func (c *Client) pingTurboLoop(conn *connection) {
	interval := time.Duration(c.option.PingTurbo) * time.Millisecond
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var last *pendingCall
	for {
		select {
		case <-conn.done:
			return
		case <-ticker.C:
			if last != nil {
				select {
				case <-last.call.Done:
					last = nil
				default:
					continue
				}
			}
			c.mutex.Lock()
			hasPending := len(conn.pending) != 0
			c.mutex.Unlock()
			if hasPending {
				last = c.startCall("", protocol.TypeNoop, nil, protocol.NewMessage(), nil, nil, conn, nil)
			}
		}
	}
}
