package viber

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Zouriel/zcoms/internal/comms/transport"

	_ "modernc.org/sqlite" // pure-Go sqlite driver (registered as "sqlite")
)

// Compile-time guarantees the transport satisfies the hub contracts.
var (
	_ transport.Transport  = (*Transport)(nil)
	_ transport.QRProvider = (*Transport)(nil)
	_ transport.Actor      = (*Transport)(nil)
	_ transport.Reader     = (*Transport)(nil)
)

// DefaultGateway is Viber's main RCS gateway host (from the desktop's own
// endpoint resolution). The port/TLS strategy is pinned in VIBER-SPEC.md
// phase A; 443 is the desktop's HTTPS strategy placeholder.
const DefaultGateway = "chats.viber.com:443"

// Transport is one connected Viber account.
type Transport struct {
	dbPath  string
	gateway string

	mu      sync.Mutex
	client  *Client
	status  transport.ConnStatus
	qr      string // current QR payload while State==action_required/needs_qr
	me      string // own MID, for FromSelf
	inbound chan<- transport.Inbound
	ctx     context.Context
	db      *sql.DB // session + history; also holds zc_messages
	policy  transport.GroupPolicy
}

// New returns a Viber transport whose session persists at dbPath
// (e.g. ~/.config/zcoms/viber.db), aimed at the default gateway.
func New(dbPath string) *Transport {
	return &Transport{
		dbPath:  dbPath,
		gateway: DefaultGateway,
		status:  transport.ConnStatus{State: transport.StateDisconnected, Since: time.Now()},
	}
}

// NewWithGateway returns a transport aimed at a specific gateway (tests, or
// pinning a different Viber transport strategy).
func NewWithGateway(dbPath, gateway string) *Transport {
	t := New(dbPath)
	t.gateway = gateway
	return t
}

func (t *Transport) Name() string { return "viber" }

// Caps: Viber receives, sends files and supports groups, but has no
// synchronous blocking-ask — it gets the async reply path.
func (t *Transport) Caps() transport.Caps {
	return transport.Caps{Receive: true, Files: true, Groups: true}
}

func (t *Transport) Status() transport.ConnStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status
}

// CurrentQR returns the QR payload to render while pairing (empty otherwise).
// Satisfies transport.QRProvider so the connectors page can show it.
func (t *Transport) CurrentQR() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status.State == transport.StateActionRequired && t.status.Detail == transport.NeedsQR {
		return t.qr
	}
	return ""
}

func (t *Transport) setStatus(state, detail string) {
	t.mu.Lock()
	t.status = transport.ConnStatus{State: state, Detail: detail, Since: time.Now()}
	if state != transport.StateActionRequired {
		t.qr = ""
	}
	t.mu.Unlock()
}

func (t *Transport) setQR(code string) {
	t.mu.Lock()
	t.status = transport.ConnStatus{State: transport.StateActionRequired, Detail: transport.NeedsQR, Since: time.Now()}
	t.qr = code
	t.mu.Unlock()
}

func (t *Transport) meID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.me
}

// Start opens the session store, dials the gateway, and drives the auth/
// pairing flow: an existing device token re-authenticates, otherwise QR
// pairing (the linked-device model WhatsApp users already know). It blocks
// until ctx is cancelled.
func (t *Transport) Start(ctx context.Context, inbound chan<- transport.Inbound) error {
	t.inbound = inbound
	t.ctx = ctx
	t.setStatus(transport.StateConnecting, "")

	if err := os.MkdirAll(filepath.Dir(t.dbPath), 0o700); err != nil {
		t.setStatus(transport.StateError, err.Error())
		return err
	}
	db, err := sql.Open("sqlite", "file:"+t.dbPath+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		t.setStatus(transport.StateError, err.Error())
		return err
	}
	t.mu.Lock()
	t.db = db
	t.mu.Unlock()
	if err := t.initMessageStore(); err != nil {
		t.setStatus(transport.StateError, err.Error())
		return err
	}

	client := NewClient(t.gateway)
	t.mu.Lock()
	t.client = client
	t.mu.Unlock()

	// Pairing pushes: the gateway drives the state machine from these when
	// the token handshake asks for pairing.
	client.On(OpQrCodeUrl, t.onQrCode)
	client.On(OpQrCodeExpired, t.onQrCodeExpired)
	client.On(OpPairSuccess, t.onPairSuccess)
	client.On(OpMessageReceived, t.onMessage)
	client.On(OpGroupMessageReceived, t.onGroupMessage)

	if err := t.connect(ctx, client); err != nil {
		return err
	}

	<-ctx.Done()
	return t.Stop()
}

