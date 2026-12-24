package quickframe

import (
	"bytes"
	"testing"

	"github.com/acoinfo/vsoa/protocol"
)

func TestDecodeIsolatesInputErrors(t *testing.T) {
	msg := protocol.NewMessage()
	msg.SetMessageType(protocol.TypePublish)
	msg.Data = []byte("x")
	valid, err := msg.Encode(protocol.ChannelQuick)
	if err != nil {
		t.Fatal(err)
	}
	wrongMagic := bytes.Clone(valid)
	wrongMagic[0] = 0
	for _, tc := range []struct {
		name  string
		input []byte
	}{
		{name: "unrecognized-header", input: wrongMagic},
		{name: "incomplete-padding", input: valid[:len(valid)-1]},
		{name: "trailing-data", input: append(bytes.Clone(valid), 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := Decode(tc.input); err == nil || got != nil {
				t.Fatalf("expected no message and a decode error, got %+v, %v", got, err)
			}
			got, err := Decode(valid)
			if err != nil || !bytes.Equal(got.Data, []byte("x")) {
				t.Fatalf("valid frame after decode error: %+v, %v", got, err)
			}
		})
	}
}
