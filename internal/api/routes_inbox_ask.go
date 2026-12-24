package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/store"
)

func (s *Server) routesInboxAsk() {
	s.mux.HandleFunc("POST /v1/inbox/{id}/ask", s.handleInboxAsk)
	s.mux.HandleFunc("POST /v1/client/inbox/{id}/ask", s.handleClientInboxAsk)
}

func (s *Server) handleInboxAsk(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	s.doInboxAsk(w, r)
}

func (s *Server) handleClientInboxAsk(w http.ResponseWriter, r *http.Request) {
	_, isOwner, ok := s.requireClient(w, r, "messages:send")
	if !ok {
		return
	}
	id := r.PathValue("id")
	if cur, err := s.store.GetInboxItem(id); err == nil && !isOwner && isOwnerOnlyInboxKind(cur.Kind) {
		writeErr(w, http.StatusForbidden, "owner-only inbox item")
		return
	}
	s.doInboxAsk(w, r)
}

func (s *Server) doInboxAsk(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Text string `json:"text"`
	}
	if err := readJSON(r, &body); err != nil || strings.TrimSpace(body.Text) == "" {
		writeErr(w, http.StatusBadRequest, "text is required")
		return
	}
	it, err := s.store.GetInboxItem(id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "inbox item not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	target := strings.TrimSpace(it.AgentID)
	if target == "" || target == "user" {
		writeErr(w, http.StatusBadRequest, "inbox item has no requesting agent to ask")
		return
	}
	question := strings.TrimSpace(body.Text)
	msgText := fmt.Sprintf("the owner asks about Inbox item %s (%s): %s\n(Reply with reply_to: %q so your answer appears directly on the Inbox card.)",
		it.ID, it.Title, question, it.ID)
	res, err := s.broker.Send(r.Context(), delivery.Message{
		FromAgentID: "user",
		FromName:    "user",
		ToKind:      "agent",
		ToRef:       target,
		Kind:        "message",
		ReplyTo:     it.ID,
		ExpectsReply: true,
		Text:        msgText,
		Wake:        true,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.log.Info("inbox.ask", "item", it.ID, "agent", target, "msg", res.ID)
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "message": res})
}

type enrichedInboxItem struct {
	store.InboxItem
	AgentName      string              `json:"agent_name,omitempty"`
	PeerlinkActive bool                `json:"peerlink_active,omitempty"`
	Thread         []store.MessageView `json:"thread,omitempty"`
}

func (s *Server) enrichInboxItems(items []store.InboxItem) []enrichedInboxItem {
	if len(items) == 0 {
		return []enrichedInboxItem{}
	}
	agentNames := map[string]string{}
	if agents, err := s.store.ListAgents(""); err == nil {
		for _, a := range agents {
			agentNames[a.ID] = a.CanonicalName
		}
	}
	out := make([]enrichedInboxItem, 0, len(items))
	for _, it := range items {
		row := enrichedInboxItem{
			InboxItem: it,
			AgentName: agentNames[it.AgentID],
		}
		if it.Kind == "schedule_approval" && it.RefID != "" {
			row.PeerlinkActive = isActiveInPeerlinkSchedules(it.RefID)
		}
		if msgs, err := s.store.ListMessagesByReplyTo(it.ID, 20); err == nil && len(msgs) > 0 {
			row.Thread = msgs
		}
		out = append(out, row)
	}
	return out
}