// connect dials the gateway and runs the token handshake.
func (t *Transport) connect(ctx context.Context, client *Client) error {
	if err := client.Dial(ctx); err != nil {
		t.setStatus(transport.StateError, err.Error())
		return fmt.Errorf("dial %s: %w", t.gateway, err)
	}
	return t.handshake(ctx, client)
}

// handshake authenticates with the stored device token. On success the
// transport is connected; on a reject (or no reply in time) it falls back to
// QR pairing, which the pushed QrCodeUrl/PairSuccess frames complete — the
// socket stays open for that.
func (t *Transport) handshake(ctx context.Context, client *Client) error {
	token := t.getSession(sessionToken)
	reply, err := client.Do(ctx, OpClientTokenRequest, map[string]any{"device_token": token})
	if err == nil {
		if tok, mid, name, ok := tokenFromReply(reply); ok {
			t.setSession(sessionToken, tok)
			if mid != "" {
				t.setSession(sessionMID, mid)
				t.mu.Lock()
				t.me = mid
				t.mu.Unlock()
			}
			if name != "" {
				t.setSession(sessionName, name)
			}
			t.setStatus(transport.StateConnected, "")
			return nil
		}
	}
	// No token in the reply (or no reply in time): fall back to pairing.
	// Pushes can land on the read loop while this goroutine is waking up,
	// so only claim the pairing state if nothing already moved it forward.
	t.mu.Lock()
	st := t.status.State
	t.mu.Unlock()
	if st == transport.StateConnecting {
		t.setStatus(transport.StateActionRequired, transport.NeedsQR)
	}
	return nil
}

// tokenFromReply extracts the device token (and own identity) from a
// ClientTokenReply / PairSuccess payload. ok is false when the reply carries
// no token — meaning pairing is still required.
func tokenFromReply(f *Frame) (token, mid, name string, ok bool) {
	var p struct {
		DeviceToken string `json:"deviceToken"`
		Token       string `json:"token"`
		MID         string `json:"mid"`
		Name        string `json:"name"`
	}
	if err := json.Unmarshal(f.Payload, &p); err != nil {
		return "", "", "", false
	}
	tok := p.DeviceToken
	if tok == "" {
		tok = p.Token
	}
	if tok == "" {
		return "", "", "", false
	}
	return tok, p.MID, p.Name, true
}

func (t *Transport) onQrCode(f *Frame) {
	var p struct {
		QrCodeURL string `json:"qrCodeUrl"`
		URL       string `json:"url"`
	}
	_ = json.Unmarshal(f.Payload, &p)
	code := p.QrCodeURL
	if code == "" {
		code = p.URL
	}
	if code == "" {
		code = string(f.Payload) // raw fallback: still something to render
	}
	t.setQR(code)
}

func (t *Transport) onQrCodeExpired(*Frame) {
	// The pairing QR is dead: drop it so the UI doesn't offer a stale code,
	// and stay in action_required for a fresh push (or a reconnect action).
	t.mu.Lock()
	t.qr = ""
	t.mu.Unlock()
	t.setStatus(transport.StateActionRequired, transport.NeedsQR)
}

func (t *Transport) onPairSuccess(f *Frame) {
	if tok, mid, name, ok := tokenFromReply(f); ok {
		t.setSession(sessionToken, tok)
		if mid != "" {
			t.setSession(sessionMID, mid)
			t.mu.Lock()
			t.me = mid
			t.mu.Unlock()
		}
		if name != "" {
			t.setSession(sessionName, name)
		}
	}
	t.setStatus(transport.StateConnected, "")
}

// onMessage turns a pushed 1:1 MessageReceived into an Inbound: stored (so
// read/unread works) and fanned into the hub channel.
func (t *Transport) onMessage(f *Frame) {
	m := parseMessage(f)
	chat := m.chat
	if chat == "" {
		return
	}
	fromMe := m.senderID != "" && m.senderID == t.meID()
	kind := m.kind
	if kind == "" {
		kind = "messageText"
	}
	t.storeMessage(messageRow{
		chat:   chat,
		msgID:  m.msgID,
		sender: m.senderName,
		text:   m.text,
		kind:   kind,
		file:   m.file,
		fromMe: fromMe,
		ts:     m.at,
		unread: !fromMe,
	})
	if t.inbound == nil {
		return
	}
	t.inbound <- transport.Inbound{
		From:      transport.Address{Transport: "viber", ID: chat},
		FromSelf:  fromMe,
		Sender:    m.senderName,
		SenderID:  m.senderID,
		Text:      m.text,
		Kind:      kind,
		Files:     fileOrNone(m.file),
		MessageID: m.msgID,
		At:        m.at,
	}
}

