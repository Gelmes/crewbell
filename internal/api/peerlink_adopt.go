package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/store"
)

// AdoptPeerlinkEntry describes one mirrored Inbox card adopted into a native Crewbell card.
type AdoptPeerlinkEntry struct {
	ID          string `json:"id"`
	AgentID     string `json:"agent_id"`
	AgentName   string `json:"agent_name"`
	PeerlinkID  string `json:"peerlink_id"`
	PeerlinkWho string `json:"peerlink_who"`
	Title       string `json:"title"`
}

// AdoptPeerlinkUnmatched describes a mirrored Inbox card that could not be unambiguously matched.
type AdoptPeerlinkUnmatched struct {
	ID          string `json:"id"`
	PeerlinkID  string `json:"peerlink_id"`
	PeerlinkWho string `json:"peerlink_who"`
	Title       string `json:"title"`
	Reason      string `json:"reason"`
}

// AdoptPeerlinkReport summarizes a dry-run or live adoption of mirrored peerlink Inbox cards.
type AdoptPeerlinkReport struct {
	DryRun    bool                     `json:"dry_run"`
	Adopted   []AdoptPeerlinkEntry     `json:"adopted"`
	Unmatched []AdoptPeerlinkUnmatched `json:"unmatched"`
	Skipped   int                      `json:"skipped"`
}

// SetPeerlinkProbeForTest overrides the live TCP reachability check to :7899 in unit tests.
func (s *Server) SetPeerlinkProbeForTest(fn func() bool) {
	s.mirrorMu.Lock()
	s.peerlinkProbeFn = fn
	s.mirrorMu.Unlock()
}

