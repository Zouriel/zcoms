package viber

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/Zouriel/zcoms/internal/comms/transport"
)

// CurrentQR must only return a payload while in action_required/needs_qr, and
// must clear once any non-action state is entered (so a stale QR never lingers
// on the connectors page after pairing).
func TestQRStateMachine(t *testing.T) {
	tr := New("/tmp/does-not-matter.db")

	if tr.Status().State != transport.StateDisconnected {
		t.Fatalf("initial state = %q", tr.Status().State)
	}
	if tr.CurrentQR() != "" {
		t.Fatal("QR present before pairing flow")
	}

	tr.setQR("viber://qr/abc123")
	if st := tr.Status(); st.State != transport.StateActionRequired || st.Detail != transport.NeedsQR {
		t.Fatalf("after setQR status = %+v", st)
	}
	if tr.CurrentQR() != "viber://qr/abc123" {
		t.Fatalf("CurrentQR = %q", tr.CurrentQR())
	}

	tr.setStatus(transport.StateConnected, "")
	if tr.CurrentQR() != "" {
		t.Fatal("QR not cleared after connect")
	}
	if tr.Status().State != transport.StateConnected {
		t.Fatalf("state = %q", tr.Status().State)
	}
}

func TestCapsAndName(t *testing.T) {
	tr := New("/tmp/x.db")
	if tr.Name() != "viber" {
		t.Fatalf("name = %q", tr.Name())
	}
	caps := tr.Caps()
	if !caps.Receive || !caps.Files || !caps.Groups {
		t.Fatalf("caps missing receive/files/groups: %+v", caps)
	}
	if caps.BlockingAsk {
		t.Fatal("viber must not advertise BlockingAsk")
	}
}

// TestTransportFullFlow drives the whole lifecycle against a fake RCS server:
// token handshake rejected → QR pairing pushed → connected → send → inbound
// push → stored → unread.
func TestTransportFullFlow(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		for {
			f, err := DecodeFrame(r)
			if err != nil {
				return
			}
			switch f.Op {
			case OpClientTokenRequest:
				// Pairing flow: reply without a token (so the handshake
				// falls back to QR), then push the QR and the pair success.
				writeFrame(t, conn, &Frame{Op: f.Op, ReplyTo: f.Seq})
				writeFrame(t, conn, &Frame{Op: OpQrCodeUrl,
					Payload: json.RawMessage(`{"qrCodeUrl":"viber://qr/pair-me"}`)})
				writeFrame(t, conn, &Frame{Op: OpPairSuccess,
					Payload: json.RawMessage(`{"deviceToken":"tok123","mid":"abcdefgh1234=","name":"Aeris"}`)})
			case OpSendMessage:
				writeFrame(t, conn, &Frame{Op: f.Op, ReplyTo: f.Seq,
					Payload: json.RawMessage(`{"token":"msgtok1"}`)})
			default:
				writeFrame(t, conn, &Frame{Op: f.Op, ReplyTo: f.Seq})
			}
			if f.Op == OpSendMessage {
				// An inbound 1:1 message from the contact.
				writeFrame(t, conn, &Frame{Op: OpMessageReceived, Payload: json.RawMessage(
					`{"chat":"9607988692","text":"hey there","sender":{"name":"Shanna","mid":"zzzzzzzz9999="},"server_ts":1797508800}`)})
			}
		}
	}()

	dbPath := filepath.Join(t.TempDir(), "viber.db")
	tr := NewWithGateway(dbPath, ln.Addr().String())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inbound := make(chan transport.Inbound, 10)
	go func() { _ = tr.Start(ctx, inbound) }()

	// Wait for the pairing flow to complete.
	if !waitFor(func() bool { return tr.Status().State == transport.StateConnected }, 3*time.Second) {
		t.Fatalf("never connected: %+v", tr.Status())
	}
	// The session token and own MID must have persisted for the next start.
	if got := tr.getSession(sessionToken); got != "tok123" {
		t.Fatalf("persisted token = %q, want tok123", got)
	}
	if got := tr.meID(); got != "abcdefgh1234=" {
		t.Fatalf("own mid = %q", got)
	}

	// Send a message.
	ref, err := tr.Send(transport.Address{Transport: "viber", ID: "9607988692"}, "hello from zcoms")
	if err != nil {
		t.Fatal(err)
	}
	if ref.ID != "msgtok1" || ref.ChatID != "9607988692" {
		t.Fatalf("MsgRef = %+v", ref)
	}

	// The inbound push must arrive on the shared channel and be stored.
	var in transport.Inbound
	select {
	case in = <-inbound:
	case <-time.After(3 * time.Second):
		t.Fatal("inbound message never arrived")
	}
	if in.Text != "hey there" || in.Sender != "Shanna" || in.From.ID != "9607988692" || in.FromSelf {
		t.Fatalf("inbound = %+v", in)
	}
	unread, err := tr.Unread()
	if err != nil {
		t.Fatal(err)
	}
	if len(unread) != 1 || unread[0].Text != "hey there" {
		t.Fatalf("unread = %+v", unread)
	}

	cancel()
	// Start returns after Stop; give it a moment, then the DB must be closed.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if tr.Status().State == transport.StateDisconnected {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitFor(cond func() bool, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return cond()
}

func writeFrame(t *testing.T, conn net.Conn, f *Frame) {
	t.Helper()
	wire, err := EncodeFrame(f)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(wire); err != nil {
		t.Fatal(err)
	}
}
