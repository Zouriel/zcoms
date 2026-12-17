package viber

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Zouriel/zcoms/internal/comms/transport"
)

var _ transport.Grouper = (*Transport)(nil)

// groupOpTimeout bounds one group op, like WhatsApp's.
const groupOpTimeout = 30 * time.Second

// SetGroupPolicy hands the transport the registry lookup. Without one every
// group is off: nothing stored, nothing emitted.
func (t *Transport) SetGroupPolicy(p transport.GroupPolicy) {
	t.mu.Lock()
	t.policy = p
	t.mu.Unlock()
}

// groupFlags consults the registry for a chat's listen/follow flags.
func (t *Transport) groupFlags(chat string) transport.GroupFlags {
	t.mu.Lock()
	p := t.policy
	t.mu.Unlock()
	if p == nil {
		return transport.GroupFlags{}
	}
	return p("viber", chat)
}

// opCtx bounds a single group op off the Start ctx.
func (t *Transport) opCtx() (context.Context, context.CancelFunc) {
	t.mu.Lock()
	ctx := t.ctx
	t.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, groupOpTimeout)
}

// CreateGroup creates a Viber group/community. Members are native addresses
// (MIDs or phone numbers); the hub resolves names before calling.
func (t *Transport) CreateGroup(name string, members []string) (transport.GroupInfo, error) {
	c, err := t.connected()
	if err != nil {
		return transport.GroupInfo{}, err
	}
	ctx, cancel := t.opCtx()
	defer cancel()
	reply, err := c.Do(ctx, OpCreateGroup, map[string]any{"name": name, "members": members})
	if err != nil {
		return transport.GroupInfo{}, err
	}
	var p struct {
		GroupID string `json:"group_id"`
		ID      string `json:"id"`
		Name    string `json:"name"`
	}
	_ = json.Unmarshal(reply.Payload, &p)
	gid := p.GroupID
	if gid == "" {
		gid = p.ID
	}
	if gid == "" {
		return transport.GroupInfo{}, fmt.Errorf("viber: CreateGroup reply carries no group id")
	}
	outName := p.Name
	if outName == "" {
		outName = name
	}
	return transport.GroupInfo{NativeID: gid, Name: outName}, nil
}

// AddGroupMembers adds members to an existing group.
func (t *Transport) AddGroupMembers(group string, members []string) error {
	c, err := t.connected()
	if err != nil {
		return err
	}
	ctx, cancel := t.opCtx()
	defer cancel()
	_, err = c.Do(ctx, OpGroupAddMembers, map[string]any{"chat": group, "members": members})
	return err
}

