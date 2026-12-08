package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/id"
)

type Store struct {
	db         *dbutil.Database
	exclusions roomExclusions
}

func (s *Store) Init(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS mcp_kv (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS mcp_messages (
			event_id TEXT PRIMARY KEY,
			room_id TEXT NOT NULL,
			sender TEXT NOT NULL,
			sender_name TEXT NOT NULL DEFAULT '',
			ts INTEGER NOT NULL,
			kind TEXT NOT NULL,
			body TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS mcp_messages_room_ts ON mcp_messages (room_id, ts)`,
		`CREATE INDEX IF NOT EXISTS mcp_messages_room_sender ON mcp_messages (room_id, sender)`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS mcp_messages_fts USING fts5(body, sender_name, event_id UNINDEXED, tokenize = 'unicode61 remove_diacritics 2')`,
		`CREATE TABLE IF NOT EXISTS mcp_room_activity (
			room_id TEXT PRIMARY KEY,
			ts INTEGER NOT NULL DEFAULT 0,
			preview TEXT NOT NULL DEFAULT '',
			sender TEXT NOT NULL DEFAULT '',
			unread INTEGER NOT NULL DEFAULT 0,
			highlights INTEGER NOT NULL DEFAULT 0
		)`,
	}
	for _, q := range stmts {
		if _, err := s.db.Exec(ctx, q); err != nil {
			return err
		}
	}
	v, _ := s.GetKV(ctx, "schema_version")
	// v2: previews used to include membership events; rebuild activity and re-run backfill once.
	if v < "2" {
		for _, q := range []string{`DELETE FROM mcp_room_activity`, `DELETE FROM mcp_kv WHERE key LIKE 'backfilled:%'`} {
			if _, err := s.db.Exec(ctx, q); err != nil {
				return err
			}
		}
	}
	// v3: the full-text index stores folded text (ł -> l etc.); rebuild it from the messages table.
	if v < "3" {
		if err := s.rebuildFTS(ctx); err != nil {
			return err
		}
	}
	if v < "3" {
		return s.SetKV(ctx, "schema_version", "3")
	}
	return nil
}

// PurgeExcludedRooms removes every excluded room from all MCP-owned tables
// together, before loading cached activity or starting sync.
func (s *Store) PurgeExcludedRooms(ctx context.Context) error {
	if len(s.exclusions) == 0 {
		return nil
	}
	rooms := make([]any, 0, len(s.exclusions))
	markers := make([]any, 0, len(s.exclusions))
	for roomID := range s.exclusions {
		rooms = append(rooms, roomID.String())
		markers = append(markers, "backfilled:"+roomID.String())
	}
	in := sqlPlaceholders(len(rooms))
	return s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		// The FTS event_id column is unindexed, so only scan it when there is something to delete.
		var hasMessages bool
		if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM mcp_messages WHERE room_id IN (`+in+`))`, rooms...).Scan(&hasMessages); err != nil {
			return err
		}
		if hasMessages {
			for _, q := range []string{
				`DELETE FROM mcp_messages_fts WHERE event_id IN (SELECT event_id FROM mcp_messages WHERE room_id IN (` + in + `))`,
				`DELETE FROM mcp_messages WHERE room_id IN (` + in + `)`,
			} {
				if _, err := s.db.Exec(ctx, q, rooms...); err != nil {
					return err
				}
			}
		}
		if _, err := s.db.Exec(ctx, `DELETE FROM mcp_room_activity WHERE room_id IN (`+in+`)`, rooms...); err != nil {
			return err
		}
		_, err := s.db.Exec(ctx, `DELETE FROM mcp_kv WHERE key IN (`+in+`)`, markers...)
		return err
	})
}

func sqlPlaceholders(n int) string {
	params := make([]string, n)
	for i := range params {
		params[i] = fmt.Sprintf("$%d", i+1)
	}
	return strings.Join(params, ", ")
}

func (s *Store) rebuildFTS(ctx context.Context) error {
	return s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		if _, err := s.db.Exec(ctx, `DELETE FROM mcp_messages_fts`); err != nil {
			return err
		}
		rows, err := s.db.Query(ctx, `SELECT event_id, sender_name, body FROM mcp_messages WHERE body != ''`)
		if err != nil {
			return err
		}
		type row struct{ id, name, body string }
		var all []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.name, &r.body); err != nil {
				rows.Close()
				return err
			}
			all = append(all, r)
		}
		rows.Close()
		for _, r := range all {
			if _, err := s.db.Exec(ctx, `INSERT INTO mcp_messages_fts (body, sender_name, event_id) VALUES ($1, $2, $3)`, foldText(r.body), foldText(r.name), r.id); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) GetKV(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRow(ctx, `SELECT value FROM mcp_kv WHERE key = $1`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *Store) SetKV(ctx context.Context, key, value string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO mcp_kv (key, value) VALUES ($1, $2) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// CheckMatrixDevice rejects opening a store already bound to a different Matrix account or device.
func (s *Store) CheckMatrixDevice(ctx context.Context, user id.UserID, device id.DeviceID) error {
	for _, check := range []struct{ key, value string }{
		{"matrix_user_id", user.String()},
		{"matrix_device_id", device.String()},
	} {
		if check.value == "" {
			continue
		}
		stored, err := s.GetKV(ctx, check.key)
		if err != nil {
			return err
		}
		if stored != "" && stored != check.value {
			return errors.New("store belongs to a different Matrix account or device")
		}
	}
	return nil
}

// BindMatrixDevice pins a store to its Matrix user and device.
func (s *Store) BindMatrixDevice(ctx context.Context, user id.UserID, device id.DeviceID) error {
	return s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		for _, binding := range []struct{ key, value string }{
			{"matrix_user_id", user.String()},
			{"matrix_device_id", device.String()},
		} {
			if _, err := s.db.Exec(ctx, `INSERT INTO mcp_kv (key, value) VALUES ($1, $2) ON CONFLICT (key) DO NOTHING`, binding.key, binding.value); err != nil {
				return err
			}
			stored, err := s.GetKV(ctx, binding.key)
			if err != nil {
				return err
			}
			if stored != binding.value {
				return errors.New("store belongs to a different Matrix account or device")
			}
		}
		return nil
	})
}

func (s *Store) MarkBackfilled(ctx context.Context, roomID id.RoomID) error {
	if err := s.exclusions.check(roomID); err != nil {
		return err
	}
	return s.SetKV(ctx, "backfilled:"+roomID.String(), time.Now().UTC().Format(time.RFC3339))
}

func (s *Store) Index(ctx context.Context, m *Message) error {
	if s.exclusions.contains(id.RoomID(m.RoomID)) || m.EventID == "" {
		return nil
	}
	body := m.Body
	if m.Media != nil && m.Media.Filename != "" && !strings.Contains(body, m.Media.Filename) {
		body = strings.TrimSpace(body + " " + m.Media.Filename)
	}
	return s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		res, err := s.db.Exec(ctx, `INSERT INTO mcp_messages (event_id, room_id, sender, sender_name, ts, kind, body) VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (event_id) DO NOTHING`,
			m.EventID, m.RoomID, m.Sender, m.SenderName, m.TS, m.Kind, body)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 || body == "" {
			return nil
		}
		_, err = s.db.Exec(ctx, `INSERT INTO mcp_messages_fts (body, sender_name, event_id) VALUES ($1, $2, $3)`, foldText(body), foldText(m.SenderName), m.EventID)
		return err
	})
}

func (s *Store) UpdateBody(ctx context.Context, roomID id.RoomID, eventID, sender, body string) error {
	if s.exclusions.contains(roomID) || eventID == "" {
		return nil
	}
	return s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		res, err := s.db.Exec(ctx, `UPDATE mcp_messages SET body = $2 WHERE event_id = $1 AND room_id = $3 AND sender = $4`, eventID, body, roomID, sender)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		_, err = s.db.Exec(ctx, `UPDATE mcp_messages_fts SET body = $2 WHERE event_id = $1`, eventID, foldText(body))
		return err
	})
}

// RenameSender sets the indexed sender name of every message a user sent in a room,
// so search by sender and search results follow display name changes.
func (s *Store) RenameSender(ctx context.Context, roomID, sender, name string) error {
	if roomID == "" || sender == "" || name == "" {
		return nil
	}
	return s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		res, err := s.db.Exec(ctx, `UPDATE mcp_messages SET sender_name = $3 WHERE room_id = $1 AND sender = $2 AND sender_name != $3`, roomID, sender, name)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		_, err = s.db.Exec(ctx, `UPDATE mcp_messages_fts SET sender_name = $3
			WHERE sender_name != $3 AND event_id IN (SELECT event_id FROM mcp_messages WHERE room_id = $1 AND sender = $2)`, roomID, sender, foldText(name))
		return err
	})
}

// SenderName is the indexed name of a sender in a room. Mixed is true when the
// sender's messages in that room carry more than one name, so Name alone does
// not describe all of them.
type SenderName struct {
	RoomID, Sender, Name string
	Mixed                bool
}

// SenderNames lists each sender per room once, with its indexed name.
func (s *Store) SenderNames(ctx context.Context) ([]SenderName, error) {
	rows, err := s.db.Query(ctx, `SELECT room_id, sender, MIN(sender_name), COUNT(DISTINCT sender_name) > 1
		FROM mcp_messages GROUP BY room_id, sender`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SenderName
	for rows.Next() {
		var n SenderName
		if err := rows.Scan(&n.RoomID, &n.Sender, &n.Name, &n.Mixed); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) Delete(ctx context.Context, roomID id.RoomID, eventID string) error {
	if s.exclusions.contains(roomID) || eventID == "" {
		return nil
	}
	return s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		res, err := s.db.Exec(ctx, `DELETE FROM mcp_messages WHERE event_id = $1 AND room_id = $2`, eventID, roomID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		_, err = s.db.Exec(ctx, `DELETE FROM mcp_messages_fts WHERE event_id = $1`, eventID)
		return err
	})
}

type SearchHit struct {
	EventID    string `json:"message_id"`
	RoomID     string `json:"room_id"`
	RoomName   string `json:"room_name,omitempty"`
	Sender     string `json:"sender"`
	SenderName string `json:"sender_name,omitempty"`
	FromMe     bool   `json:"from_me,omitempty"`
	Time       string `json:"time"`
	Kind       string `json:"kind"`
	Body       string `json:"body"`
}

// foldReplacer handles letters that Unicode does not decompose, so FTS5's remove_diacritics misses them.
var foldReplacer = strings.NewReplacer("ł", "l", "Ł", "L", "đ", "d", "Đ", "D", "ø", "o", "Ø", "O", "ß", "ss", "æ", "ae", "Æ", "AE", "œ", "oe", "Œ", "OE", "ı", "i")

// foldText is applied to both indexed text and queries.
func foldText(s string) string { return foldReplacer.Replace(s) }

// ftsQuery turns free text into a safe FTS5 query: every word must match (prefix match on the last one).
func ftsQuery(q string) string {
	words := strings.Fields(foldText(q))
	parts := make([]string, 0, len(words))
	for i, w := range words {
		w = strings.ReplaceAll(w, `"`, `""`)
		p := `"` + w + `"`
		if i == len(words)-1 {
			p += "*"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, " ")
}

