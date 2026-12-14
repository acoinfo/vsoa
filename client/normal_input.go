package client

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net"

	"github.com/acoinfo/vsoa/protocol"
)

func (client *Client) input() {
	var err error

	for err == nil {
		res := protocol.NewMessage()

		err = res.Decode(client.r)
		if err != nil {
			break
		}

		// This is for normal channel publish
		if res.MessageType() == protocol.TypePublish {
			if act, ok := client.publishHandler(string(res.URL)); ok {
				if act != nil {
					act(res)
				}
				client.regulatorUpdator(res)
				continue
			}
			client.regulatorUpdator(res)
			continue
		}

		seq := res.SeqNo()
		var call *Call
		isServerMessage := (!res.IsReply())
		if !isServerMessage {
			client.mutex.Lock()
			call = client.pending[seq]
			delete(client.pending, seq)
			client.mutex.Unlock()
		}

		switch {
		case call == nil:
			if isServerMessage {
				if client.ServerMessageChan != nil {
					client.handleServerRequest(res)
				}
				continue
			}
		case res.StatusType() != protocol.StatusSuccess:
			// We've got an error response. Give this to the request
			call.Error = strErr(res.StatusTypeText())
			call.Reply = res
			call.done()
		case res.StatusType() == protocol.StatusPassword:
			// We've got Passwd error response. Shutdown client
			call.Error = strErr(res.StatusTypeText())
			call.Reply = res
			call.done()
			client.Close()
		case res.IsPingEcho():
			fallthrough
		default:
			call.Error = nil
			call.Reply = res
			call.done()
		}
	}

	// Terminate pending calls.
	// This is used for Subscribe in VSOA
	if client.ServerMessageChan != nil {
		req := protocol.NewMessage()
		req.SetMessageType(protocol.TypePublish)
		req.SetStatusType(protocol.StatusNoResponding)
		client.handleServerRequest(req)
	}

	err = client.Close()

	// Snapshot closing/shutdown under the mutex: Close() may run concurrently
	// from the user side and writes them under the same mutex.
	client.mutex.Lock()
	closing, shutdown := client.closing, client.shutdown
	client.mutex.Unlock()

	if e, ok := err.(*net.OpError); ok {
		if e.Addr != nil || e.Err != nil {
			err = fmt.Errorf("net.OpError: %s", e.Err.Error())
		} else {
			err = errors.New("net.OpError")
		}

	}
	if err == io.EOF {
		if closing {
			err = ErrShutdown
		} else {
			// If server aggressive close the client conn.
			if client.option.AutoReconnect {
				go client.reconnect()
			}
		}
	}
	for _, call := range client.pending {
		call.Error = err
		call.done()
	}

	if err != nil && !closing && !shutdown {
		log.Printf("VSOA: client protocol error: %v", err)
		if client.option.AutoReconnect {
			go client.reconnect()
		}
	}
}
