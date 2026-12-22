package client

import (
	"github.com/acoinfo/vsoa/protocol"
)

// quick channel will only receive server's publish in Quick channel
func (client *Client) qinput() {
	var err error

	for err == nil {
		res := protocol.NewMessage()

		err = res.Decode(client.qr)
		if err != nil {
			break
		}

		switch {
		case res.MessageType() == protocol.TypePublish:
			if act, ok := client.publishHandler(string(res.URL)); ok {
				if act != nil {
					act(res)
				}
				client.regulatorUpdator(res)
				continue
			}
			client.regulatorUpdator(res)
			continue
		default:
			continue
		}
	}

	if err != nil && !client.isClosingOrShutdown() && client.option.AutoReconnect {
		go client.reconnect()
	}
}

// isClosingOrShutdown reads closing/shutdown under the client mutex, so it
// cannot race with Close/Delete which write them under the same mutex.
func (client *Client) isClosingOrShutdown() bool {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	return client.closing || client.shutdown
}
