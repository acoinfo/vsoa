// Package quickframe decodes one VSOA frame from a single datagram.
package quickframe

import (
	"bytes"
	"fmt"

	"github.com/acoinfo/vsoa/protocol"
)

func Decode(datagram []byte) (*protocol.Message, error) {
	msg := protocol.NewMessage()
	input := bytes.NewReader(datagram)
	if err := msg.Decode(input); err != nil {
		return nil, err
	}
	if input.Len() != 0 {
		return nil, fmt.Errorf("%d trailing bytes in datagram", input.Len())
	}
	return msg, nil
}
