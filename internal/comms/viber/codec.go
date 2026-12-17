package viber

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
)

// maxFrameBytes caps a single frame's payload length. Real Viber frames
// (message text, sticker metadata) fit well under 1 MB — media travels by
// reference (GetDownloadDetails / upload endpoints), not inline — so the cap
// only guards against a corrupt length prefix causing a huge allocation.
const maxFrameBytes = 16 << 20

// Frame is one RCS protocol message. The desktop binary serializes ops as
// C<Op>Msg structs; this codec carries the same fields — op name, a seq for
// request/reply correlation, and a JSON payload — behind a 4-byte
// big-endian length prefix. Phase A of VIBER-SPEC.md pins the byte-exact
// binary encoding; everything above the codec works on *Frame, so replacing
// the encoding changes nothing else.
type Frame struct {
	Op      string          `json:"op"`
	Seq     uint32          `json:"seq,omitempty"`
	ReplyTo uint32          `json:"reply_to,omitempty"`
	Status  int             `json:"status,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// EncodeFrame marshals f into wire bytes: a 4-byte big-endian length followed
// by the frame's JSON.
func EncodeFrame(f *Frame) ([]byte, error) {
	body, err := json.Marshal(f)
	if err != nil {
		return nil, fmt.Errorf("viber: encode %q: %w", f.Op, err)
	}
	out := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(out[:4], uint32(len(body)))
	copy(out[4:], body)
	return out, nil
}

// DecodeFrame reads one length-prefixed frame from r. A clean end-of-stream
// (no bytes at all) reports io.EOF so the read loop can treat it as "the
// connection ended"; a partial or malformed frame is an error.
func DecodeFrame(r io.Reader) (*Frame, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil, io.EOF
		}
		return nil, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n == 0 || n > maxFrameBytes {
		return nil, fmt.Errorf("viber: frame length %d out of range", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		if err == io.ErrUnexpectedEOF {
			return nil, fmt.Errorf("viber: truncated frame (length %d)", n)
		}
		return nil, err
	}
	var f Frame
	if err := json.Unmarshal(body, &f); err != nil {
		return nil, fmt.Errorf("viber: decode frame: %w", err)
	}
	if f.Op == "" {
		return nil, fmt.Errorf("viber: frame without op")
	}
	return &f, nil
}
