package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Schedule is a first-class recurring (cron) or one-off (at) prompt delivery with optional gate_cmd.
type Schedule struct {
	ID             string `json:"id"`
	Name           string `json:"name,omitempty"`
	Space          string `json:"space"`
	TargetAgentID  string `json:"target_agent_id,omitempty"`
	TargetName     string `json:"target_name,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	Kind           string `json:"kind"` // cron | at
	CronExpr       string `json:"cron_expr,omitempty"`
	AtUnix         int64  `json:"at_unix,omitempty"`
	Prompt         string `json:"prompt,omitempty"`
	PromptFile     string `json:"prompt_file,omitempty"`
	GateCmd        string `json:"gate_cmd,omitempty"`
	StartIfOffline bool   `json:"start_if_offline"`
	Enabled        bool   `json:"enabled"`
	ApprovalStatus string `json:"approval_status"` // approved | pending_approval
	CreatedBy      string `json:"created_by,omitempty"`
	LastRunAt      int64  `json:"last_run_at,omitempty"`
	LastStatus     string `json:"last_status,omitempty"`
	LastNote       string `json:"last_note,omitempty"`
	CreatedAt      int64  `json:"created_at"`
	EnabledAt      int64  `json:"enabled_at,omitempty"`
	MaxLateMinutes int    `json:"max_late_minutes,omitempty"`
}

const MaxScheduleLateMinutes = 24 * 60

func clampMaxLateMinutes(m int) int {
	if m <= 0 {
		return 0
	}
	if m > MaxScheduleLateMinutes {
		return MaxScheduleLateMinutes
	}
	return m
}

const scheduleSelectCols = `id, name, space, target_agent_id, target_name, cwd, kind, cron_expr, at_unix,
	prompt, prompt_file, gate_cmd, start_if_offline, enabled, approval_status, created_by,
	last_run_at, last_status, last_note, created_at, enabled_at, max_late_minutes`

func scanSchedule(r rowScanner) (Schedule, error) {
	var sc Schedule
	var startOff, enabled int
	err := r.Scan(&sc.ID, &sc.Name, &sc.Space, &sc.TargetAgentID, &sc.TargetName, &sc.Cwd, &sc.Kind, &sc.CronExpr,
		&sc.AtUnix, &sc.Prompt, &sc.PromptFile, &sc.GateCmd, &startOff, &enabled, &sc.ApprovalStatus, &sc.CreatedBy,
		&sc.LastRunAt, &sc.LastStatus, &sc.LastNote, &sc.CreatedAt, &sc.EnabledAt, &sc.MaxLateMinutes)
	if err != nil {
		return Schedule{}, err
	}
	sc.StartIfOffline = startOff != 0
	sc.Enabled = enabled != 0
	return sc, nil
}

func (s *Store) CreateSchedule(ctx context.Context, sc Schedule) (Schedule, error) {
	if strings.TrimSpace(sc.Space) == "" {
		sc.Space = "default"
	}
	if strings.TrimSpace(sc.Kind) == "" {
		if sc.AtUnix > 0 {
			sc.Kind = "at"
		} else {
			sc.Kind = "cron"
		}
	}
	if strings.TrimSpace(sc.ApprovalStatus) == "" {
		sc.ApprovalStatus = "approved"
	}
	if strings.TrimSpace(sc.CreatedBy) == "" {
		sc.CreatedBy = "owner"
	}
	if sc.CreatedAt == 0 {
		sc.CreatedAt = time.Now().Unix()
	}
	if sc.Enabled && sc.EnabledAt == 0 {
		sc.EnabledAt = sc.CreatedAt
	}
	sc.MaxLateMinutes = clampMaxLateMinutes(sc.MaxLateMinutes)
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if sc.ID == "" {
			id, err := NextIDTx(tx, "schedule", "c")
			if err != nil {
				return err
			}
			sc.ID = id
		} else if err := BumpCounterForIDTx(tx, "schedule", "c", sc.ID); err != nil {
			return err
		}
		_, err := tx.Exec(`
			INSERT INTO schedules(id, name, space, target_agent_id, target_name, cwd, kind, cron_expr, at_unix,
				prompt, prompt_file, gate_cmd, start_if_offline, enabled, approval_status, created_by,
				last_run_at, last_status, last_note, created_at, enabled_at, max_late_minutes)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sc.ID, sc.Name, strings.ToLower(sc.Space), sc.TargetAgentID, sc.TargetName, sc.Cwd, sc.Kind, sc.CronExpr,
			sc.AtUnix, sc.Prompt, sc.PromptFile, sc.GateCmd, boolInt(sc.StartIfOffline), boolInt(sc.Enabled),
			sc.ApprovalStatus, sc.CreatedBy, sc.LastRunAt, sc.LastStatus, sc.LastNote, sc.CreatedAt, sc.EnabledAt, sc.MaxLateMinutes)
		return err
	})
	return sc, err
}

