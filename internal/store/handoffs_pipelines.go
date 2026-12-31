package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// AgentHandoff stores a structured handoff recorded when an agent sleeps or retires.
type AgentHandoff struct {
	ID            string   `json:"id"`
	AgentID       string   `json:"agent_id"`
	CreatedAt     int64    `json:"created_at"`
	Reason        string   `json:"reason"` // day_end | owner_sleep | agent_sleep | one_shot | idle_timeout | manual
	Source        string   `json:"source"` // agent_written | snapshot_fallback
	Summary       string   `json:"summary"`
	OpenTasks     []string `json:"open_tasks,omitempty"`
	SessionID     string   `json:"session_id,omitempty"`
	ContextTokens int64    `json:"context_tokens,omitempty"`
}

// PipelineStep defines one step in a saved multi-step workflow.
type PipelineStep struct {
	Name      string `json:"name"`
	AgentRef  string `json:"agent_ref"` // agent_id or canonical_name
	Prompt    string `json:"prompt"`
	RunStyle  string `json:"run_style,omitempty"`  // optional override (e.g. one-shot)
	OnFailure string `json:"on_failure,omitempty"` // stop (default) | continue
}

// Pipeline is a saved multi-step workflow.
type Pipeline struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Space       string         `json:"space"`
	Description string         `json:"description,omitempty"`
	Concurrency string         `json:"concurrency"` // serial (default) | parallel
	Steps       []PipelineStep `json:"steps"`
	CreatedAt   int64          `json:"created_at"`
	UpdatedAt   int64          `json:"updated_at"`
}

// PipelineStepState tracks one step inside a pipeline run.
type PipelineStepState struct {
	Step   int    `json:"step"`
	Name   string `json:"name"`
	TaskID string `json:"task_id,omitempty"`
	Status string `json:"status"` // pending | running | done | failed | cancelled
	Note   string `json:"note,omitempty"`
}

// PipelineRun is one execution (or queued execution) of a Pipeline.
type PipelineRun struct {
	ID          string              `json:"id"`
	PipelineID  string              `json:"pipeline_id"`
	Status      string              `json:"status"` // queued | running | done | failed | cancelled
	CurrentStep int                 `json:"current_step"`
	StepStates  []PipelineStepState `json:"step_states"`
	InputText   string              `json:"input_text,omitempty"`
	CreatedAt   int64               `json:"created_at"`
	FinishedAt  int64               `json:"finished_at,omitempty"`
}

func (s *Store) GetSpace(name string) (Space, error) {
	var sp Space
	err := s.db.QueryRow(`SELECT name, parent, lead_agent, description, created_at FROM spaces WHERE name = ?`,
		strings.ToLower(strings.TrimSpace(name))).Scan(&sp.Name, &sp.Parent, &sp.LeadAgent, &sp.Description, &sp.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Space{}, ErrNotFound
	}
	return sp, err
}

