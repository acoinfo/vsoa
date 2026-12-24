package protocol

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestDecodeRejectsIncompletePaddingBeforeNextFrame(t *testing.T) {
	m := NewMessage()
	m.SetMessageType(TypePublish)
	m.Data = []byte{1}
	frame, err := m.Encode(ChannelQuick)
	if err != nil {
		t.Fatal(err)
	}
	if err := NewMessage().Decode(bytes.NewReader(frame[:len(frame)-1])); !errors.Is(err, io.EOF) {
		t.Fatalf("incomplete padding decode = %v", err)
	}
	next := NewMessage()
	if err := next.Decode(bytes.NewReader(frame)); err != nil || !bytes.Equal(next.Data, []byte{1}) {
		t.Fatalf("complete frame after incomplete datagram = %v, %v", err, next.Data)
	}
}
