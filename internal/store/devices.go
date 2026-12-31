package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Device represents a paired remote client (e.g. phone-companion server or PWA).
type Device struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	PublicKey          string   `json:"public_key,omitempty"`
	TokenHash          string   `json:"-"`
	Capabilities       []string `json:"capabilities"`
	PushSubJSON        string   `json:"-"`
	HasPushSub         bool     `json:"has_push_sub"`
	PushExpiredAt      int64    `json:"push_expired_at,omitempty"`
	DriveUnlockedUntil int64    `json:"drive_unlocked_until,omitempty"`
	CreatedAt          int64    `json:"created_at"`
	LastSeenAt         int64    `json:"last_seen_at,omitempty"`
	RevokedAt          int64    `json:"revoked_at,omitempty"`
}

func (d Device) HasCapability(cap string) bool {
	for _, c := range d.Capabilities {
		if c == cap || c == "full_owner" {
			return true
		}
	}
	return false
}

func (s *Store) CreateDevice(ctx context.Context, d Device) (Device, error) {
	if strings.TrimSpace(d.Name) == "" {
		d.Name = "client"
	}
	if d.Capabilities == nil {
		d.Capabilities = []string{}
	}
	if d.CreatedAt == 0 {
		d.CreatedAt = time.Now().Unix()
	}
	capsRaw, _ := json.Marshal(d.Capabilities)
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if d.ID == "" {
			id, err := NextIDTx(tx, "device", "d")
			if err != nil {
				return err
			}
			d.ID = id
		}
		_, err := tx.Exec(`
			INSERT INTO devices(id, name, public_key, token_hash, capabilities_json, push_sub_json, drive_unlocked_until, created_at, last_seen_at, revoked_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			d.ID, d.Name, d.PublicKey, d.TokenHash, string(capsRaw), d.PushSubJSON, d.DriveUnlockedUntil, d.CreatedAt, d.LastSeenAt, d.RevokedAt)
		return err
	})
	d.HasPushSub = strings.TrimSpace(d.PushSubJSON) != ""
	return d, err
}

func scanDevice(r rowScanner) (Device, error) {
	var d Device
	var capsRaw string
	err := r.Scan(&d.ID, &d.Name, &d.PublicKey, &d.TokenHash, &capsRaw, &d.PushSubJSON, &d.PushExpiredAt, &d.DriveUnlockedUntil, &d.CreatedAt, &d.LastSeenAt, &d.RevokedAt)
	if err != nil {
		return Device{}, err
	}
	_ = json.Unmarshal([]byte(capsRaw), &d.Capabilities)
	if d.Capabilities == nil {
		d.Capabilities = []string{}
	}
	d.HasPushSub = strings.TrimSpace(d.PushSubJSON) != ""
	return d, nil
}

const deviceSelectCols = `id, name, public_key, token_hash, capabilities_json, push_sub_json, push_expired_at, drive_unlocked_until, created_at, last_seen_at, revoked_at`

func (s *Store) GetDevice(id string) (Device, error) {
	d, err := scanDevice(s.db.QueryRow(`SELECT `+deviceSelectCols+` FROM devices WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, ErrNotFound
	}
	return d, err
}

func (s *Store) GetDeviceByTokenHash(tokenHash string) (Device, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return Device{}, ErrNotFound
	}
	d, err := scanDevice(s.db.QueryRow(`SELECT `+deviceSelectCols+` FROM devices WHERE token_hash = ? AND revoked_at = 0`, tokenHash))
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, ErrNotFound
	}
	return d, err
}

