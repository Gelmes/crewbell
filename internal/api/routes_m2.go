package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/identity"
	"github.com/crewbell/crewbell/internal/store"
)

func (s *Server) routesM2() {
	s.mux.HandleFunc("POST /v1/agents/{id}/launches", s.handleMintLaunch)
	s.mux.HandleFunc("POST /v1/agents/{id}/continue", s.handleContinuation)
	s.mux.HandleFunc("POST /v1/agents/{id}/retire", s.handleRetire)
	s.mux.HandleFunc("POST /v1/messages", s.handleSendMessage)
	s.mux.HandleFunc("POST /v1/deliveries/pull", s.handlePullDeliveries)
	s.mux.HandleFunc("POST /v1/deliveries/ack", s.handleAckDeliveries)
	s.mux.HandleFunc("POST /v1/threads/close", s.handleCloseThreads)
	s.mux.HandleFunc("GET /v1/stream", s.handleAgentStream)
}

func (s *Server) authLaunch(w http.ResponseWriter, r *http.Request) (identity.Launch, bool) {
	tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if tok == "" {
		writeErr(w, http.StatusUnauthorized, "missing Bearer launch token")
		return identity.Launch{}, false
	}
	pid, _ := strconv.Atoi(r.Header.Get("X-Crewbell-PID"))
	procStart, _ := strconv.ParseInt(r.Header.Get("X-Crewbell-Proc-Start"), 10, 64)
	l, err := s.identity.Authenticate(r.Context(), tok, pid, procStart)
	if err != nil {
		code := http.StatusUnauthorized
		if errors.Is(err, identity.ErrPIDRequired) {
			code = http.StatusBadRequest
		} else if errors.Is(err, identity.ErrGenerationSuperseded) || errors.Is(err, identity.ErrTokenBoundToOtherProcess) {
			code = http.StatusConflict
		}
		writeErr(w, code, err.Error())
		return identity.Launch{}, false
	}
	s.markLaunchReady(l.AgentID, l.Generation)
	return l, true
}

func (s *Server) handleMintLaunch(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	var body struct {
		Intent string `json:"intent"`
	}
	_ = readJSON(r, &body)
	l, err := s.identity.MintLaunch(r.Context(), id, body.Intent)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	}
	if errors.Is(err, store.ErrNameTaken) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("launch.mint", "agent", l.AgentID, "gen", l.Generation, "intent", l.Intent)
	writeJSON(w, http.StatusCreated, l)
}

func (s *Server) handleContinuation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// Requires either owner auth OR the caller's own valid launch token for id (an agent id alone is never enough).
	if !s.auth.IsOwner(r) {
		l, ok := s.authLaunch(w, r)
		if !ok {
			return
		}
		if l.AgentID != id {
			writeErr(w, http.StatusForbidden, "launch token does not belong to target agent")
			return
		}
	}
	var body struct {
		Intent    string `json:"intent"` // "continue" or "copy"
		Name      string `json:"name"`
		Cwd       string `json:"cwd"`
		PID       int    `json:"pid"`
		ProcStart int64  `json:"proc_start"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Intent != "continue" && body.Intent != "copy" {
		writeErr(w, http.StatusBadRequest, `intent must be "continue" or "copy"`)
		return
	}
	l, err := s.identity.HandleRuntimeContinuation(r.Context(), id, body.Intent, body.Name, body.Cwd, body.PID, body.ProcStart)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	}
	if errors.Is(err, store.ErrNameTaken) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("launch.continuation", "from", id, "agent", l.AgentID, "gen", l.Generation, "intent", body.Intent)
	writeJSON(w, http.StatusCreated, l)
}

func (s *Server) handleRetire(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.auth.IsOwner(r) {
		l, ok := s.authLaunch(w, r)
		if !ok {
			return
		}
		if l.AgentID != id {
			target, err := s.store.GetAgent(id)
			if errors.Is(err, store.ErrNotFound) {
				writeErr(w, http.StatusNotFound, "agent not found")
				return
			}
			if err != nil || target.HiredBy != l.AgentID {
				writeErr(w, http.StatusForbidden, "an agent may only retire itself or a worker it hired")
				return
			}
		}
	}
	if err := s.identity.Retire(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "agent not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("agent.retire", "agent", id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "retired": id})
}

func (s *Server) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		delivery.Message
		Wake *bool `json:"wake"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	msg := body.Message
	if body.Wake != nil {
		msg.Wake = *body.Wake
	} else {
		// Match MCP send_message: direct messages/tasks wake sleeping non-held agents by default;
		// announcements default to wake=false unless explicitly requested.
		msg.Wake = !strings.EqualFold(strings.TrimSpace(msg.Kind), "announcement")
	}
	if strings.TrimSpace(msg.Text) == "" {
		writeErr(w, http.StatusBadRequest, "text is required")
		return
	}
	// Require either an agent launch token (enforcing caller identity) or owner auth (UI/owner sends).
	if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		l, ok := s.authLaunch(w, r)
		if !ok {
			return
		}
		msg.FromAgentID = l.AgentID
		if a, err := s.store.GetAgent(l.AgentID); err == nil {
			msg.FromName = a.CanonicalName
		}
	} else if s.auth.IsOwner(r) {
		if msg.FromAgentID == "" {
			msg.FromAgentID = "user"
			msg.FromName = "user"
		}
	} else {
		writeErr(w, http.StatusUnauthorized, "launch token or owner authentication required")
		return
	}
	if strings.TrimSpace(msg.ToRef) == "" && !strings.EqualFold(strings.TrimSpace(msg.ToKind), "user") {
		writeErr(w, http.StatusBadRequest, "to_kind and to_ref are required")
		return
	}
	sent, err := s.broker.Send(r.Context(), msg)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, sent)
}

