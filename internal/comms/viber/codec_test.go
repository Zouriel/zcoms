package viber

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	in := &Frame{
		Op:      "SendMessage",
		Seq:     7,
		Payload: json.RawMessage(`{"chat":"9607988692","text":"hey"}`),
	}
	wire, err := EncodeFrame(in)
	if err != nil {
		t.Fatal(err)
	}
	// The first four bytes are the big-endian length of the JSON body.
	body := wire[4:]
	if n := binary.BigEndian.Uint32(wire[:4]); int(n) != len(body) {
		t.Fatalf("length prefix %d != body %d", n, len(body))
	}
	out, err := DecodeFrame(bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	if out.Op != in.Op || out.Seq != in.Seq || !bytes.Equal(out.Payload, in.Payload) {
		t.Fatalf("round trip = %+v, want %+v", out, in)
	}
}

func TestDecodeFrameErrors(t *testing.T) {
	cases := []struct {
		name string
		wire []byte
	}{
		{"zero length", []byte{0, 0, 0, 0}},
		{"oversized length", []byte{0xFF, 0xFF, 0xFF, 0xFF}},
		// Declared length 10, body only 9 bytes: a genuinely truncated frame.
		{"truncated body", append([]byte{0, 0, 0, 10}, []byte(`{"op":"y"`)...)},
		{"no op", []byte{0, 0, 0, 2, '{', '}'}},
		{"not json", []byte{0, 0, 0, 3, 'n', 'o', 't'}},
	}
	for _, c := range cases {
		if _, err := DecodeFrame(bytes.NewReader(c.wire)); err == nil {
			t.Errorf("%s: expected error", c.name)
		}
	}
}

func TestDecodeFrameEOF(t *testing.T) {
	// A clean empty stream is EOF, not an error: the read loop treats it as
	// "the connection ended".
	_, err := DecodeFrame(bytes.NewReader(nil))
	if err != io.EOF {
		t.Fatalf("empty stream = %v, want io.EOF", err)
	}
}