func (s *Store) CreateHandoff(ctx context.Context, h AgentHandoff) (AgentHandoff, error) {
	if h.CreatedAt == 0 {
		h.CreatedAt = time.Now().Unix()
	}
	if h.Reason == "" {
		h.Reason = "manual"
	}
	if h.Source == "" {
		h.Source = "snapshot_fallback"
	}
	tasksRaw, _ := json.Marshal(h.OpenTasks)
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if h.ID == "" {
			id, err := NextIDTx(tx, "handoff", "h")
			if err != nil {
				return err
			}
			h.ID = id
		}
		_, err := tx.Exec(`
			INSERT INTO agent_handoffs(id, agent_id, created_at, reason, source, summary, open_tasks_json, session_id, context_tokens)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			h.ID, h.AgentID, h.CreatedAt, h.Reason, h.Source, h.Summary, string(tasksRaw), h.SessionID, h.ContextTokens)
		return err
	})
	return h, err
}

func (s *Store) LatestHandoff(agentID string) (AgentHandoff, error) {
	var h AgentHandoff
	var tasksRaw string
	err := s.db.QueryRow(`
		SELECT id, agent_id, created_at, reason, source, summary, open_tasks_json, session_id, context_tokens
		FROM agent_handoffs WHERE agent_id = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`, agentID).
		Scan(&h.ID, &h.AgentID, &h.CreatedAt, &h.Reason, &h.Source, &h.Summary, &tasksRaw, &h.SessionID, &h.ContextTokens)
	if errors.Is(err, sql.ErrNoRows) {
		return AgentHandoff{}, ErrNotFound
	}
	if err != nil {
		return AgentHandoff{}, err
	}
	_ = json.Unmarshal([]byte(tasksRaw), &h.OpenTasks)
	return h, nil
}

// ListAgentHandoffs returns recorded handoffs for agentID ordered oldest-first.
func (s *Store) ListAgentHandoffs(agentID string) ([]AgentHandoff, error) {
	rows, err := s.db.Query(`
		SELECT id, agent_id, created_at, reason, source, summary, open_tasks_json, session_id, context_tokens
		FROM agent_handoffs WHERE agent_id = ? ORDER BY created_at ASC, rowid ASC`, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentHandoff
	for rows.Next() {
		var h AgentHandoff
		var tasksRaw string
		if err := rows.Scan(&h.ID, &h.AgentID, &h.CreatedAt, &h.Reason, &h.Source, &h.Summary, &tasksRaw, &h.SessionID, &h.ContextTokens); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(tasksRaw), &h.OpenTasks)
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *Store) CreatePipeline(ctx context.Context, p Pipeline) (Pipeline, error) {
	now := time.Now().Unix()
	if p.Space == "" {
		p.Space = "default"
	}
	if p.Concurrency == "" {
		p.Concurrency = "serial"
	}
	if p.CreatedAt == 0 {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	stepsRaw, _ := json.Marshal(p.Steps)
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if p.ID == "" {
			id, err := NextIDTx(tx, "pipeline", "p")
			if err != nil {
				return err
			}
			p.ID = id
		}
		_, err := tx.Exec(`
			INSERT INTO pipelines(id, name, space, description, concurrency, steps_json, created_at, updated_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET
				space=excluded.space, description=excluded.description, concurrency=excluded.concurrency,
				steps_json=excluded.steps_json, updated_at=excluded.updated_at`,
			p.ID, strings.TrimSpace(p.Name), strings.ToLower(p.Space), p.Description, p.Concurrency, string(stepsRaw), p.CreatedAt, p.UpdatedAt)
		if err != nil {
			return err
		}
		return tx.QueryRow(`SELECT id FROM pipelines WHERE name = ?`, strings.TrimSpace(p.Name)).Scan(&p.ID)
	})
	return p, err
}

func (s *Store) GetPipeline(id string) (Pipeline, error) {
	var p Pipeline
	var stepsRaw string
	err := s.db.QueryRow(`SELECT id, name, space, description, concurrency, steps_json, created_at, updated_at FROM pipelines WHERE id = ?`, id).
		Scan(&p.ID, &p.Name, &p.Space, &p.Description, &p.Concurrency, &stepsRaw, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Pipeline{}, ErrNotFound
	}
	if err != nil {
		return Pipeline{}, err
	}
	_ = json.Unmarshal([]byte(stepsRaw), &p.Steps)
	return p, nil
}

func (s *Store) ListPipelines() ([]Pipeline, error) {
	rows, err := s.db.Query(`SELECT id, name, space, description, concurrency, steps_json, created_at, updated_at FROM pipelines ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Pipeline
	for rows.Next() {
		var p Pipeline
		var stepsRaw string
		if err := rows.Scan(&p.ID, &p.Name, &p.Space, &p.Description, &p.Concurrency, &stepsRaw, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(stepsRaw), &p.Steps)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) CreatePipelineRun(ctx context.Context, r PipelineRun) (PipelineRun, error) {
	if r.CreatedAt == 0 {
		r.CreatedAt = time.Now().Unix()
	}
	if r.Status == "" {
		r.Status = "queued"
	}
	statesRaw, _ := json.Marshal(r.StepStates)
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if r.ID == "" {
			id, err := NextIDTx(tx, "pipeline_run", "pr")
			if err != nil {
				return err
			}
			r.ID = id
		}
		_, err := tx.Exec(`
			INSERT INTO pipeline_runs(id, pipeline_id, status, current_step, step_states_json, input_text, created_at, finished_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.PipelineID, r.Status, r.CurrentStep, string(statesRaw), r.InputText, r.CreatedAt, r.FinishedAt)
		return err
	})
	return r, err
}

func (s *Store) UpdatePipelineRun(ctx context.Context, r PipelineRun) error {
	statesRaw, _ := json.Marshal(r.StepStates)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			UPDATE pipeline_runs SET status=?, current_step=?, step_states_json=?, finished_at=? WHERE id=?`,
			r.Status, r.CurrentStep, string(statesRaw), r.FinishedAt, r.ID)
		return err
	})
}

func (s *Store) ListPipelineRuns(pipelineID string) ([]PipelineRun, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if pipelineID != "" {
		rows, err = s.db.Query(`
			SELECT id, pipeline_id, status, current_step, step_states_json, input_text, created_at, finished_at
			FROM pipeline_runs WHERE pipeline_id = ? ORDER BY created_at ASC`, pipelineID)
	} else {
		rows, err = s.db.Query(`
			SELECT id, pipeline_id, status, current_step, step_states_json, input_text, created_at, finished_at
			FROM pipeline_runs ORDER BY created_at DESC LIMIT 50`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PipelineRun
	for rows.Next() {
		var r PipelineRun
		var statesRaw string
		if err := rows.Scan(&r.ID, &r.PipelineID, &r.Status, &r.CurrentStep, &statesRaw, &r.InputText, &r.CreatedAt, &r.FinishedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(statesRaw), &r.StepStates)
		out = append(out, r)
	}
	return out, rows.Err()
}