// onGroupMessage turns a pushed GroupMessageReceived into a stored group
// message and (when the registry has the group configured) a group Inbound.
func (t *Transport) onGroupMessage(f *Frame) {
	m := parseMessage(f)
	chat := m.chat
	if chat == "" {
		return
	}
	flags := t.groupFlags(chat)
	if !flags.Listen && !flags.Follow {
		return // an unconfigured group: not stored, not emitted
	}
	t.storeMessage(messageRow{
		chat:     chat,
		msgID:    m.msgID,
		sender:   m.senderName,
		senderID: m.senderID,
		text:     m.text,
		kind:     m.kind,
		file:     m.file,
		ts:       m.at,
		isGroup:  true,
		replyTo:  m.replyTo,
	})
	if t.inbound == nil || !flags.Listen {
		return
	}
	t.inbound <- transport.Inbound{
		From:      transport.Address{Transport: "viber", ID: chat},
		Group:     true,
		GroupName: chat,
		SenderID:  m.senderID,
		Sender:    m.senderName,
		Text:      m.text,
		Kind:      m.kind,
		Files:     fileOrNone(m.file),
		MessageID: m.msgID,
		At:        m.at,
	}
}

// wireMessage is the tolerant shape of a MessageReceived /
// GroupMessageReceived payload; field names follow the desktop's JSON-side
// vocabulary and phase A pins the exact binary one.
type wireMessage struct {
	chat, msgID, text, kind, file string
	senderName, senderID, replyTo string
	at                            time.Time
}

func parseMessage(f *Frame) wireMessage {
	var p struct {
		Chat        string `json:"chat"`
		Token       string `json:"token"`
		ServerMsgID string `json:"server_msg_id"`
		Text        string `json:"text"`
		Type        string `json:"type"`
		Sender      struct {
			Name string `json:"name"`
			MID  string `json:"mid"`
		} `json:"sender"`
		ServerTS int64 `json:"server_ts"`
		ReplyTo  *struct {
			ServerMsgID string `json:"server_msg_id"`
		} `json:"reply_to"`
		Attachments []struct {
			URL  string `json:"url"`
			Name string `json:"file_name"`
		} `json:"attachments"`
	}
	_ = json.Unmarshal(f.Payload, &p)

	m := wireMessage{
		chat:       p.Chat,
		msgID:      p.ServerMsgID,
		senderName: p.Sender.Name,
		senderID:   p.Sender.MID,
		text:       p.Text,
		kind:       p.Type,
	}
	if m.chat == "" {
		m.chat = p.Token
	}
	if m.msgID == "" && m.chat != "" && p.ServerTS > 0 {
		// No message id in the push: derive a stable one from the chat and
		// timestamp so redelivery still dedupes.
		m.msgID = fmt.Sprintf("%s-%d", m.chat, p.ServerTS)
	}
	if p.ReplyTo != nil {
		m.replyTo = p.ReplyTo.ServerMsgID
	}
	if len(p.Attachments) > 0 {
		a := p.Attachments[0]
		m.file = a.Name
		if m.file == "" {
			m.file = a.URL
		}
	}
	if p.ServerTS > 0 {
		m.at = time.Unix(p.ServerTS, 0)
	} else {
		m.at = time.Now()
	}
	return m
}

