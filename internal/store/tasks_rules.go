package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const MinDefaultDelaySeconds = 24 * 3600

var ErrAlreadyResolved = errors.New("inbox item already resolved") // Inbox-safety policy: >= 24h (1 day) minimum default delay

type TaskNote struct {
	By      string `json:"by"`
	Text    string `json:"text"`
	Blocked bool   `json:"blocked,omitempty"`
	Ts      int64  `json:"ts"`
}

type Task struct {
	ID               string     `json:"id"`
	ParentID         string     `json:"parent_id,omitempty"`
	OwnerAgentID     string     `json:"owner_agent_id"`
	RequesterAgentID string     `json:"requester_agent_id,omitempty"`
	Space            string     `json:"space"`
	Status           string     `json:"status"`
	Title            string     `json:"title"`
	Notes            []TaskNote `json:"notes"`
	Blocked          bool       `json:"blocked"`
	CreatedAt        int64      `json:"created_at"`
	UpdatedAt        int64      `json:"updated_at"`
}

type Rule struct {
	ID         string `json:"id"`
	Title      string `json:"title,omitempty"`
	Topic      string `json:"topic,omitempty"`
	Space      string `json:"space,omitempty"`
	Text       string `json:"text"`
	Status     string `json:"status"`
	ProposedBy string `json:"proposed_by,omitempty"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at,omitempty"`
	RemovedAt  int64  `json:"removed_at,omitempty"`
}

type RuleHistoryEntry struct {
	ID        int64  `json:"id"`
	RuleID    string `json:"rule_id"`
	Action    string `json:"action"` // edited, status, removed, restored
	OldTitle  string `json:"old_title,omitempty"`
	OldText   string `json:"old_text"`
	OldSpace  string `json:"old_space,omitempty"`
	OldTopic  string `json:"old_topic,omitempty"`
	OldStatus string `json:"old_status"`
	ChangedBy string `json:"changed_by"`
	ChangedAt int64  `json:"changed_at"`
}

type InboxItem struct {
	ID           string   `json:"id"`
	Kind         string   `json:"kind"` // permission, question, spawn, proposal, task, fyi
	AgentID      string   `json:"agent_id,omitempty"`
	Space        string   `json:"space"`
	RefID        string   `json:"ref_id,omitempty"`
	Title        string   `json:"title"`
	Body         string   `json:"body,omitempty"`
	PayloadJSON  string   `json:"payload_json,omitempty"`
	Options      []string `json:"options,omitempty"`
	DefaultValue string   `json:"default_value,omitempty"`
	DefaultAt    int64    `json:"default_at,omitempty"`
	Status       string   `json:"status"` // open, resolved, dismissed
	Resolution   string   `json:"resolution,omitempty"`
	CreatedAt    int64    `json:"created_at"`
	ResolvedAt   int64    `json:"resolved_at,omitempty"`
}

