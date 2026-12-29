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
	s.doInboxAsk(w, r, "The owner")
}

func (s *Server) handleClientInboxAsk(w http.ResponseWriter, r *http.Request) {
	dev, isOwner, ok := s.requireClient(w, r, "messages:send")
	if !ok {
		return
	}
	id := r.PathValue("id")
	if cur, err := s.store.GetInboxItem(id); err == nil && !isOwner && isOwnerOnlyInboxKind(cur.Kind) {
		writeErr(w, http.StatusForbidden, "owner-only inbox item")
		return
	}
	asker := "The owner"
	if !isOwner && strings.TrimSpace(dev.Name) != "" {
		asker = strings.TrimSpace(dev.Name)
	}
	s.doInboxAsk(w, r, asker)
}

// isHeldOrPeerlinkOnly returns true when an agent is still held on peerlink, or when a
// non-online agent is running in peerlink. An agent with a live Crewbell session (status == "online")
// also appears in peerlink's running.json under Option D dual-homing because its session loads the
// peerlink plugin, so online Crewbell agents must never be treated as held.
func isHeldOrPeerlinkOnly(ag store.Agent) bool {
	if ag.Status == "online" {
		return false
	}
	return ag.Status == "held" || isRunningInPeerlink(ag)
}

// stripInboxAskWrapper removes Crewbell's agent-facing prompt framing so thread views show
// only what the owner actually typed.
func stripInboxAskWrapper(text string) string {
	s := strings.TrimSpace(text)
	if idx := strings.Index(s, " asks about Inbox item "); idx >= 0 {
		rest := s[idx+len(" asks about Inbox item "):]
		if closeParen := strings.Index(rest, "): "); closeParen >= 0 {
			s = rest[closeParen+3:]
		}
	}
	if tail := strings.Index(s, "\n(Reply with reply_to:"); tail >= 0 {
		s = s[:tail]
	}
	return strings.TrimSpace(s)
}

// findReleasedCrewbellAgent returns the non-retired Crewbell agent if it has moved off
// peerlink (status != "held"), matching either it.AgentID or peerlinkWho by name/slug.
func (s *Server) findReleasedCrewbellAgent(it store.InboxItem, peerlinkWho string) (store.Agent, bool) {
	if id := strings.TrimSpace(it.AgentID); id != "" && id != "user" {
		if ag, err := s.store.GetAgent(id); err == nil && ag.RetiredAt == 0 && ag.Status != "held" {
			return ag, true
		}
	}
	want := strings.TrimSpace(peerlinkWho)
	if want == "" {
		return store.Agent{}, false
	}
	wantSlug := store.AgentSlug(want)
	if agents, err := s.store.ListAgents(""); err == nil {
		for _, a := range agents {
			if a.RetiredAt != 0 || a.Status == "held" {
				continue
			}
			if strings.EqualFold(a.CanonicalName, want) || (wantSlug != "" && store.AgentSlug(a.CanonicalName) == wantSlug) {
				return a, true
			}
		}
	}
	return store.Agent{}, false
}

