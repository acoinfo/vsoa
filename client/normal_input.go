package client

import (
	"log"

	"github.com/acoinfo/vsoa/protocol"
)

type publication struct {
	msg  *protocol.Message
	url  string
	sub  *subscription
	slot *clientSlot
}

func (c *Client) input(conn *connection) {
	for {
		res := protocol.NewMessage()
		if err := res.Decode(conn.reader); err != nil {
			c.connectionLost(conn, err)
			return
		}

		switch {
		case res.MessageType() == protocol.TypePublish:
			p, ok := c.capturePublication(conn, res)
			if !ok {
				continue
			}
			select {
			case conn.publish <- p:
			default:
				log.Printf("VSOA: client publish queue full, dropped %q", p.url)
			}
		case res.IsReply():
			c.mutex.Lock()
			if request := conn.pending[res.SeqNo()]; c.current == conn && request != nil &&
				res.MessageType() == request.call.VsoaType {
				c.finishLocked(conn, request, res, nil)
			}
			c.mutex.Unlock()
		default:
			c.handleServerRequest(conn, res)
		}
	}
}

func (c *Client) capturePublication(conn *connection, msg *protocol.Message) (publication, bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.current != conn {
		return publication{}, false
	}
	url := string(msg.URL)
	p := publication{msg: msg, url: url, sub: conn.subscription(url), slot: c.slotList[url]}
	return p, p.sub != nil || p.slot != nil
}

func (c *Client) dispatchPublishes(conn *connection) {
	for {
		select {
		case <-conn.done:
			return
		default:
		}
		select {
		case <-conn.done:
			return
		case p := <-conn.publish:
			c.deliverPublication(conn, p)
		}
	}
}

func (c *Client) deliverPublication(conn *connection, p publication) {
	c.mutex.Lock()
	valid := c.current == conn && conn.subscription(p.url) == p.sub
	c.mutex.Unlock()
	if !valid {
		return
	}
	if p.sub != nil {
		p.sub.handler(p.msg)
	}

	c.mutex.Lock()
	defer c.mutex.Unlock()
	if p.slot != nil && c.regulator != nil && c.current == conn &&
		conn.subscription(p.url) == p.sub && c.slotList[p.url] == p.slot {
		p.slot.raw = p.msg
		p.slot.conn = conn
		p.slot.sub = p.sub
	}
}
