package viber

import (
	"strings"
	"time"

	"github.com/Zouriel/zcoms/internal/comms/transport"
)

// The Viber transport keeps its session (device token, own MID/name) and its
// message history in one SQLite DB, so the daemon can serve read/unread/
// mark_read for Viber the way it does for Telegram and WhatsApp. Viber
// exposes messages only as live events (and sync pushes) — there is no
// queryable server-side backlog — so we persist everything we see.

// Session store keys.
const (
	sessionToken = "device_token"
	sessionMID   = "own_mid"
	sessionName  = "own_name"
)

func (t *Transport) initMessageStore() error {
	t.mu.Lock()
	db := t.db
	t.mu.Unlock()
	if db == nil {
		return nil
	}
	_, err := db.Exec(`
CREATE TABLE IF NOT EXISTS zc_messages (
  id        INTEGER PRIMARY KEY AUTOINCREMENT,
  chat_id   TEXT NOT NULL,
  msg_id    TEXT,
  sender    TEXT,
  from_me   INTEGER NOT NULL DEFAULT 0,
  text      TEXT,
  kind      TEXT,
  file      TEXT,
  ts        INTEGER NOT NULL,
  unread    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_zc_viber_chat ON zc_messages(chat_id, ts);
CREATE INDEX IF NOT EXISTS idx_zc_viber_unread ON zc_messages(unread);
-- One row per (chat, message id): a redelivered message (on reconnect /
-- history sync) is ignored on insert, so it never re-surfaces as unread
-- after being read.
CREATE UNIQUE INDEX IF NOT EXISTS idx_zc_viber_unique ON zc_messages(chat_id, msg_id);
CREATE TABLE IF NOT EXISTS zc_viber_session (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);`)
	if err != nil {
		return err
	}
	// Group columns: group rows are never unread, carry the sender's MID, and
	// the id of the message they reply to.
	for _, col := range []string{"is_group INTEGER NOT NULL DEFAULT 0", "sender_id TEXT", "reply_to TEXT"} {
		if _, err := db.Exec(`ALTER TABLE zc_messages ADD COLUMN ` + col); err != nil &&
			!strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return err
		}
	}
	return nil
}

// getSession reads one session key ("" when unset).
func (t *Transport) getSession(key string) string {
	t.mu.Lock()
	db := t.db
	t.mu.Unlock()
	if db == nil {
		return ""
	}
	var v string
	_ = db.QueryRow(`SELECT value FROM zc_viber_session WHERE key=?`, key).Scan(&v)
	return v
}

// setSession writes one session key (best-effort: pairing must survive
// restarts, but a storage failure shouldn't kill the socket).
func (t *Transport) setSession(key, value string) {
	t.mu.Lock()
	db := t.db
	t.mu.Unlock()
	if db == nil {
		return
	}
	_, _ = db.Exec(`INSERT INTO zc_viber_session(key, value) VALUES(?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
}

// messageRow is one stored message in either direction, 1:1 or group.
type messageRow struct {
	chat, msgID, sender, text, kind, file string
	fromMe, unread                        bool
	ts                                    time.Time
	isGroup                               bool
	senderID, replyTo                     string
}

// storeMessage records one message. Best-effort: a storage failure must never
// break send/receive, so errors are swallowed (the transport keeps going).
func (t *Transport) storeMessage(r messageRow) {
	t.mu.Lock()
	db := t.db
	t.mu.Unlock()
	if db == nil {
		return
	}
	fm, ur, ig := 0, 0, 0
	if r.fromMe {
		fm = 1
	}
	if r.unread {
		ur = 1
	}
	if r.isGroup {
		ig = 1
	}
	if r.ts.IsZero() {
		r.ts = time.Now()
	}
	_, _ = db.Exec(`INSERT OR IGNORE INTO zc_messages(chat_id, msg_id, sender, from_me, text, kind, file, ts, unread, is_group, sender_id, reply_to)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.chat, r.msgID, r.sender, fm, r.text, r.kind, nullStr(r.file), r.ts.Unix(), ur, ig, nullStr(r.senderID), nullStr(r.replyTo))
}

// markReadByIDs clears the unread flag for the given message ids across all
// chats (Viber message tokens are globally unique, so no chat is needed).
// Used when the owner reads a chat on another device, so triage never
// digests a message the owner already saw.
func (t *Transport) markReadByIDs(ids []string) {
	t.mu.Lock()
	db := t.db
	t.mu.Unlock()
	if db == nil || len(ids) == 0 {
		return
	}
	ph := strings.TrimRight(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	_, _ = db.Exec(`UPDATE zc_messages SET unread=0 WHERE msg_id IN (`+ph+`)`, args...)
}

// History returns the last `count` messages of a chat, oldest-first.
func (t *Transport) History(chatID string, count int) ([]transport.HistMessage, error) {
	t.mu.Lock()
	db := t.db
	t.mu.Unlock()
	if db == nil {
		return nil, nil
	}
	if count <= 0 {
		count = 20
	}
	rows, err := db.Query(`SELECT COALESCE(msg_id,''), COALESCE(sender,''), from_me, COALESCE(text,''), COALESCE(kind,''), COALESCE(file,''), ts
		FROM zc_messages WHERE chat_id=? ORDER BY ts DESC, id DESC LIMIT ?`, chatID, count)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []transport.HistMessage
	for rows.Next() {
		var m transport.HistMessage
		var fromMe int
		var ts int64
		if err := rows.Scan(&m.MessageID, &m.Sender, &fromMe, &m.Text, &m.Kind, &m.File, &ts); err != nil {
			return nil, err
		}
		m.FromMe = fromMe != 0
		m.At = time.Unix(ts, 0)
		out = append(out, m)
	}
	// Reverse to oldest-first.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

// Unread returns messages others sent that haven't been triaged yet, as
// Inbounds (so the hub maps them like any inbound).
func (t *Transport) Unread() ([]transport.Inbound, error) {
	t.mu.Lock()
	db := t.db
	t.mu.Unlock()
	if db == nil {
		return nil, nil
	}
	rows, err := db.Query(`SELECT chat_id, COALESCE(msg_id,''), COALESCE(sender,''), COALESCE(text,''), COALESCE(kind,''), COALESCE(file,''), ts
		FROM zc_messages WHERE unread=1 AND from_me=0 AND is_group=0 ORDER BY ts ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []transport.Inbound
	for rows.Next() {
		var chat, msgID, sender, text, kind, file string
		var ts int64
		if err := rows.Scan(&chat, &msgID, &sender, &text, &kind, &file, &ts); err != nil {
			return nil, err
		}
		in := transport.Inbound{
			From:      transport.Address{Transport: "viber", ID: chat},
			Sender:    sender,
			Text:      text,
			Kind:      kind,
			MessageID: msgID,
			At:        time.Unix(ts, 0),
		}
		if file != "" {
			in.Files = []string{file}
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// MarkRead clears the unread flag for the given messages in a chat.
func (t *Transport) MarkRead(chatID string, msgIDs []string) error {
	t.mu.Lock()
	db := t.db
	t.mu.Unlock()
	if db == nil || len(msgIDs) == 0 {
		return nil
	}
	ph := strings.TrimRight(strings.Repeat("?,", len(msgIDs)), ",")
	args := make([]any, 0, len(msgIDs)+1)
	args = append(args, chatID)
	for _, id := range msgIDs {
		args = append(args, id)
	}
	_, err := db.Exec(`UPDATE zc_messages SET unread=0 WHERE chat_id=? AND msg_id IN (`+ph+`)`, args...)
	return err
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