// Groups lists the groups the account is in. The desktop recovers the group
// list with RecoverGroups on a fresh session; we reuse that op, tolerating
// both the object-wrapped and the bare-list reply shapes.
func (t *Transport) Groups() ([]transport.GroupInfo, error) {
	c, err := t.connected()
	if err != nil {
		return nil, err
	}
	ctx, cancel := t.opCtx()
	defer cancel()
	reply, err := c.Do(ctx, OpRecoverGroups, map[string]any{})
	if err != nil {
		return nil, err
	}
	var out []transport.GroupInfo
	var p struct {
		Groups []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"groups"`
	}
	if json.Unmarshal(reply.Payload, &p) == nil {
		for _, g := range p.Groups {
			if g.ID != "" {
				out = append(out, transport.GroupInfo{NativeID: g.ID, Name: g.Name})
			}
		}
	}
	if len(out) == 0 {
		var list []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if json.Unmarshal(reply.Payload, &list) == nil {
			for _, g := range list {
				if g.ID != "" {
					out = append(out, transport.GroupInfo{NativeID: g.ID, Name: g.Name})
				}
			}
		}
	}
	return out, nil
}

// GroupMembers lists a group's members.
func (t *Transport) GroupMembers(group string) ([]transport.GroupMember, error) {
	c, err := t.connected()
	if err != nil {
		return nil, err
	}
	ctx, cancel := t.opCtx()
	defer cancel()
	reply, err := c.Do(ctx, OpGetGroupInfo, map[string]any{"chat": group})
	if err != nil {
		return nil, err
	}
	var p struct {
		Members []struct {
			MID  string `json:"mid"`
			Name string `json:"name"`
		} `json:"members"`
	}
	_ = json.Unmarshal(reply.Payload, &p)
	out := make([]transport.GroupMember, 0, len(p.Members))
	for _, m := range p.Members {
		out = append(out, transport.GroupMember{ID: m.MID, Name: m.Name, IsSelf: m.MID != "" && m.MID == t.meID()})
	}
	return out, nil
}

// GroupHistory reads a group window from the local store. Only listen and
// follow groups store messages; for others it is empty.
func (t *Transport) GroupHistory(group string, q transport.GroupQuery) ([]transport.GroupMessage, error) {
	t.mu.Lock()
	db := t.db
	t.mu.Unlock()
	if db == nil {
		return nil, errors.New("viber message store not open")
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	const cols = `id, COALESCE(msg_id,''), COALESCE(sender_id,''), COALESCE(sender,''), from_me, COALESCE(text,''), COALESCE(kind,''), ts, COALESCE(reply_to,'')`
	anchor := func(msgID string) (int64, int64, error) {
		var id, ts int64
		err := db.QueryRow(`SELECT id, ts FROM zc_messages WHERE chat_id=? AND msg_id=? AND is_group=1`, group, msgID).Scan(&id, &ts)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, fmt.Errorf("message %s is not in the stored history", msgID)
		}
		return id, ts, err
	}
	older := func(id, ts int64, n int) ([]transport.GroupMessage, error) {
		rows, err := db.Query(`SELECT `+cols+` FROM zc_messages WHERE chat_id=? AND is_group=1 AND (ts < ? OR (ts = ? AND id < ?))
			ORDER BY ts DESC, id DESC LIMIT ?`, group, ts, ts, id, n)
		if err != nil {
			return nil, err
		}
		out, err := scanGroupRows(rows)
		reverseGroupMsgs(out)
		return out, err
	}

	switch {
	case q.Around != "":
		id, ts, err := anchor(q.Around)
		if err != nil {
			return nil, err
		}
		before, err := older(id, ts, limit)
		if err != nil {
			return nil, err
		}
		rows, err := db.Query(`SELECT `+cols+` FROM zc_messages WHERE chat_id=? AND is_group=1 AND (ts > ? OR (ts = ? AND id >= ?))
			ORDER BY ts ASC, id ASC LIMIT ?`, group, ts, ts, id, limit+1)
		if err != nil {
			return nil, err
		}
		after, err := scanGroupRows(rows)
		return append(before, after...), err
	case q.Before != "":
		id, ts, err := anchor(q.Before)
		if err != nil {
			return nil, err
		}
		return older(id, ts, limit)
	case !q.Since.IsZero():
		rows, err := db.Query(`SELECT `+cols+` FROM zc_messages WHERE chat_id=? AND is_group=1 AND ts >= ?
			ORDER BY ts ASC, id ASC LIMIT ?`, group, q.Since.Unix(), limit)
		if err != nil {
			return nil, err
		}
		return scanGroupRows(rows)
	}
	return older(1<<62, 1<<62, limit)
}

func scanGroupRows(rows *sql.Rows) ([]transport.GroupMessage, error) {
	defer rows.Close()
	var out []transport.GroupMessage
	for rows.Next() {
		var m transport.GroupMessage
		var id, ts int64
		var fromMe int
		if err := rows.Scan(&id, &m.ID, &m.SenderID, &m.SenderName, &fromMe, &m.Text, &m.Kind, &ts, &m.ReplyToID); err != nil {
			return nil, err
		}
		m.Outgoing = fromMe != 0
		m.At = time.Unix(ts, 0)
		out = append(out, m)
	}
	return out, rows.Err()
}

func reverseGroupMsgs(ms []transport.GroupMessage) {
	for i, j := 0, len(ms)-1; i < j; i, j = i+1, j-1 {
		ms[i], ms[j] = ms[j], ms[i]
	}
}