// isPeerlinkReachable checks whether the configured peerlink daemon URL (default 127.0.0.1:7899)
// answers a short loopback TCP dial without ever writing to ~/.peerlink.
func (s *Server) isPeerlinkReachable() bool {
	s.mirrorMu.Lock()
	fn := s.peerlinkProbeFn
	s.mirrorMu.Unlock()
	if fn != nil {
		return fn()
	}
	u, err := url.Parse(s.peerlinkMirrorURL())
	if err != nil || u.Host == "" {
		return false
	}
	hostPort := u.Host
	if _, _, splitErr := net.SplitHostPort(hostPort); splitErr != nil {
		if u.Scheme == "https" {
			hostPort = net.JoinHostPort(hostPort, "443")
		} else {
			hostPort = net.JoinHostPort(hostPort, "80")
		}
	}
	conn, err := net.DialTimeout("tcp", hostPort, 250*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// isPeerlinkRetired returns true when peerlink_mirror_enabled is false AND :7899 does not answer.
// In that state, guards reading ~/.peerlink (release, Ask, schedule enable) treat peerlink as retired
// and do not block on stale ~/.peerlink/running.json or schedules.json.
func (s *Server) isPeerlinkRetired() bool {
	if s.peerlinkMirrorEnabled() {
		return false
	}
	return !s.isPeerlinkReachable()
}

type peerlinkWhoAlias struct {
	PreferID   string `json:"prefer_id"`
	PreferName string `json:"prefer_name"`
}

// loadPeerlinkWhoAliases loads optional local alias mappings from the "peerlink_who_aliases"
// config key (JSON map of lowercase alias -> {"prefer_id":"aN","prefer_name":"Agent Name"}).
func (s *Server) loadPeerlinkWhoAliases() map[string]peerlinkWhoAlias {
	raw := s.store.GetConfig("peerlink_who_aliases", "")
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var parsed map[string]peerlinkWhoAlias
	if json.Unmarshal([]byte(raw), &parsed) != nil {
		return nil
	}
	out := make(map[string]peerlinkWhoAlias, len(parsed))
	for k, v := range parsed {
		if kLow := strings.ToLower(strings.TrimSpace(k)); kLow != "" {
			out[kLow] = v
		}
	}
	return out
}

func resolvePeerlinkWhoToAgent(who, existingAgentID string, agents []store.Agent, aliases map[string]peerlinkWhoAlias) (store.Agent, string) {
	active := make([]store.Agent, 0, len(agents))
	byID := make(map[string]store.Agent, len(agents))
	for _, a := range agents {
		if a.RetiredAt != 0 {
			continue
		}
		active = append(active, a)
		byID[a.ID] = a
	}

	whoTrim := strings.TrimSpace(who)
	whoLow := strings.ToLower(whoTrim)

	// 1. Optional local alias table from config ("peerlink_who_aliases").
	if alias, ok := aliases[whoLow]; ok {
		if ag, exists := byID[alias.PreferID]; exists {
			return ag, ""
		}
		var nameMatches []store.Agent
		for _, a := range active {
			if strings.EqualFold(a.CanonicalName, alias.PreferName) {
				nameMatches = append(nameMatches, a)
			}
		}
		if len(nameMatches) == 1 {
			return nameMatches[0], ""
		}
	}

	// 2. Exact CanonicalName or AgentSlug match on non-retired Crewbell agents.
	if whoTrim != "" {
		wantSlug := store.AgentSlug(whoTrim)
		var exact []store.Agent
		for _, a := range active {
			if strings.EqualFold(strings.TrimSpace(a.CanonicalName), whoTrim) ||
				(wantSlug != "" && store.AgentSlug(a.CanonicalName) == wantSlug) {
				exact = append(exact, a)
			}
		}
		if len(exact) == 1 {
			return exact[0], ""
		}
		if len(exact) > 1 {
			// If multiple records exist (e.g. an old held copy + a released one), prefer the unique non-held agent.
			var released []store.Agent
			for _, a := range exact {
				if !strings.EqualFold(a.Status, "held") {
					released = append(released, a)
				}
			}
			if len(released) == 1 {
				return released[0], ""
			}
			return store.Agent{}, fmt.Sprintf("ambiguous match (%d agents match %q)", len(exact), whoTrim)
		}
	}

	// 3. Fallback to existingAgentID if it already points to a valid non-retired Crewbell agent.
	if id := strings.TrimSpace(existingAgentID); id != "" && id != "user" {
		if ag, exists := byID[id]; exists {
			return ag, ""
		}
	}

	if whoTrim == "" {
		return store.Agent{}, "missing peerlink_who and agent_id"
	}
	return store.Agent{}, fmt.Sprintf("no Crewbell agent matches %q", whoTrim)
}

// AdoptPeerlinkInbox converts open mirrored peerlink Inbox cards into native Crewbell cards
// by mapping agent_id and stripping "via":"peerlink" from payload_json, while preserving
// card IDs, options, defaults, timers, and bodies. Idempotent: adopting twice changes nothing.
func (s *Server) AdoptPeerlinkInbox(ctx context.Context, dryRun bool) (AdoptPeerlinkReport, error) {
	rep := AdoptPeerlinkReport{
		DryRun:    dryRun,
		Adopted:   []AdoptPeerlinkEntry{},
		Unmatched: []AdoptPeerlinkUnmatched{},
	}
	items, err := s.store.ListInbox("open")
	if err != nil {
		return rep, err
	}
	agents, err := s.store.ListAgents("")
	if err != nil {
		return rep, err
	}
	aliases := s.loadPeerlinkWhoAliases()
	for _, it := range items {
		meta, ok := parsePeerlinkMirrorMeta(it.PayloadJSON)
		if !ok {
			rep.Skipped++
			continue
		}
		target, reason := resolvePeerlinkWhoToAgent(meta.PeerlinkWho, it.AgentID, agents, aliases)
		if reason != "" {
			rep.Unmatched = append(rep.Unmatched, AdoptPeerlinkUnmatched{
				ID:          it.ID,
				PeerlinkID:  meta.PeerlinkID,
				PeerlinkWho: meta.PeerlinkWho,
				Title:       it.Title,
				Reason:      reason,
			})
			continue
		}
		adoptedPayload := map[string]any{
			"adopted_from_peerlink_id":   meta.PeerlinkID,
			"adopted_from_peerlink_kind": meta.PeerlinkKind,
			"adopted_from_peerlink_who":  meta.PeerlinkWho,
		}
		if len(meta.AskSentIDs) > 0 {
			adoptedPayload["ask_sent_ids"] = meta.AskSentIDs
		}
		if len(meta.SyncedReplyIDs) > 0 {
			adoptedPayload["synced_reply_ids"] = meta.SyncedReplyIDs
		}
		rawPayload, _ := json.Marshal(adoptedPayload)
		if !dryRun {
			if err := s.store.AdoptInboxItem(ctx, it.ID, target.ID, string(rawPayload)); err != nil {
				return rep, err
			}
		}
		rep.Adopted = append(rep.Adopted, AdoptPeerlinkEntry{
			ID:          it.ID,
			AgentID:     target.ID,
			AgentName:   target.CanonicalName,
			PeerlinkID:  meta.PeerlinkID,
			PeerlinkWho: meta.PeerlinkWho,
			Title:       it.Title,
		})
	}
	if !dryRun && len(rep.Adopted) > 0 && s.log != nil {
		s.log.Info("inbox.adopt_peerlink", "adopted", len(rep.Adopted), "unmatched", len(rep.Unmatched))
	}
	return rep, nil
}

func (s *Server) handleAdoptPeerlinkInbox(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		DryRun bool `json:"dry_run"`
	}
	_ = readJSON(r, &body)
	rep, err := s.AdoptPeerlinkInbox(r.Context(), body.DryRun)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// deliverLocalMirroredFallback delivers the owner's answer to a released Crewbell agent when
// peerlink_mirror_enabled is false and a mirrored card is resolved locally.
func (s *Server) deliverLocalMirroredFallback(ctx context.Context, resolved store.InboxItem, meta peerlinkMirrorMeta) {
	if isDismissResolution(resolved.Resolution) {
		return
	}
	agents, err := s.store.ListAgents("")
	if err != nil {
		return
	}
	target, reason := resolvePeerlinkWhoToAgent(meta.PeerlinkWho, resolved.AgentID, agents, s.loadPeerlinkWhoAliases())
	if reason != "" || target.ID == "" || strings.EqualFold(target.Status, "held") {
		return
	}
	_, _ = s.broker.Send(ctx, delivery.Message{
		FromAgentID: "user",
		FromName:    "user",
		ToKind:      "agent",
		ToRef:       target.ID,
		Kind:        "message",
		ReplyTo:     resolved.RefID,
		Text:        fmt.Sprintf("Owner answered (%s): %s", resolved.ID, resolved.Resolution),
		Wake:        true,
	})
}