type SearchQuery struct {
	Text          string
	RoomID        id.RoomID
	Sender        string // Matrix ID or part of the display name
	After, Before int64  // unix ms; 0 = unbounded
	Limit         int
}

func (s *Store) Search(ctx context.Context, sq SearchQuery) ([]SearchHit, error) {
	var q string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if strings.TrimSpace(sq.Text) != "" {
		q = `SELECT m.event_id, m.room_id, m.sender, m.sender_name, m.ts, m.kind, m.body
			FROM mcp_messages_fts f JOIN mcp_messages m ON m.event_id = f.event_id
			WHERE mcp_messages_fts MATCH ` + arg(ftsQuery(sq.Text))
	} else {
		q = `SELECT m.event_id, m.room_id, m.sender, m.sender_name, m.ts, m.kind, m.body FROM mcp_messages m WHERE 1 = 1`
	}
	if sq.RoomID != "" {
		q += ` AND m.room_id = ` + arg(sq.RoomID.String())
	}
	if len(s.exclusions) > 0 {
		params := make([]string, 0, len(s.exclusions))
		for roomID := range s.exclusions {
			params = append(params, arg(roomID.String()))
		}
		q += ` AND m.room_id NOT IN (` + strings.Join(params, ", ") + `)`
	}
	if sq.Sender != "" {
		p := arg(sq.Sender)
		q += ` AND (m.sender = ` + p + ` OR m.sender_name LIKE '%' || ` + p + ` || '%')`
	}
	if sq.After > 0 {
		q += ` AND m.ts >= ` + arg(sq.After)
	}
	if sq.Before > 0 {
		q += ` AND m.ts < ` + arg(sq.Before)
	}
	q += ` ORDER BY m.ts DESC LIMIT ` + arg(sq.Limit)
	rows, err := s.db.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []SearchHit
	for rows.Next() {
		var h SearchHit
		var ts int64
		if err := rows.Scan(&h.EventID, &h.RoomID, &h.Sender, &h.SenderName, &ts, &h.Kind, &h.Body); err != nil {
			return nil, err
		}
		h.Time = fmtTS(ts)
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

func (s *Store) IndexedCount(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRow(ctx, `SELECT COUNT(*) FROM mcp_messages`).Scan(&n)
	return n, err
}

type activity struct {
	TS                 int64
	Preview, Sender    string
	Unread, Highlights int
}

func (s *Store) LoadActivity(ctx context.Context) (map[id.RoomID]*activity, error) {
	rows, err := s.db.Query(ctx, `SELECT room_id, ts, preview, sender, unread, highlights FROM mcp_room_activity`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[id.RoomID]*activity{}
	for rows.Next() {
		var roomID string
		a := &activity{}
		if err := rows.Scan(&roomID, &a.TS, &a.Preview, &a.Sender, &a.Unread, &a.Highlights); err != nil {
			return nil, err
		}
		out[id.RoomID(roomID)] = a
	}
	return out, rows.Err()
}

func (s *Store) SaveActivity(ctx context.Context, roomID id.RoomID, a *activity) {
	if s.exclusions.contains(roomID) {
		return
	}
	_, _ = s.db.Exec(ctx, `INSERT INTO mcp_room_activity (room_id, ts, preview, sender, unread, highlights) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (room_id) DO UPDATE SET ts = excluded.ts, preview = excluded.preview, sender = excluded.sender, unread = excluded.unread, highlights = excluded.highlights`,
		roomID.String(), a.TS, a.Preview, a.Sender, a.Unread, a.Highlights)
}