func (s *Store) ListDevices() ([]Device, error) {
	rows, err := s.db.Query(`SELECT ` + deviceSelectCols + ` FROM devices ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) UpdateDeviceToken(ctx context.Context, id, newHash string) error {
	now := time.Now().Unix()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE devices SET token_hash = ?, last_seen_at = ? WHERE id = ? AND revoked_at = 0`, newHash, now, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *Store) UpdateDeviceCapabilities(ctx context.Context, id string, caps []string) (Device, error) {
	if caps == nil {
		caps = []string{}
	}
	raw, _ := json.Marshal(caps)
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE devices SET capabilities_json = ? WHERE id = ? AND revoked_at = 0`, string(raw), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return Device{}, err
	}
	return s.GetDevice(id)
}

func (s *Store) UpdateDeviceDriveUnlock(ctx context.Context, id string, untilUnix int64) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE devices SET drive_unlocked_until = ?, last_seen_at = ? WHERE id = ? AND revoked_at = 0`, untilUnix, time.Now().Unix(), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *Store) UpdateDevicePushSub(ctx context.Context, id, pushSubJSON string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		var (
			res sql.Result
			err error
		)
		if strings.TrimSpace(pushSubJSON) != "" {
			res, err = tx.Exec(`UPDATE devices SET push_sub_json = ?, push_expired_at = 0, last_seen_at = ? WHERE id = ? AND revoked_at = 0`, pushSubJSON, time.Now().Unix(), id)
		} else {
			res, err = tx.Exec(`UPDATE devices SET push_sub_json = ?, last_seen_at = ? WHERE id = ? AND revoked_at = 0`, pushSubJSON, time.Now().Unix(), id)
		}
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *Store) MarkDevicePushExpired(ctx context.Context, id, expiredEndpoint string) (bool, error) {
	now := time.Now().Unix()
	pruned := false
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var curSub string
		err := tx.QueryRow(`SELECT push_sub_json FROM devices WHERE id = ? AND revoked_at = 0`, id).Scan(&curSub)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if strings.TrimSpace(curSub) == "" {
			return nil
		}
		if strings.TrimSpace(expiredEndpoint) != "" {
			var parsed struct {
				Endpoint string `json:"endpoint"`
			}
			if json.Unmarshal([]byte(curSub), &parsed) == nil && strings.TrimSpace(parsed.Endpoint) != "" && parsed.Endpoint != expiredEndpoint {
				// Device already registered a newer subscription; ignore late 410 for old endpoint.
				return nil
			}
		}
		res, err := tx.Exec(`UPDATE devices SET push_sub_json = '', push_expired_at = ? WHERE id = ? AND revoked_at = 0`, now, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			pruned = true
		}
		return nil
	})
	return pruned, err
}

