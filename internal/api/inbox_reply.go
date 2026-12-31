package api

import (
	"fmt"
	"strings"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/store"
)

type inboxReplyTarget struct {
	Agent            store.Agent
	UsedLeadFallback bool
}

// isInboxNonAnswerButton reports whether rawRes is a plain dismiss, one of the card's
// own predefined option buttons (on non-question cards), or canonical approval verbs.
func isInboxNonAnswerButton(item store.InboxItem, rawRes string) bool {
	r := strings.TrimSpace(rawRes)
	if r == "" || isDismissResolution(r) {
		return true
	}
	if item.Kind == "question" {
		return false
	}
	for _, opt := range item.Options {
		if strings.EqualFold(strings.TrimSpace(opt), r) {
			return true
		}
	}
	switch strings.ToLower(r) {
	case "approved", "denied":
		return true
	}
	return false
}

// shouldDeliverInboxReply decides whether resolving item with (rawRes, rawNote, typedFlag)
// should send a message waking an agent.
//   - Plain dismiss (with no note and typedFlag==false) sends nothing.
//   - Predefined non-answer buttons on non-question cards (with no note and typedFlag==false) send nothing.
//   - Typed replies (typedFlag==true, non-empty rawNote, or freeform text on any card) deliver.
//   - Question card answers (button or typed, other than plain dismiss) deliver when an agent is behind the card.
func shouldDeliverInboxReply(item store.InboxItem, rawRes, rawNote string, typedFlag bool, hasMirrorFallback bool) bool {
	res := strings.TrimSpace(rawRes)
	note := strings.TrimSpace(rawNote)
	if isDismissResolution(res) && note == "" && !typedFlag {
		return false
	}
	if typedFlag || note != "" {
		return res != "" || note != ""
	}
	hasAgent := hasInboxAgent(item, hasMirrorFallback)
	if item.Kind == "question" {
		return hasAgent && res != ""
	}
	if !hasAgent {
		return false
	}
	return !isInboxNonAnswerButton(item, res)
}

func hasInboxAgent(item store.InboxItem, hasMirrorFallback bool) bool {
	if hasMirrorFallback {
		return true
	}
	id := strings.TrimSpace(item.AgentID)
	return id != "" && id != "user"
}

// isButtonWithNoteOnAgentlessCard reports whether the owner pressed a non-answer button
// AND attached a note when no active agent or space lead exists to receive the note
// (e.g. push_key_approval with device ID "d1", webauthn_approval, or workflow_gate with
// "workflow:w1"). In that case the pressed button must still execute and keep the note.
func isButtonWithNoteOnAgentlessCard(item store.InboxItem, rawRes, rawNote string, _ bool) bool {
	return strings.TrimSpace(rawRes) != "" &&
		strings.TrimSpace(rawNote) != "" &&
		isInboxNonAnswerButton(item, rawRes)
}

func (s *Server) findActiveSpaceLead(spaceName string) (store.Agent, bool) {
	spaces, err := s.store.ListSpaces()
	if err != nil {
		return store.Agent{}, false
	}
	wantSpace := strings.TrimSpace(spaceName)
	if wantSpace == "" {
		wantSpace = "default"
	}
	leadRef := ""
	for _, sp := range spaces {
		if strings.EqualFold(strings.TrimSpace(sp.Name), wantSpace) && strings.TrimSpace(sp.LeadAgent) != "" {
			leadRef = strings.TrimSpace(sp.LeadAgent)
			break
		}
	}
	if leadRef == "" {
		return store.Agent{}, false
	}
	if ag, err := s.store.GetAgent(leadRef); err == nil && ag.RetiredAt == 0 {
		return ag, true
	}
	agents, err := s.store.ListAgents("")
	if err != nil {
		return store.Agent{}, false
	}
	for _, a := range agents {
		if a.RetiredAt != 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(a.CanonicalName), leadRef) ||
			strings.EqualFold(store.AgentSlug(a.CanonicalName), store.AgentSlug(leadRef)) {
			return a, true
		}
	}
	return store.Agent{}, false
}