func (s *Server) doInboxAsk(w http.ResponseWriter, r *http.Request, asker string) {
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
	if meta, isMirrored := parsePeerlinkMirrorMeta(it.PayloadJSON); isMirrored {
		// If the agent has since moved (released) onto Crewbell (e.g. Lead-Belly a34 on i916),
		// deliver directly to the Crewbell agent and wake it instead of sending to dead peerlink.
		if releasedAg, ok := s.findReleasedCrewbellAgent(it, meta.PeerlinkWho); ok {
			question := strings.TrimSpace(body.Text)
			msgText := fmt.Sprintf("%s asks about Inbox item %s (%s): %s\n(Reply with reply_to: %q so your answer appears directly on the Inbox card.)",
				asker, it.ID, it.Title, question, it.ID)
			res, sendErr := s.broker.Send(r.Context(), delivery.Message{
				FromAgentID:  "user",
				FromName:     "user",
				ToKind:       "agent",
				ToRef:        releasedAg.ID,
				Kind:         "message",
				ReplyTo:      it.ID,
				ExpectsReply: true,
				Text:         msgText,
				Wake:         true,
			})
			if sendErr != nil {
				writeErr(w, http.StatusBadRequest, sendErr.Error())
				return
			}
			s.log.Info("inbox.ask", "item", it.ID, "agent", releasedAg.ID, "msg", res.ID, "migrated_from_peerlink", true)
			writeJSON(w, http.StatusCreated, map[string]any{
				"ok":               true,
				"message":          res,
				"held_in_peerlink": false,
			})
			return
		}
		question := strings.TrimSpace(body.Text)
		sentID, plNote, fwErr := s.forwardMirroredAsk(r.Context(), it, asker, question)
		if fwErr != nil {
			writeErr(w, http.StatusBadGateway, fwErr.Error())
			return
		}
		// Record the owner's ask locally on the card's thread so it appears immediately.
		msg, _ := s.store.CreateMirroredUserMessage(r.Context(), store.MessageView{
			FromAgentID: "user",
			FromName:    "user",
			Kind:        "message",
			Text:        question,
			ReplyTo:     it.ID,
		}, "", 0)
		s.log.Info("inbox.ask", "item", it.ID, "via", "peerlink", "peerlink_sent_id", sentID)
		writeJSON(w, http.StatusCreated, map[string]any{
			"ok":               true,
			"via_peerlink":     true,
			"peerlink_sent_id": sentID,
			"message":          msg,
			"notice":           plNote,
		})
		return
	}
	target := strings.TrimSpace(it.AgentID)
	if target == "" || target == "user" {
		writeErr(w, http.StatusBadRequest, "inbox item has no requesting agent to ask")
		return
	}
	question := strings.TrimSpace(body.Text)
	heldOrPeerlink := false
	if ag, err := s.store.GetAgent(target); err == nil {
		if isHeldOrPeerlinkOnly(ag) {
			heldOrPeerlink = true
		}
	}
	msgText := fmt.Sprintf("%s asks about Inbox item %s (%s): %s\n(Reply with reply_to: %q so your answer appears directly on the Inbox card.)",
		asker, it.ID, it.Title, question, it.ID)
	res, err := s.broker.Send(r.Context(), delivery.Message{
		FromAgentID:  "user",
		FromName:     "user",
		ToKind:       "agent",
		ToRef:        target,
		Kind:         "message",
		ReplyTo:      it.ID,
		ExpectsReply: true,
		Text:         msgText,
		Wake:         !heldOrPeerlink,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	notice := ""
	if heldOrPeerlink {
		notice = "This agent is still on peerlink; question queued without waking a second copy — check peerlink for its reply."
	}
	s.log.Info("inbox.ask", "item", it.ID, "agent", target, "msg", res.ID, "held_in_peerlink", heldOrPeerlink)
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok":               true,
		"message":          res,
		"held_in_peerlink": heldOrPeerlink,
		"notice":           notice,
	})
}

type enrichedInboxItem struct {
	store.InboxItem
	AgentName       string              `json:"agent_name,omitempty"`
	AgentAvatarURL  string              `json:"agent_avatar_url,omitempty"`
	AgentHeld       bool                `json:"agent_held,omitempty"`
	ViaPeerlink     bool                `json:"via_peerlink,omitempty"`
	PeerlinkOffline bool                `json:"peerlink_offline,omitempty"`
	PeerlinkActive  bool                `json:"peerlink_active,omitempty"`
	Thread          []store.MessageView `json:"thread,omitempty"`
}

func (s *Server) enrichInboxItems(items []store.InboxItem) []enrichedInboxItem {
	if len(items) == 0 {
		return []enrichedInboxItem{}
	}
	agentByID := map[string]store.Agent{}
	agentBySlug := map[string]store.Agent{}
	if agents, err := s.store.ListAgents(""); err == nil {
		for _, a := range agents {
			agentByID[a.ID] = a
			if sl := store.AgentSlug(a.CanonicalName); sl != "" {
				if _, exists := agentBySlug[sl]; !exists {
					agentBySlug[sl] = a
				}
			}
		}
	}
	out := make([]enrichedInboxItem, 0, len(items))
	for _, it := range items {
		ag, hasAg := agentByID[it.AgentID]
		row := enrichedInboxItem{
			InboxItem:      it,
			AgentName:      ag.CanonicalName,
			AgentAvatarURL: ag.AvatarURL,
			AgentHeld:      hasAg && isHeldOrPeerlinkOnly(ag),
		}
		if meta, ok := parsePeerlinkMirrorMeta(it.PayloadJSON); ok {
			row.ViaPeerlink = true
			if row.AgentName == "" {
				row.AgentName = meta.PeerlinkWho
			}
			if _, released := s.findReleasedCrewbellAgent(it, row.AgentName); !released && row.AgentName != "" && !isRunningInPeerlink(store.Agent{CanonicalName: row.AgentName}) {
				row.PeerlinkOffline = true
			}
		}
		if row.AgentAvatarURL == "" && row.AgentName != "" {
			if bySlug, ok := agentBySlug[store.AgentSlug(row.AgentName)]; ok && bySlug.AvatarURL != "" {
				row.AgentAvatarURL = bySlug.AvatarURL
			}
		}
		if it.Kind == "schedule_approval" && it.RefID != "" {
			row.PeerlinkActive = isActiveInPeerlinkSchedules(it.RefID)
		}
		if msgs, err := s.store.ListMessagesByReplyTo(it.ID, 20); err == nil && len(msgs) > 0 {
			for i := range msgs {
				if msgs[i].FromAgentID == "user" || msgs[i].FromName == "user" {
					msgs[i].Text = stripInboxAskWrapper(msgs[i].Text)
				}
			}
			row.Thread = msgs
		}
		out = append(out, row)
	}
	return out
}