func (s *Store) GetSchedule(id string) (Schedule, error) {
	sc, err := scanSchedule(s.db.QueryRow(`SELECT `+scheduleSelectCols+` FROM schedules WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Schedule{}, ErrNotFound
	}
	return sc, err
}

func (s *Store) ListSchedules(space string) ([]Schedule, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(space) != "" {
		rows, err = s.db.Query(`SELECT `+scheduleSelectCols+` FROM schedules WHERE space = ? ORDER BY created_at, id`, strings.ToLower(space))
	} else {
		rows, err = s.db.Query(`SELECT ` + scheduleSelectCols + ` FROM schedules ORDER BY created_at, id`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Schedule
	for rows.Next() {
		sc, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

func (s *Store) UpdateSchedule(ctx context.Context, id string, fn func(*Schedule)) (Schedule, error) {
	var updated Schedule
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		sc, err := scanSchedule(tx.QueryRow(`SELECT `+scheduleSelectCols+` FROM schedules WHERE id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		wasEnabled := sc.Enabled
		origEnabledAt := sc.EnabledAt
		origCron := sc.CronExpr
		origAt := sc.AtUnix
		origLastStatus := strings.ToLower(strings.TrimSpace(sc.LastStatus))
		origApproval := strings.ToLower(strings.TrimSpace(sc.ApprovalStatus))
		fn(&sc)
		timeChanged := strings.TrimSpace(sc.CronExpr) != strings.TrimSpace(origCron) || sc.AtUnix != origAt
		isFinished := origLastStatus == "done" || origLastStatus == "cancelled" || origApproval == "done" || origApproval == "cancelled"
		if sc.Kind == "at" && sc.AtUnix != origAt && sc.AtUnix > 0 && !isFinished {
			// Deliberately re-timing a missed or already-fired one-time schedule resets its
			// run state so it will fire once at the new time. Never clear "done" or "cancelled",
			// and switching on without changing AtUnix leaves LastRunAt intact so it never repeats.
			sc.LastRunAt = 0
			sc.LastStatus = ""
			sc.LastNote = ""
		}
		if sc.Enabled && (!wasEnabled || timeChanged) && sc.EnabledAt == origEnabledAt {
			sc.EnabledAt = time.Now().Unix()
		}
		sc.MaxLateMinutes = clampMaxLateMinutes(sc.MaxLateMinutes)
		_, err = tx.Exec(`
			UPDATE schedules SET name=?, space=?, target_agent_id=?, target_name=?, cwd=?, kind=?, cron_expr=?, at_unix=?,
				prompt=?, prompt_file=?, gate_cmd=?, start_if_offline=?, enabled=?, approval_status=?,
				last_run_at=?, last_status=?, last_note=?, enabled_at=?, max_late_minutes=?
			WHERE id = ?`,
			sc.Name, strings.ToLower(sc.Space), sc.TargetAgentID, sc.TargetName, sc.Cwd, sc.Kind, sc.CronExpr,
			sc.AtUnix, sc.Prompt, sc.PromptFile, sc.GateCmd, boolInt(sc.StartIfOffline), boolInt(sc.Enabled),
			sc.ApprovalStatus, sc.LastRunAt, sc.LastStatus, sc.LastNote, sc.EnabledAt, sc.MaxLateMinutes, sc.ID)
		updated = sc
		return err
	})
	return updated, err
}

func (s *Store) DeleteSchedule(ctx context.Context, id string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`DELETE FROM schedules WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}