func (s *Store) UpdateDevicePublicKey(ctx context.Context, id, publicKey string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE devices SET public_key = ?, last_seen_at = ? WHERE id = ? AND revoked_at = 0`, publicKey, time.Now().Unix(), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *Store) RevokeDevice(ctx context.Context, id string) error {
	now := time.Now().Unix()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE devices SET revoked_at = ?, token_hash = '' WHERE id = ?`, now, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// MessageView is a lightweight read model for /v1/client/messages and transcripts.
type MessageView struct {
	ID           string   `json:"id"`
	Ts           int64    `json:"ts"`
	FromAgentID  string   `json:"from_agent_id,omitempty"`
	FromName     string   `json:"from_name"`
	ToKind       string   `json:"to_kind"`
	ToRef        string   `json:"to_ref"`
	Kind         string   `json:"kind"`
	Text         string   `json:"text"`
	ExpectsReply bool     `json:"expects_reply,omitempty"`
	ReplyTo      string   `json:"reply_to,omitempty"`
	TaskID       string   `json:"task_id,omitempty"`
	Options      []string `json:"options,omitempty"`
	Files        []string `json:"files,omitempty"`
}

func (s *Store) ListRecentMessages(agentID string, limit int) ([]MessageView, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(agentID) != "" {
		rows, err = s.db.Query(`
			SELECT id, ts, from_agent_id, from_name, to_kind, to_ref, kind, text, expects_reply, reply_to, task_id, options_json, files_json
			FROM messages
			WHERE from_agent_id = ? OR (to_kind = 'agent' AND to_ref = ?)
			ORDER BY ts DESC, rowid DESC LIMIT ?`, agentID, agentID, limit)
	} else {
		rows, err = s.db.Query(`
			SELECT id, ts, from_agent_id, from_name, to_kind, to_ref, kind, text, expects_reply, reply_to, task_id, options_json, files_json
			FROM messages
			ORDER BY ts DESC, rowid DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MessageView
	for rows.Next() {
		var m MessageView
		var exp int
		var optsRaw, filesRaw string
		if err := rows.Scan(&m.ID, &m.Ts, &m.FromAgentID, &m.FromName, &m.ToKind, &m.ToRef, &m.Kind, &m.Text, &exp, &m.ReplyTo, &m.TaskID, &optsRaw, &filesRaw); err != nil {
			return nil, err
		}
		m.ExpectsReply = exp != 0
		_ = json.Unmarshal([]byte(optsRaw), &m.Options)
		_ = json.Unmarshal([]byte(filesRaw), &m.Files)
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListAgentMessages returns messages sent by or delivered to agentID ordered oldest-first.
func (s *Store) ListAgentMessages(agentID string, limit int) ([]MessageView, error) {
	if strings.TrimSpace(agentID) == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 5000 {
		limit = 2000
	}
	rows, err := s.db.Query(`
		SELECT id, ts, from_agent_id, from_name, to_kind, to_ref, kind, text, expects_reply, reply_to, task_id, options_json, files_json
		FROM (
			SELECT id, ts, from_agent_id, from_name, to_kind, to_ref, kind, text, expects_reply, reply_to, task_id, options_json, files_json, rowid AS _rid
			FROM messages
			WHERE from_agent_id = ?
			   OR (to_kind = 'agent' AND to_ref = ?)
			   OR id IN (SELECT msg_id FROM deliveries WHERE target_agent_id = ?)
			ORDER BY ts DESC, rowid DESC LIMIT ?
		) ORDER BY ts ASC, _rid ASC`, agentID, agentID, agentID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MessageView
	for rows.Next() {
		var m MessageView
		var exp int
		var optsRaw, filesRaw string
		if err := rows.Scan(&m.ID, &m.Ts, &m.FromAgentID, &m.FromName, &m.ToKind, &m.ToRef, &m.Kind, &m.Text, &exp, &m.ReplyTo, &m.TaskID, &optsRaw, &filesRaw); err != nil {
			return nil, err
		}
		m.ExpectsReply = exp != 0
		_ = json.Unmarshal([]byte(optsRaw), &m.Options)
		_ = json.Unmarshal([]byte(filesRaw), &m.Files)
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListMessagesByReplyTo returns messages linked to a given reply_to ID (e.g. an Inbox item Q&A thread),
// ordered oldest-first so the UI renders the conversation chronologically.
func (s *Store) ListMessagesByReplyTo(replyTo string, limit int) ([]MessageView, error) {
	if strings.TrimSpace(replyTo) == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.db.Query(`
		SELECT id, ts, from_agent_id, from_name, to_kind, to_ref, kind, text, expects_reply, reply_to, task_id, options_json, files_json
		FROM messages
		WHERE reply_to = ?
		ORDER BY ts ASC, rowid ASC LIMIT ?`, strings.TrimSpace(replyTo), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MessageView
	for rows.Next() {
		var m MessageView
		var exp int
		var optsRaw, filesRaw string
		if err := rows.Scan(&m.ID, &m.Ts, &m.FromAgentID, &m.FromName, &m.ToKind, &m.ToRef, &m.Kind, &m.Text, &exp, &m.ReplyTo, &m.TaskID, &optsRaw, &filesRaw); err != nil {
			return nil, err
		}
		m.ExpectsReply = exp != 0
		_ = json.Unmarshal([]byte(optsRaw), &m.Options)
		_ = json.Unmarshal([]byte(filesRaw), &m.Files)
		out = append(out, m)
	}
	return out, rows.Err()
}

// OpenThread is a compact summary of an unanswered expects_reply message.
type OpenThread struct {
	ID       string `json:"id"`
	FromName string `json:"from_name"`
	ToRef    string `json:"to_ref"`
	Text     string `json:"text"`
}

// ListOpenThreads returns unanswered expects_reply threads owed by and awaited by agentID.
func (s *Store) ListOpenThreads(agentID string) (owed []OpenThread, waiting []OpenThread, err error) {
	if strings.TrimSpace(agentID) == "" {
		return nil, nil, nil
	}
	rows, err := s.db.Query(`
		SELECT id, from_agent_id, from_name, to_kind, to_ref, text
		FROM messages
		WHERE expects_reply = 1 AND handled = 0
		  AND (from_agent_id = ? OR (to_kind = 'agent' AND to_ref = ?))
		ORDER BY ts DESC LIMIT 20`, agentID, agentID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, fromID, fromName, toKind, toRef, text string
		if err := rows.Scan(&id, &fromID, &fromName, &toKind, &toRef, &text); err != nil {
			return nil, nil, err
		}
		if len(text) > 100 {
			text = text[:99] + "…"
		}
		th := OpenThread{ID: id, FromName: fromName, ToRef: toRef, Text: text}
		if toKind == "agent" && toRef == agentID {
			owed = append(owed, th)
		} else if fromID == agentID {
			waiting = append(waiting, th)
		}
	}
	return owed, waiting, rows.Err()
}