func (s *Server) handlePullDeliveries(w http.ResponseWriter, r *http.Request) {
	l, ok := s.authLaunch(w, r)
	if !ok {
		return
	}
	if s.isAgentStopping(l.AgentID) {
		writeJSON(w, http.StatusOK, map[string]any{"messages": []delivery.Message{}})
		return
	}
	var body struct {
		ConfirmTransport bool `json:"confirm_transport"`
		MaxChars         int  `json:"max_chars"`
	}
	_ = readJSON(r, &body)
	if body.ConfirmTransport {
		_ = s.broker.ConfirmTransportSeen(r.Context(), l.AgentID)
		s.settleSeenSchedulesForAgent(l.AgentID)
	}
	msgs, err := s.broker.PullDueWithBudget(r.Context(), l.AgentID, body.MaxChars)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if body.ConfirmTransport {
		if len(msgs) > 0 {
			s.setAgentLiveState(r.Context(), l.AgentID, "working", msgs[0].Text, true)
		} else {
			s.setAgentLiveState(r.Context(), l.AgentID, "idle", "", false)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": nonNil(msgs)})
}

func (s *Server) handleAckDeliveries(w http.ResponseWriter, r *http.Request) {
	l, ok := s.authLaunch(w, r)
	if !ok {
		return
	}
	if s.isAgentStopping(l.AgentID) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": "stopping"})
		return
	}
	var body struct {
		IDs     []string `json:"ids"`
		Stage   string   `json:"stage"` // transport | seen_in_turn | completed
		Holding []string `json:"holding"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.broker.Ack(r.Context(), l.AgentID, body.IDs, body.Stage, body.Holding); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if body.Stage == "seen_in_turn" || body.Stage == "completed" {
		s.onMessagesSeenInTurn(l.AgentID, body.IDs)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleCloseThreads(w http.ResponseWriter, r *http.Request) {
	l, ok := s.authLaunch(w, r)
	if !ok {
		return
	}
	var body struct {
		IDs        []string `json:"ids"`
		Reason     string   `json:"reason"`
		Outcome    string   `json:"outcome"`
		ReplacedBy string   `json:"replaced_by"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	closed, err := s.broker.CloseThreadsWithOptions(r.Context(), l.AgentID, body.IDs, delivery.CloseThreadOptions{
		Reason:     body.Reason,
		Outcome:    body.Outcome,
		ReplacedBy: body.ReplacedBy,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"closed": nonNil(closed)})
}

func (s *Server) handleAgentStream(w http.ResponseWriter, r *http.Request) {
	l, ok := s.authLaunch(w, r)
	if !ok {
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

	ch, detach := s.broker.AttachStream(l.AgentID, l.Generation, l.BoundPID)
	defer detach()

	fmt.Fprintf(w, "event: ready\ndata: {\"agent_id\":%q,\"generation\":%d}\n\n", l.AgentID, l.Generation)
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			b, _ := json.Marshal(ev)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, b)
			flusher.Flush()
			if ev.Type == "fenced" || ev.Type == "stream_replaced" {
				return
			}
		}
	}
}
