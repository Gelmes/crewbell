package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/crewbell/crewbell/internal/store"
)

func (s *Server) registerRuleRoutes() {
	s.mux.HandleFunc("PATCH /v1/rules/{id}", s.handleUpdateRule)
	s.mux.HandleFunc("DELETE /v1/rules/{id}", s.handleRemoveRule)
	s.mux.HandleFunc("POST /v1/rules/{id}/restore", s.handleRestoreRule)
	s.mux.HandleFunc("GET /v1/rules/{id}/history", s.handleRuleHistory)
}

func (s *Server) handleUpdateRule(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	var body struct {
		Title  *string `json:"title"`
		Topic  *string `json:"topic"`
		Space  *string `json:"space"`
		Text   *string `json:"text"`
		Status *string `json:"status"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Text != nil && strings.TrimSpace(*body.Text) == "" {
		writeErr(w, http.StatusBadRequest, "text cannot be empty")
		return
	}
	if body.Status != nil {
		switch strings.ToLower(strings.TrimSpace(*body.Status)) {
		case "active", "off", "pending":
		default:
			writeErr(w, http.StatusBadRequest, "status must be active, off, or pending")
			return
		}
	}
	updated, err := s.store.UpdateRule(r.Context(), id, func(cur *store.Rule) {
		if body.Title != nil {
			cur.Title = strings.TrimSpace(*body.Title)
		}
		if body.Topic != nil {
			cur.Topic = strings.TrimSpace(*body.Topic)
		}
		if body.Space != nil {
			sp := strings.ToLower(strings.TrimSpace(*body.Space))
			if sp == "global" || sp == "all" {
				sp = "*"
			}
			cur.Space = sp
		}
		if body.Text != nil {
			cur.Text = strings.TrimSpace(*body.Text)
		}
		if body.Status != nil {
			cur.Status = strings.ToLower(strings.TrimSpace(*body.Status))
		}
	}, "owner")
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "rule not found")
		return
	}
	if errors.Is(err, store.ErrRuleRemoved) {
		writeErr(w, http.StatusConflict, "rule is removed; restore it before editing")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("rule.update", "rule", updated.ID, "status", updated.Status)
	if updated.Status != "pending" {
		s.resolveRuleProposalCards(r.Context(), updated.ID, updated.Status)
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleRemoveRule(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	removed, err := s.store.RemoveRule(r.Context(), id, "owner")
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "rule not found")
		return
	}
	if errors.Is(err, store.ErrRuleRemoved) {
		writeErr(w, http.StatusConflict, "rule is removed; restore it before editing")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("rule.remove", "rule", removed.ID)
	s.resolveRuleProposalCards(r.Context(), removed.ID, "removed")
	writeJSON(w, http.StatusOK, removed)
}

func (s *Server) resolveRuleProposalCards(ctx context.Context, ruleID, resolution string) {
	openItems, err := s.store.ListInbox("open")
	if err != nil {
		return
	}
	for _, it := range openItems {
		if it.Kind == "rule_proposal" && it.RefID == ruleID {
			_, _ = s.store.ResolveInboxItem(ctx, it.ID, resolution)
		}
	}
}

func (s *Server) handleRestoreRule(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	restored, err := s.store.RestoreRule(r.Context(), id, "owner")
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "rule not found")
		return
	}
	if errors.Is(err, store.ErrRuleRemoved) {
		writeErr(w, http.StatusConflict, "rule is removed; restore it before editing")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("rule.restore", "rule", restored.ID, "status", restored.Status)
	writeJSON(w, http.StatusOK, restored)
}

func (s *Server) handleRuleHistory(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	if _, err := s.store.GetRule(id); errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "rule not found")
		return
	}
	entries, err := s.store.ListRuleHistory(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"history": nonNil(entries)})
}
