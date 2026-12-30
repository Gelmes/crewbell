package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/schedules"
	"github.com/crewbell/crewbell/internal/store"
)

// isActiveInPeerlinkSchedules checks ~/.peerlink/schedules.json (read-only) to prevent
// enabling an imported schedule while peerlink is still running it.
func isActiveInPeerlinkSchedules(scheduleID string) bool {
	id := strings.TrimSpace(scheduleID)
	if id == "" {
		return false
	}
	dir := strings.TrimSpace(os.Getenv("CREWBELL_PEERLINK_DIR"))
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return false
		}
		dir = filepath.Join(home, ".peerlink")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "schedules.json"))
	if err != nil {
		return false
	}
	var list []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if json.Unmarshal(raw, &list) != nil {
		return false
	}
	for _, sc := range list {
		if strings.EqualFold(strings.TrimSpace(sc.ID), id) {
			st := strings.ToLower(strings.TrimSpace(sc.Status))
			return st != "done" && st != "cancelled" && st != "paused"
		}
	}
	return false
}

func (s *Server) checkScheduleEnableAllowed(id string) error {
	sc, err := s.store.GetSchedule(id)
	if err != nil {
		return err
	}
	st := strings.ToLower(strings.TrimSpace(sc.LastStatus))
	ap := strings.ToLower(strings.TrimSpace(sc.ApprovalStatus))
	if st == "done" || st == "cancelled" || ap == "done" || ap == "cancelled" {
		return fmt.Errorf("schedule %s is already %s and cannot be enabled", sc.ID, st+ap)
	}
	if !s.isPeerlinkRetired() && isActiveInPeerlinkSchedules(sc.ID) {
		return fmt.Errorf("schedule %s is still active in peerlink (~/.peerlink/schedules.json) — pause it in peerlink before enabling in Crewbell", sc.ID)
	}
	return nil
}

func (s *Server) routesSchedules() {
	s.mux.HandleFunc("GET /v1/schedules", s.handleListSchedules)
	s.mux.HandleFunc("POST /v1/schedules", s.handleCreateSchedule)
	s.mux.HandleFunc("PATCH /v1/schedules/{id}", s.handlePatchSchedule)
	s.mux.HandleFunc("DELETE /v1/schedules/{id}", s.handleDeleteSchedule)
	s.mux.HandleFunc("POST /v1/schedules/{id}/approve", s.handleApproveSchedule)
	s.mux.HandleFunc("POST /v1/schedules/{id}/run", s.handleRunSchedule)
}

func (s *Server) TickSchedules(ctx context.Context) {
	if s.schedules != nil {
		s.schedules.Tick(ctx)
	}
}

type scheduleView struct {
	store.Schedule
	NextRunUnix    int64  `json:"next_run_unix,omitempty"`
	State          string `json:"state"` // on | paused | waiting_approval | done | cancelled
	PeerlinkActive bool   `json:"peerlink_active,omitempty"`
}

func formatScheduleView(sc store.Schedule, now time.Time) scheduleView {
	st := strings.ToLower(strings.TrimSpace(sc.LastStatus))
	ap := strings.ToLower(strings.TrimSpace(sc.ApprovalStatus))
	state := "paused"
	switch {
	case st == "done" || ap == "done":
		state = "done"
	case st == "cancelled" || ap == "cancelled":
		state = "cancelled"
	case ap == "pending_approval":
		state = "waiting_approval"
	case sc.Enabled:
		state = "on"
	}
	return scheduleView{
		Schedule:       sc,
		NextRunUnix:    schedules.NextRunUnix(sc, now),
		State:          state,
		PeerlinkActive: isActiveInPeerlinkSchedules(sc.ID),
	}
}