// resolveInboxReplyTarget finds the active agent that should receive an owner reply
// for item. If the card's agent is missing, retired, or unset, it falls back to the
// space lead so typed replies are never silently dropped.
func (s *Server) resolveInboxReplyTarget(item store.InboxItem, mirrorFallbackMeta *peerlinkMirrorMeta) (inboxReplyTarget, error) {
	if mirrorFallbackMeta != nil {
		if agents, err := s.store.ListAgents(""); err == nil {
			target, reason := resolvePeerlinkWhoToAgent(mirrorFallbackMeta.PeerlinkWho, item.AgentID, agents, s.loadPeerlinkWhoAliases())
			if reason == "" && target.ID != "" && target.RetiredAt == 0 && !strings.EqualFold(target.Status, "held") {
				return inboxReplyTarget{Agent: target}, nil
			}
		}
	}
	if id := strings.TrimSpace(item.AgentID); id != "" && id != "user" {
		if ag, err := s.store.GetAgent(id); err == nil && ag.RetiredAt == 0 {
			return inboxReplyTarget{Agent: ag}, nil
		}
	}
	if lead, ok := s.findActiveSpaceLead(item.Space); ok {
		return inboxReplyTarget{Agent: lead, UsedLeadFallback: true}, nil
	}
	return inboxReplyTarget{}, fmt.Errorf("no active agent or space lead available to receive reply for %s", item.ID)
}

func formatInboxReplyText(item store.InboxItem, resolution string, usedLeadFallback bool) string {
	title := strings.TrimSpace(item.Title)
	suffix := ""
	if usedLeadFallback {
		suffix = ", routed to space lead"
	}
	if title != "" {
		return fmt.Sprintf("Owner answered %q (%s%s): %s", title, item.ID, suffix, resolution)
	}
	return fmt.Sprintf("Owner answered (%s%s): %s", item.ID, suffix, resolution)
}

func inboxMessageReplyTo(refID string) string {
	ref := strings.TrimSpace(refID)
	if len(ref) > 1 && ref[0] == 'm' {
		for i := 1; i < len(ref); i++ {
			if ref[i] < '0' || ref[i] > '9' {
				return ""
			}
		}
		return ref
	}
	return ""
}

func buildInboxReplyMessage(item store.InboxItem, resolution string, target inboxReplyTarget) delivery.Message {
	return delivery.Message{
		FromAgentID: "user",
		FromName:    "user",
		ToKind:      "agent",
		ToRef:       target.Agent.ID,
		Kind:        "message",
		ReplyTo:     inboxMessageReplyTo(item.RefID),
		Text:        formatInboxReplyText(item, resolution, target.UsedLeadFallback),
		Wake:        true,
	}
}

func buildInboxDefaultAppliedMessage(item store.InboxItem, defaultVal string, target inboxReplyTarget) delivery.Message {
	title := strings.TrimSpace(item.Title)
	suffix := ""
	if target.UsedLeadFallback {
		suffix = ", routed to space lead"
	}
	text := fmt.Sprintf("No answer in time, so your default applies: %s (%s%s)", defaultVal, item.ID, suffix)
	if title != "" {
		text = fmt.Sprintf("No answer in time, so your default applies: %s (re: %q, %s%s)", defaultVal, title, item.ID, suffix)
	}
	return delivery.Message{
		FromAgentID: "system",
		FromName:    "Crewbell",
		ToKind:      "agent",
		ToRef:       target.Agent.ID,
		Kind:        "message",
		ReplyTo:     inboxMessageReplyTo(item.RefID),
		Text:        text,
		Wake:        true,
	}
}

func inboxReplyDisplayTarget(target inboxReplyTarget) (sentTo string, sentNote string) {
	name := strings.TrimSpace(target.Agent.CanonicalName)
	if name == "" {
		name = target.Agent.ID
	}
	if strings.EqualFold(strings.TrimSpace(target.Agent.RunStyle), "scheduled") &&
		!strings.EqualFold(strings.TrimSpace(target.Agent.Status), "online") {
		return name, fmt.Sprintf("Queued for %s (next scheduled run)", name)
	}
	return name, ""
}