func (s *Store) CreateTask(ctx context.Context, t Task) (Task, error) {
	if strings.TrimSpace(t.Space) == "" {
		t.Space = "default"
	}
	if t.Status == "" {
		t.Status = "open"
	}
	now := time.Now().Unix()
	if t.CreatedAt == 0 {
		t.CreatedAt = now
	}
	t.UpdatedAt = now
	if t.Notes == nil {
		t.Notes = []TaskNote{}
	}
	notesRaw, _ := json.Marshal(t.Notes)
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if t.ID == "" {
			id, err := NextIDTx(tx, "task", "t")
			if err != nil {
				return err
			}
			t.ID = id
		} else if err := BumpCounterForIDTx(tx, "task", "t", t.ID); err != nil {
			return err
		}
		_, err := tx.Exec(`
			INSERT INTO tasks(id, parent_id, owner_agent_id, requester_agent_id, space, status, title, notes_json, blocked, created_at, updated_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			t.ID, t.ParentID, t.OwnerAgentID, t.RequesterAgentID, strings.ToLower(t.Space), t.Status, t.Title,
			string(notesRaw), boolInt(t.Blocked), t.CreatedAt, t.UpdatedAt)
		return err
	})
	return t, err
}

func (s *Store) GetTask(id string) (Task, error) {
	var t Task
	var notesRaw string
	var blocked int
	err := s.db.QueryRow(`
		SELECT id, parent_id, owner_agent_id, requester_agent_id, space, status, title, notes_json, blocked, created_at, updated_at
		FROM tasks WHERE id = ?`, id).Scan(
		&t.ID, &t.ParentID, &t.OwnerAgentID, &t.RequesterAgentID, &t.Space, &t.Status, &t.Title,
		&notesRaw, &blocked, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, ErrNotFound
	}
	if err != nil {
		return Task{}, err
	}
	t.Blocked = blocked != 0
	_ = json.Unmarshal([]byte(notesRaw), &t.Notes)
	if t.Notes == nil {
		t.Notes = []TaskNote{}
	}
	return t, nil
}

func (s *Store) ListTasks(space string) ([]Task, error) {
	q := `SELECT id, parent_id, owner_agent_id, requester_agent_id, space, status, title, notes_json, blocked, created_at, updated_at FROM tasks`
	var args []any
	if space != "" {
		q += ` WHERE space = ?`
		args = append(args, strings.ToLower(space))
	}
	q += ` ORDER BY created_at DESC`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		var t Task
		var notesRaw string
		var blocked int
		if err := rows.Scan(&t.ID, &t.ParentID, &t.OwnerAgentID, &t.RequesterAgentID, &t.Space, &t.Status,
			&t.Title, &notesRaw, &blocked, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		t.Blocked = blocked != 0
		_ = json.Unmarshal([]byte(notesRaw), &t.Notes)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) UpdateTaskStatus(ctx context.Context, id, status string, note *TaskNote) (Task, error) {
	var updated Task
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var t Task
		var notesRaw string
		var blocked int
		err := tx.QueryRow(`
			SELECT id, parent_id, owner_agent_id, requester_agent_id, space, status, title, notes_json, blocked, created_at, updated_at
			FROM tasks WHERE id = ?`, id).Scan(
			&t.ID, &t.ParentID, &t.OwnerAgentID, &t.RequesterAgentID, &t.Space, &t.Status, &t.Title,
			&notesRaw, &blocked, &t.CreatedAt, &t.UpdatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		t.Blocked = blocked != 0
		_ = json.Unmarshal([]byte(notesRaw), &t.Notes)
		if status != "" {
			t.Status = status
		}
		if note != nil && strings.TrimSpace(note.Text) != "" {
			if note.Ts == 0 {
				note.Ts = time.Now().Unix()
			}
			t.Notes = append(t.Notes, *note)
			if note.Blocked {
				t.Blocked = true
			}
		}
		t.UpdatedAt = time.Now().Unix()
		raw, _ := json.Marshal(t.Notes)
		_, err = tx.Exec(`UPDATE tasks SET status=?, notes_json=?, blocked=?, updated_at=? WHERE id=?`,
			t.Status, string(raw), boolInt(t.Blocked), t.UpdatedAt, t.ID)
		updated = t
		return err
	})
	return updated, err
}

// SetTaskNotes replaces notes_json (and blocked flag) on an existing task without
// altering its status, title, owner, created_at, or updated_at.
func (s *Store) SetTaskNotes(ctx context.Context, id string, notes []TaskNote, blocked bool) error {
	if notes == nil {
		notes = []TaskNote{}
	}
	raw, err := json.Marshal(notes)
	if err != nil {
		return err
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE tasks SET notes_json=?, blocked=? WHERE id=?`,
			string(raw), boolInt(blocked), id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// UpdateTaskNotesTx reads a task and writes back merged notes_json (and blocked flag)
// in a single write transaction without altering updated_at, status, title, owner, or
// created_at. If fn returns changed=false, no UPDATE is executed.
func (s *Store) UpdateTaskNotesTx(ctx context.Context, id string, fn func(t Task) (notes []TaskNote, blocked bool, changed bool)) (Task, bool, error) {
	var out Task
	var didChange bool
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var t Task
		var notesRaw string
		var blocked int
		err := tx.QueryRow(`
			SELECT id, parent_id, owner_agent_id, requester_agent_id, space, status, title, notes_json, blocked, created_at, updated_at
			FROM tasks WHERE id = ?`, id).Scan(
			&t.ID, &t.ParentID, &t.OwnerAgentID, &t.RequesterAgentID, &t.Space, &t.Status, &t.Title,
			&notesRaw, &blocked, &t.CreatedAt, &t.UpdatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		t.Blocked = blocked != 0
		_ = json.Unmarshal([]byte(notesRaw), &t.Notes)
		if t.Notes == nil {
			t.Notes = []TaskNote{}
		}
		newNotes, newBlocked, changed := fn(t)
		out = t
		if !changed {
			return nil
		}
		if newNotes == nil {
			newNotes = []TaskNote{}
		}
		raw, err := json.Marshal(newNotes)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE tasks SET notes_json=?, blocked=? WHERE id=?`,
			string(raw), boolInt(newBlocked), t.ID); err != nil {
			return err
		}
		t.Notes = newNotes
		t.Blocked = newBlocked
		out = t
		didChange = true
		return nil
	})
	return out, didChange, err
}

func (s *Store) CreateRule(ctx context.Context, r Rule) (Rule, error) {
	if r.Status == "" {
		r.Status = "pending"
	}
	if r.CreatedAt == 0 {
		r.CreatedAt = time.Now().Unix()
	}
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if r.ID == "" {
			id, err := NextIDTx(tx, "rule", "r")
			if err != nil {
				return err
			}
			r.ID = id
		} else if err := BumpCounterForIDTx(tx, "rule", "r", r.ID); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO rules(id, title, topic, space, text, status, proposed_by, created_at, updated_at, removed_at) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, strings.TrimSpace(r.Title), strings.TrimSpace(r.Topic), strings.ToLower(strings.TrimSpace(r.Space)),
			r.Text, r.Status, r.ProposedBy, r.CreatedAt, r.UpdatedAt, r.RemovedAt)
		return err
	})
	return r, err
}

func (s *Store) GetRule(id string) (Rule, error) {
	var r Rule
	err := s.db.QueryRow(`SELECT id, title, topic, space, text, status, proposed_by, created_at, updated_at, removed_at FROM rules WHERE id = ?`, id).
		Scan(&r.ID, &r.Title, &r.Topic, &r.Space, &r.Text, &r.Status, &r.ProposedBy, &r.CreatedAt, &r.UpdatedAt, &r.RemovedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Rule{}, ErrNotFound
	}
	return r, err
}

func (s *Store) ListRules(space string, onlyActive bool) ([]Rule, error) {
	return s.ListRulesWithOptions(space, onlyActive, false)
}

func (s *Store) ListRulesWithOptions(space string, onlyActive, includeRemoved bool) ([]Rule, error) {
	q := `SELECT id, title, topic, space, text, status, proposed_by, created_at, updated_at, removed_at FROM rules WHERE 1=1`
	var args []any
	if !includeRemoved {
		q += ` AND removed_at = 0`
	}
	if space != "" {
		q += ` AND (space = '' OR space = '*' OR space = ?)`
		args = append(args, strings.ToLower(space))
	}
	if onlyActive {
		q += ` AND status = 'active'`
	}
	q += ` ORDER BY created_at ASC`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Rule
	for rows.Next() {
		var r Rule
		if err := rows.Scan(&r.ID, &r.Title, &r.Topic, &r.Space, &r.Text, &r.Status, &r.ProposedBy, &r.CreatedAt, &r.UpdatedAt, &r.RemovedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ErrRuleRemoved is returned when attempting to edit a soft-removed rule before restoring it.
var ErrRuleRemoved = errors.New("rule is removed")

func (s *Store) UpdateRule(ctx context.Context, id string, fn func(*Rule), changedBy string) (Rule, error) {
	if changedBy == "" {
		changedBy = "owner"
	}
	var updated Rule
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var cur Rule
		err := tx.QueryRow(`SELECT id, title, topic, space, text, status, proposed_by, created_at, updated_at, removed_at FROM rules WHERE id = ?`, id).
			Scan(&cur.ID, &cur.Title, &cur.Topic, &cur.Space, &cur.Text, &cur.Status, &cur.ProposedBy, &cur.CreatedAt, &cur.UpdatedAt, &cur.RemovedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if cur.RemovedAt > 0 {
			return ErrRuleRemoved
		}
		next := cur
		fn(&next)
		next.ID = cur.ID // Rule IDs are immutable.
		next.Title = strings.TrimSpace(next.Title)
		next.Topic = strings.TrimSpace(next.Topic)
		next.Space = strings.ToLower(strings.TrimSpace(next.Space))
		if next.Title == cur.Title && next.Topic == cur.Topic && next.Space == cur.Space && next.Text == cur.Text && next.Status == cur.Status {
			updated = cur
			return nil
		}
		now := time.Now().Unix()
		next.UpdatedAt = now

		action := "edited"
		if next.Text == cur.Text && next.Title == cur.Title && next.Space == cur.Space && next.Topic == cur.Topic && next.Status != cur.Status {
			action = "status"
		}
		if _, err := tx.Exec(`INSERT INTO rule_history(rule_id, action, old_title, old_text, old_space, old_topic, old_status, changed_by, changed_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			cur.ID, action, cur.Title, cur.Text, cur.Space, cur.Topic, cur.Status, changedBy, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE rules SET title=?, topic=?, space=?, text=?, status=?, updated_at=? WHERE id=?`,
			next.Title, next.Topic, next.Space, next.Text, next.Status, next.UpdatedAt, cur.ID); err != nil {
			return err
		}
		updated = next
		return nil
	})
	return updated, err
}

func (s *Store) RemoveRule(ctx context.Context, id, changedBy string) (Rule, error) {
	if changedBy == "" {
		changedBy = "owner"
	}
	var removed Rule
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var cur Rule
		err := tx.QueryRow(`SELECT id, title, topic, space, text, status, proposed_by, created_at, updated_at, removed_at FROM rules WHERE id = ?`, id).
			Scan(&cur.ID, &cur.Title, &cur.Topic, &cur.Space, &cur.Text, &cur.Status, &cur.ProposedBy, &cur.CreatedAt, &cur.UpdatedAt, &cur.RemovedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		now := time.Now().Unix()
		if _, err := tx.Exec(`INSERT INTO rule_history(rule_id, action, old_title, old_text, old_space, old_topic, old_status, changed_by, changed_at)
			VALUES(?, 'removed', ?, ?, ?, ?, ?, ?, ?)`,
			cur.ID, cur.Title, cur.Text, cur.Space, cur.Topic, cur.Status, changedBy, now); err != nil {
			return err
		}
		cur.Status = "off"
		cur.UpdatedAt = now
		cur.RemovedAt = now
		if _, err := tx.Exec(`UPDATE rules SET status='off', updated_at=?, removed_at=? WHERE id=?`, now, now, cur.ID); err != nil {
			return err
		}
		removed = cur
		return nil
	})
	return removed, err
}

func (s *Store) RestoreRule(ctx context.Context, id, changedBy string) (Rule, error) {
	if changedBy == "" {
		changedBy = "owner"
	}
	var restored Rule
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var cur Rule
		err := tx.QueryRow(`SELECT id, title, topic, space, text, status, proposed_by, created_at, updated_at, removed_at FROM rules WHERE id = ?`, id).
			Scan(&cur.ID, &cur.Title, &cur.Topic, &cur.Space, &cur.Text, &cur.Status, &cur.ProposedBy, &cur.CreatedAt, &cur.UpdatedAt, &cur.RemovedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if cur.RemovedAt == 0 {
			restored = cur
			return nil
		}
		prevStatus := "active"
		var histStatus string
		if err := tx.QueryRow(`SELECT old_status FROM rule_history WHERE rule_id = ? AND action = 'removed' ORDER BY id DESC LIMIT 1`, id).Scan(&histStatus); err == nil && histStatus != "" {
			prevStatus = histStatus
		}
		now := time.Now().Unix()
		if _, err := tx.Exec(`INSERT INTO rule_history(rule_id, action, old_title, old_text, old_space, old_topic, old_status, changed_by, changed_at)
			VALUES(?, 'restored', ?, ?, ?, ?, ?, ?, ?)`,
			cur.ID, cur.Title, cur.Text, cur.Space, cur.Topic, cur.Status, changedBy, now); err != nil {
			return err
		}
		cur.Status = prevStatus
		cur.UpdatedAt = now
		cur.RemovedAt = 0
		if _, err := tx.Exec(`UPDATE rules SET status=?, updated_at=?, removed_at=0 WHERE id=?`, prevStatus, now, cur.ID); err != nil {
			return err
		}
		restored = cur
		return nil
	})
	return restored, err
}

func (s *Store) ListRuleHistory(ruleID string) ([]RuleHistoryEntry, error) {
	rows, err := s.db.Query(`SELECT id, rule_id, action, old_title, old_text, old_space, old_topic, old_status, changed_by, changed_at
		FROM rule_history WHERE rule_id = ? ORDER BY id DESC LIMIT 50`, ruleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RuleHistoryEntry
	for rows.Next() {
		var e RuleHistoryEntry
		if err := rows.Scan(&e.ID, &e.RuleID, &e.Action, &e.OldTitle, &e.OldText, &e.OldSpace, &e.OldTopic, &e.OldStatus, &e.ChangedBy, &e.ChangedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// CreateInboxItem enforces the Inbox-safety policy: any fallback default must wait >= 24h.
func (s *Store) CreateInboxItem(ctx context.Context, item InboxItem) (InboxItem, error) {
	now := time.Now().Unix()
	if item.CreatedAt == 0 {
		item.CreatedAt = now
	}
	if item.Status == "" {
		item.Status = "open"
	}
	if item.Space == "" {
		item.Space = "default"
	}
	if item.PayloadJSON == "" {
		item.PayloadJSON = "{}"
	}
	if item.DefaultValue != "" {
		if item.DefaultAt == 0 {
			item.DefaultAt = item.CreatedAt + MinDefaultDelaySeconds
		} else if item.DefaultAt-item.CreatedAt < MinDefaultDelaySeconds {
			return InboxItem{}, fmt.Errorf("inbox-safety policy: default delay must be at least 24h")
		}
	}
	optsRaw, _ := json.Marshal(item.Options)
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if item.ID == "" {
			prefix := "i"
			if item.Kind == "proposal" || item.Kind == "permission" {
				prefix = "p"
			}
			id, err := NextIDTx(tx, "inbox_"+prefix, prefix)
			if err != nil {
				return err
			}
			item.ID = id
		}
		_, err := tx.Exec(`
			INSERT INTO inbox_items(id, kind, agent_id, space, ref_id, title, body, payload_json, options_json,
				default_value, default_at, status, resolution, created_at, resolved_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			item.ID, item.Kind, item.AgentID, strings.ToLower(item.Space), item.RefID, item.Title, item.Body,
			item.PayloadJSON, string(optsRaw), item.DefaultValue, item.DefaultAt, item.Status, item.Resolution,
			item.CreatedAt, item.ResolvedAt)
		return err
	})
	if err == nil {
		s.notifyInbox(item)
	}
	return item, err
}

func (s *Store) GetInboxItem(id string) (InboxItem, error) {
	var it InboxItem
	var optsRaw string
	err := s.db.QueryRow(`SELECT id, kind, agent_id, space, ref_id, title, body, payload_json, options_json,
		default_value, default_at, status, resolution, created_at, resolved_at FROM inbox_items WHERE id = ?`, id).Scan(
		&it.ID, &it.Kind, &it.AgentID, &it.Space, &it.RefID, &it.Title, &it.Body,
		&it.PayloadJSON, &optsRaw, &it.DefaultValue, &it.DefaultAt, &it.Status, &it.Resolution,
		&it.CreatedAt, &it.ResolvedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return InboxItem{}, ErrNotFound
	}
	if err != nil {
		return InboxItem{}, err
	}
	_ = json.Unmarshal([]byte(optsRaw), &it.Options)
	return it, nil
}

func (s *Store) UpdateInboxItemPayload(ctx context.Context, id, payloadJSON string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE inbox_items SET payload_json = ? WHERE id = ?`, payloadJSON, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// AdoptInboxItem updates only agent_id and payload_json on an open Inbox item,
// preserving its id, kind, options, defaults, timers, and body untouched.
func (s *Store) AdoptInboxItem(ctx context.Context, id, agentID, payloadJSON string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE inbox_items SET agent_id = ?, payload_json = ? WHERE id = ? AND status = 'open'`, agentID, payloadJSON, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *Store) ListInbox(status string) ([]InboxItem, error) {
	q := `SELECT id, kind, agent_id, space, ref_id, title, body, payload_json, options_json,
		default_value, default_at, status, resolution, created_at, resolved_at FROM inbox_items`
	var args []any
	if status != "" {
		q += ` WHERE status = ?`
		args = append(args, status)
	}
	q += ` ORDER BY created_at ASC`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxItem
	for rows.Next() {
		var it InboxItem
		var optsRaw string
		if err := rows.Scan(&it.ID, &it.Kind, &it.AgentID, &it.Space, &it.RefID, &it.Title, &it.Body,
			&it.PayloadJSON, &optsRaw, &it.DefaultValue, &it.DefaultAt, &it.Status, &it.Resolution,
			&it.CreatedAt, &it.ResolvedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(optsRaw), &it.Options)
		out = append(out, it)
	}
	return out, rows.Err()
}

// ResolveInboxItemTx resolves an open inbox item inside an existing write transaction.
func ResolveInboxItemTx(tx *sql.Tx, id, resolution string) (InboxItem, error) {
	var out InboxItem
	now := time.Now().Unix()
	res, err := tx.Exec(`UPDATE inbox_items SET status='resolved', resolution=?, resolved_at=? WHERE id=? AND status='open'`, resolution, now, id)
	if err != nil {
		return out, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var curStatus string
		if qErr := tx.QueryRow(`SELECT status FROM inbox_items WHERE id=?`, id).Scan(&curStatus); qErr == nil {
			return out, ErrAlreadyResolved
		}
		return out, ErrNotFound
	}
	var optsRaw string
	err = tx.QueryRow(`SELECT id, kind, agent_id, space, ref_id, title, body, payload_json, options_json,
		default_value, default_at, status, resolution, created_at, resolved_at FROM inbox_items WHERE id=?`, id).Scan(
		&out.ID, &out.Kind, &out.AgentID, &out.Space, &out.RefID, &out.Title, &out.Body,
		&out.PayloadJSON, &optsRaw, &out.DefaultValue, &out.DefaultAt, &out.Status, &out.Resolution,
		&out.CreatedAt, &out.ResolvedAt)
	_ = json.Unmarshal([]byte(optsRaw), &out.Options)
	return out, err
}

// NotifyInbox broadcasts an inbox update to subscribers (used after custom WriteTx commits).
func (s *Store) NotifyInbox(item InboxItem) {
	s.notifyInbox(item)
}

func (s *Store) ResolveInboxItem(ctx context.Context, id, resolution string) (InboxItem, error) {
	var out InboxItem
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		out, txErr = ResolveInboxItemTx(tx, id, resolution)
		return txErr
	})
	if err == nil {
		s.notifyInbox(out)
	}
	return out, err
}

