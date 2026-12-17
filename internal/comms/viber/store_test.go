package viber

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/Zouriel/zcoms/internal/comms/transport"

	_ "modernc.org/sqlite"
)

func newTestTransport(t *testing.T) *Transport {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "v.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	tr := New(filepath.Join(t.TempDir(), "unused.db"))
	tr.db = db
	if err := tr.initMessageStore(); err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestSessionStore(t *testing.T) {
	tr := newTestTransport(t)
	if got := tr.getSession(sessionToken); got != "" {
		t.Fatalf("fresh session = %q, want empty", got)
	}
	tr.setSession(sessionToken, "tok123")
	tr.setSession(sessionMID, "abcdefgh1234=")
	if got := tr.getSession(sessionToken); got != "tok123" {
		t.Fatalf("session token = %q", got)
	}
	// Upsert, not duplicate.
	tr.setSession(sessionToken, "tok456")
	if got := tr.getSession(sessionToken); got != "tok456" {
		t.Fatalf("after upsert = %q, want tok456", got)
	}
	if got := tr.getSession(sessionMID); got != "abcdefgh1234=" {
		t.Fatalf("own mid = %q", got)
	}
}

func TestMessageStore(t *testing.T) {
	tr := newTestTransport(t)
	now := time.Now()

	tr.storeMessage(messageRow{chat: "9607988692", msgID: "m1", sender: "Shanna", text: "hey", kind: "messageText", ts: now.Add(-2 * time.Minute), unread: true})
	tr.storeMessage(messageRow{chat: "9607988692", msgID: "m2", fromMe: true, text: "yo", kind: "messageText", ts: now.Add(-time.Minute)})

	// History is oldest-first.
	hist, err := tr.History("9607988692", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 2 {
		t.Fatalf("history len = %d, want 2", len(hist))
	}
	if hist[0].Text != "hey" || hist[1].Text != "yo" || !hist[1].FromMe {
		t.Fatalf("history = %+v", hist)
	}

	// Only inbound, unread messages surface.
	unread, err := tr.Unread()
	if err != nil {
		t.Fatal(err)
	}
	if len(unread) != 1 || unread[0].MessageID != "m1" || unread[0].From.Transport != "viber" {
		t.Fatalf("unread = %+v", unread)
	}

	if err := tr.MarkRead("9607988692", []string{"m1"}); err != nil {
		t.Fatal(err)
	}
	unread, _ = tr.Unread()
	if len(unread) != 0 {
		t.Fatalf("unread after MarkRead = %+v", unread)
	}

	// Redelivery dedupes on (chat, msg_id).
	tr.storeMessage(messageRow{chat: "9607988692", msgID: "m1", sender: "Shanna", text: "hey (redelivered)", kind: "messageText", ts: now, unread: true})
	hist, _ = tr.History("9607988692", 10)
	if len(hist) != 2 {
		t.Fatalf("after redelivery history len = %d, want 2", len(hist))
	}
}

func TestGroupHistory(t *testing.T) {
	tr := newTestTransport(t)
	base := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	tr.storeMessage(messageRow{chat: "grp1", msgID: "g1", sender: "Ali", senderID: "aaaa", text: "first", kind: "messageText", ts: base, isGroup: true})
	tr.storeMessage(messageRow{chat: "grp1", msgID: "g2", sender: "Shanna", senderID: "bbbb", text: "second", kind: "messageText", ts: base.Add(time.Minute), isGroup: true, replyTo: "g1"})

	// Latest window, oldest-first.
	msgs, err := tr.GroupHistory("grp1", transport.GroupQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].Text != "first" || msgs[1].ReplyToID != "g1" {
		t.Fatalf("group history = %+v", msgs)
	}

	// Since window.
	msgs, err = tr.GroupHistory("grp1", transport.GroupQuery{Since: base.Add(30 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Text != "second" {
		t.Fatalf("since window = %+v", msgs)
	}
}