func (s *Server) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	list, err := s.store.ListSchedules(r.URL.Query().Get("space"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now()
	plRetired := s.isPeerlinkRetired()
	views := make([]scheduleView, len(list))
	for i, sc := range list {
		v := formatScheduleView(sc, now)
		if plRetired {
			v.PeerlinkActive = false
		}
		views[i] = v
	}
	writeJSON(w, http.StatusOK, map[string]any{"schedules": views})
}

func (s *Server) handleCreateSchedule(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var sc store.Schedule
	if err := readJSON(r, &sc); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if sc.Kind == "at" && sc.AtUnix <= 0 {
		writeErr(w, http.StatusBadRequest, "at_unix is required for one-off schedules")
		return
	}
	if sc.Kind != "at" && strings.TrimSpace(sc.CronExpr) == "" {
		writeErr(w, http.StatusBadRequest, "cron_expr is required for cron schedules")
		return
	}
	sc.ApprovalStatus = "approved"
	sc.CreatedBy = "owner"
	created, err := s.store.CreateSchedule(r.Context(), sc)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("schedule.create", "schedule", created.ID, "name", created.Name, "enabled", created.Enabled)
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handlePatchSchedule(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		Name           *string `json:"name"`
		TargetAgentID  *string `json:"target_agent_id"`
		TargetName     *string `json:"target_name"`
		Cwd            *string `json:"cwd"`
		CronExpr       *string `json:"cron_expr"`
		AtUnix         *int64  `json:"at_unix"`
		Prompt         *string `json:"prompt"`
		PromptFile     *string `json:"prompt_file"`
		GateCmd        *string `json:"gate_cmd"`
		StartIfOffline *bool   `json:"start_if_offline"`
		Enabled        *bool   `json:"enabled"`
		MaxLateMinutes *int    `json:"max_late_minutes"`
		Force          bool    `json:"force"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	id := r.PathValue("id")
	if body.Enabled != nil && *body.Enabled && !body.Force {
		if err := s.checkScheduleEnableAllowed(id); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeErr(w, http.StatusNotFound, "schedule not found")
				return
			}
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
	}
	autoTargetName := ""
	if body.TargetAgentID != nil {
		tid := strings.TrimSpace(*body.TargetAgentID)
		*body.TargetAgentID = tid
		if tid != "" && body.TargetName == nil {
			if ag, aErr := s.store.GetAgent(tid); aErr == nil && ag.CanonicalName != "" {
				autoTargetName = ag.CanonicalName
			}
		}
	}
	updated, err := s.store.UpdateSchedule(r.Context(), id, func(sc *store.Schedule) {
		if body.Name != nil {
			sc.Name = strings.TrimSpace(*body.Name)
		}
		if body.TargetAgentID != nil {
			sc.TargetAgentID = *body.TargetAgentID
			if autoTargetName != "" {
				sc.TargetName = autoTargetName
			}
		}
		if body.TargetName != nil {
			sc.TargetName = strings.TrimSpace(*body.TargetName)
		}
		if body.Cwd != nil {
			sc.Cwd = strings.TrimSpace(*body.Cwd)
		}
		if body.CronExpr != nil {
			sc.CronExpr = strings.TrimSpace(*body.CronExpr)
		}
		if body.AtUnix != nil {
			sc.AtUnix = *body.AtUnix
		}
		if body.Prompt != nil {
			sc.Prompt = *body.Prompt
		}
		if body.PromptFile != nil {
			sc.PromptFile = strings.TrimSpace(*body.PromptFile)
		}
		if body.GateCmd != nil {
			sc.GateCmd = strings.TrimSpace(*body.GateCmd)
		}
		if body.StartIfOffline != nil {
			sc.StartIfOffline = *body.StartIfOffline
		}
		if body.Enabled != nil {
			sc.Enabled = *body.Enabled
		}
		if body.MaxLateMinutes != nil {
			sc.MaxLateMinutes = *body.MaxLateMinutes
		}
	})
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "schedule not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("schedule.update", "schedule", updated.ID, "enabled", updated.Enabled)
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	if err := s.store.DeleteSchedule(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "schedule not found")
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("schedule.delete", "schedule", id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

func (s *Server) handleApproveSchedule(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		Enable bool `json:"enable"`
		Force  bool `json:"force"`
	}
	_ = readJSON(r, &body)
	id := r.PathValue("id")
	if body.Enable && !body.Force {
		if err := s.checkScheduleEnableAllowed(id); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeErr(w, http.StatusNotFound, "schedule not found")
				return
			}
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
	}
	updated, err := s.store.UpdateSchedule(r.Context(), id, func(sc *store.Schedule) {
		sc.ApprovalStatus = "approved"
		if body.Enable {
			sc.Enabled = true
		}
	})
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "schedule not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("schedule.approve", "schedule", updated.ID, "enabled", updated.Enabled)
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleRunSchedule(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	sc, err := s.schedules.Fire(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "schedule not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sc)
}
