package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/crewbell/crewbell/internal/store"
)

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

func (s *Server) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	list, err := s.store.ListSchedules(r.URL.Query().Get("space"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schedules": nonNil(list)})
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
		CronExpr       *string `json:"cron_expr"`
		AtUnix         *int64  `json:"at_unix"`
		Prompt         *string `json:"prompt"`
		PromptFile     *string `json:"prompt_file"`
		GateCmd        *string `json:"gate_cmd"`
		StartIfOffline *bool   `json:"start_if_offline"`
		Enabled        *bool   `json:"enabled"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := s.store.UpdateSchedule(r.Context(), r.PathValue("id"), func(sc *store.Schedule) {
		if body.Name != nil {
			sc.Name = strings.TrimSpace(*body.Name)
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
	}
	_ = readJSON(r, &body)
	updated, err := s.store.UpdateSchedule(r.Context(), r.PathValue("id"), func(sc *store.Schedule) {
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
