package client

import (
	"log"

	"github.com/acoinfo/vsoa/internal/quickframe"
	"github.com/acoinfo/vsoa/protocol"
)

func (c *Client) qinput(conn *connection) {
	buf := make([]byte, protocol.MaxQMessageLength)
	for {
		n, err := conn.quick.Read(buf)
		if err != nil {
			c.connectionLost(conn, err)
			return
		}
		res, err := quickframe.Decode(buf[:n])
		if err != nil {
			log.Printf("VSOA: invalid quick-channel frame: %v", err)
			continue
		}
		if res.MessageType() == protocol.TypePublish {
			if p, ok := c.capturePublication(conn, res); ok {
				c.deliverPublication(conn, p)
			}
		}
	}
}
