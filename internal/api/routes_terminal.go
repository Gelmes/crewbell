package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/launcher"
)

func (s *Server) routesTerminal() {
	s.mux.HandleFunc("GET /v1/agents/{id}/terminal/stream", s.handleTerminalStream)
	s.mux.HandleFunc("POST /v1/agents/{id}/terminal/input", s.handleTerminalInput)
	s.mux.HandleFunc("POST /v1/agents/{id}/terminal/keys", s.handleTerminalKeys)
}

// handleTerminalStream streams live terminal screen updates over SSE for the Web UI side panel.
// Strictly owner-only (never accepts agent launch tokens).
func (s *Server) handleTerminalStream(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	ref := s.getTerminal(id)
	if ref == "" {
		writeErr(w, http.StatusNotFound, "agent has no live terminal")
		return
	}
	ctrl, ok := s.launcher.(launcher.Controller)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "launcher backend does not support terminal streaming")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	sendSnap := func(last string) (string, bool) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		screen, err := ctrl.Read(ctx, ref)
		if err != nil {
			b, _ := json.Marshal(map[string]any{"terminal": ref, "error": err.Error()})
			fmt.Fprintf(w, "event: error\ndata: %s\n\n", b)
			flusher.Flush()
			return last, false
		}
		if screen != last {
			info, _ := ctrl.Inspect(ctx, ref)
			b, _ := json.Marshal(map[string]any{
				"terminal": ref,
				"screen":   screen,
				"state":    info.State,
				"status":   info.Status,
				"turn":     info.Turn,
			})
			fmt.Fprintf(w, "event: screen\ndata: %s\n\n", b)
			flusher.Flush()
			return screen, true
		}
		return last, true
	}

	last, alive := sendSnap("")
	if !alive {
		return
	}
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if s.getTerminal(id) != ref {
				fmt.Fprintf(w, "event: closed\ndata: {\"reason\":\"terminal_stopped\"}\n\n")
				flusher.Flush()
				return
			}
			last, alive = sendSnap(last)
			if !alive {
				return
			}
		}
	}
}

// handleTerminalInput sends text into a live agent terminal (owner-only, audit-logged).
func (s *Server) handleTerminalInput(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	ref := s.getTerminal(id)
	if ref == "" {
		writeErr(w, http.StatusNotFound, "agent has no live terminal")
		return
	}
	waker, ok := s.launcher.(launcher.Waker)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "launcher backend does not support terminal input")
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := readJSON(r, &body); err != nil || strings.TrimSpace(body.Text) == "" {
		writeErr(w, http.StatusBadRequest, "text is required")
		return
	}
	s.log.Info("terminal.input", "agent", id, "terminal", ref, "bytes", len(body.Text))
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := waker.Send(ctx, ref, body.Text); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleTerminalKeys sends control keys (enter, esc, ctrl+c, up, down) to a live terminal (owner-only, audit-logged).
func (s *Server) handleTerminalKeys(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	ref := s.getTerminal(id)
	if ref == "" {
		writeErr(w, http.StatusNotFound, "agent has no live terminal")
		return
	}
	ctrl, ok := s.launcher.(launcher.Controller)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "launcher backend does not support terminal keys")
		return
	}
	var body struct {
		Keys []string `json:"keys"`
	}
	if err := readJSON(r, &body); err != nil || len(body.Keys) == 0 {
		writeErr(w, http.StatusBadRequest, "keys array is required")
		return
	}
	s.log.Info("terminal.keys", "agent", id, "terminal", ref, "keys", strings.Join(body.Keys, ","))
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := ctrl.Keys(ctx, ref, body.Keys...); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