// DismissInboxItem silently marks an open inbox item dismissed (without posting any FYI)
// and notifies inbox subscribers (closing any Web Push notification for the item).
func (s *Store) DismissInboxItem(ctx context.Context, id, resolution string) (InboxItem, error) {
	var out InboxItem
	now := time.Now().Unix()
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE inbox_items SET status='dismissed', resolution=?, resolved_at=? WHERE id=? AND status='open'`, resolution, now, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var cur string
			if qErr := tx.QueryRow(`SELECT status FROM inbox_items WHERE id=?`, id).Scan(&cur); qErr != nil {
				return ErrNotFound
			}
			return ErrAlreadyResolved
		}
		var optsRaw string
		if err := tx.QueryRow(`SELECT id, kind, agent_id, space, ref_id, title, body, payload_json, options_json,
			default_value, default_at, status, resolution, created_at, resolved_at FROM inbox_items WHERE id=?`, id).Scan(
			&out.ID, &out.Kind, &out.AgentID, &out.Space, &out.RefID, &out.Title, &out.Body,
			&out.PayloadJSON, &optsRaw, &out.DefaultValue, &out.DefaultAt, &out.Status, &out.Resolution,
			&out.CreatedAt, &out.ResolvedAt); err != nil {
			return err
		}
		_ = json.Unmarshal([]byte(optsRaw), &out.Options)
		return nil
	})
	if err == nil {
		s.notifyInbox(out)
	}
	return out, err
}