func fileOrNone(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

// Stop closes the session and store.
func (t *Transport) Stop() error {
	t.mu.Lock()
	c, db := t.client, t.db
	t.client, t.db = nil, nil
	t.mu.Unlock()
	if c != nil {
		c.Close()
	}
	if db != nil {
		db.Close()
	}
	t.setStatus(transport.StateDisconnected, "")
	return nil
}

// Action runs a named lifecycle action from the connectors page:
//   - "reconnect": re-run the handshake on the live socket (or re-dial when
//     it's gone); a stale QR is replaced by a fresh pairing push.
//   - "logout": drop the stored session and leave the transport in
//     action_required/needs_qr for a fresh pairing.
func (t *Transport) Action(name string) error {
	switch name {
	case "reconnect":
		t.mu.Lock()
		client := t.client
		t.mu.Unlock()
		if client == nil {
			return fmt.Errorf("viber: transport not running")
		}
		if client.Connected() {
			go t.handshake(t.ctx, client)
		} else {
			go func() {
				_ = t.connect(t.ctx, client)
			}()
		}
		return nil
	case "logout":
		t.mu.Lock()
		client, db := t.client, t.db
		t.mu.Unlock()
		if db != nil {
			_, _ = db.Exec(`DELETE FROM zc_viber_session`)
		}
		if client != nil {
			client.Close()
		}
		t.mu.Lock()
		t.me = ""
		t.mu.Unlock()
		t.setStatus(transport.StateActionRequired, transport.NeedsQR)
		return nil
	default:
		return fmt.Errorf("viber: unknown action %q", name)
	}
}

// Send posts plain text.
func (t *Transport) Send(to transport.Address, text string) (transport.MsgRef, error) {
	return t.sendPayload(to, "", map[string]any{"chat": to.ID, "text": text})
}

// SendWith posts text quoting a message and tagging members.
func (t *Transport) SendWith(to transport.Address, text string, o transport.SendOptions) (transport.MsgRef, error) {
	payload := map[string]any{"chat": to.ID, "text": text}
	if o.ReplyTo != "" {
		payload["reply_to"] = o.ReplyTo
	}
	if len(o.Mentions) > 0 {
		payload["mentions"] = o.Mentions
	}
	return t.sendPayload(to, "", payload)
}

// SendFile posts a file with a caption.
func (t *Transport) SendFile(to transport.Address, path, caption string) (transport.MsgRef, error) {
	return t.SendFileWith(to, path, caption, transport.SendOptions{})
}

// SendFileWith posts a file quoting a message. MVP inlines the payload as
// base64; VIBER-SPEC.md phase B moves big files onto the media upload
// endpoints (GetDownloadDetails family) the desktop uses.
func (t *Transport) SendFileWith(to transport.Address, path, caption string, o transport.SendOptions) (transport.MsgRef, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return transport.MsgRef{}, err
	}
	kind := mime.TypeByExtension(filepath.Ext(path))
	if kind == "" {
		kind = "application/octet-stream"
	}
	attachment := map[string]any{
		"name": filepath.Base(path),
		"mime": kind,
		"data": base64.StdEncoding.EncodeToString(data),
	}
	payload := map[string]any{"chat": to.ID, "text": caption, "attachment": attachment}
	if o.ReplyTo != "" {
		payload["reply_to"] = o.ReplyTo
	}
	return t.sendPayload(to, filepath.Base(path), payload)
}

// sendPayload issues SendMessage and stores the sent row on success.
func (t *Transport) sendPayload(to transport.Address, label string, payload map[string]any) (transport.MsgRef, error) {
	c, err := t.connected()
	if err != nil {
		return transport.MsgRef{}, err
	}
	reply, err := c.Do(t.ctx, OpSendMessage, payload)
	if err != nil {
		return transport.MsgRef{}, err
	}
	if reply.Status != 0 {
		return transport.MsgRef{}, fmt.Errorf("viber: SendMessage rejected (status %d)", reply.Status)
	}
	var p struct {
		Token        string `json:"token"`
		MessageToken string `json:"message_token"`
		Chat         string `json:"chat"`
	}
	_ = json.Unmarshal(reply.Payload, &p)
	id := p.Token
	if id == "" {
		id = p.MessageToken
	}
	chat := p.Chat
	if chat == "" {
		chat = to.ID
	}
	if id != "" {
		text, _ := payload["text"].(string)
		kind := "messageText"
		if _, ok := payload["attachment"]; ok {
			kind = "messageFile"
		}
		var file string
		if att, ok := payload["attachment"].(map[string]any); ok {
			file, _ = att["name"].(string)
		}
		t.storeMessage(messageRow{chat: chat, msgID: id, fromMe: true, text: text, kind: kind, file: file, ts: time.Now()})
	}
	return transport.MsgRef{ID: id, ChatID: chat, Label: label}, nil
}

func (t *Transport) connected() (*Client, error) {
	t.mu.Lock()
	c, st := t.client, t.status
	t.mu.Unlock()
	if c == nil || st.State != transport.StateConnected {
		return nil, fmt.Errorf("viber: not connected (%s)", st.State)
	}
	return c, nil
}
