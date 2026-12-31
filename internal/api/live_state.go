package api

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

type agentLiveEntry struct {
	State      string // "working" | "waiting" | "idle" | "sleeping"
	Since      int64  // unix timestamp when State began
	LastPrompt string // redacted 1-line snippet of the current turn's request
}

var framedHeaderLineRe = regexp.MustCompile(`^\[Crewbell\]\s+[^\n]*\bcb:m\d+\b[^\n]*\n?`)
var taskPrefixRe = regexp.MustCompile(`^\[Task\s+t\d+\]\s*`)

func cleanActivityLine(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	// Strip Crewbell message framing header if present so the real request text leads.
	s = framedHeaderLineRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	// Skip generic internal nudge lines that carry no task context.
	if strings.HasPrefix(s, "Please handle Crewbell message") {
		return ""
	}
	// Take the first non-empty line, redact secrets, and cap length.
	first := ""
	for _, ln := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			first = t
			break
		}
	}
	first = taskPrefixRe.ReplaceAllString(first, "")
	first = strings.Join(strings.Fields(first), " ")
	if first == "" {
		return ""
	}
	first = redactScreenSecrets(first)
	return truncateRunes(first, 120)
}

func (s *Server) liveNow() time.Time {
	if s.liveNowFn != nil {
		return s.liveNowFn()
	}
	return time.Now()
}

func (s *Server) routesLiveState() {
	s.mux.HandleFunc("POST /v1/agents/activity", s.handleAgentActivity)
}

// handleAgentActivity receives lightweight lifecycle state signals from Claude Code
// and Antigravity hooks (UserPromptSubmit/PreInvocation -> working + prompt snippet,
// Stop -> idle, PermissionRequest -> waiting).
func (s *Server) handleAgentActivity(w http.ResponseWriter, r *http.Request) {
	l, ok := s.authLaunch(w, r)
	if !ok {
		return
	}
	if s.isAgentStopping(l.AgentID) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": "stopping"})
		return
	}
	var body struct {
		State  string `json:"state"`  // working | idle | waiting
		Prompt string `json:"prompt"` // optional prompt text for "doing now" line
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	st := strings.ToLower(strings.TrimSpace(body.State))
	switch st {
	case "working", "idle", "waiting":
	default:
		writeErr(w, http.StatusBadRequest, "state must be working, idle, or waiting")
		return
	}
	s.setAgentLiveState(r.Context(), l.AgentID, st, body.Prompt, st == "working" && strings.TrimSpace(body.Prompt) != "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": st})
}

// setAgentLiveState updates the in-memory live state, syncs agents.busy in SQLite when
// busy changes, and publishes an SSE "update" event to connected web UI & phone clients.
// If replacePrompt is true, the stored turn prompt snippet is replaced (or cleared if empty).
func (s *Server) setAgentLiveState(ctx context.Context, agentID, state, rawPrompt string, replacePrompt bool) {
	if agentID == "" {
		return
	}
	now := s.liveNow().Unix()
	cleaned := ""
	if replacePrompt {
		cleaned = cleanActivityLine(rawPrompt)
	}

	s.liveMu.Lock()
	cur := s.liveState[agentID]
	changed := false
	if cur == nil {
		cur = &agentLiveEntry{State: state, Since: now}
		s.liveState[agentID] = cur
		if state == "working" || state == "waiting" {
			changed = true
		}
	}
	if cur.State != state {
		cur.State = state
		cur.Since = now
		changed = true
	}
	if state == "sleeping" {
		if cur.LastPrompt != "" {
			cur.LastPrompt = ""
			changed = true
		}
	} else if replacePrompt {
		if cur.LastPrompt != cleaned {
			cur.LastPrompt = cleaned
			changed = true
		}
	}
	since := cur.Since
	prompt := cur.LastPrompt
	s.liveMu.Unlock()

	isBusy := state == "working" || state == "waiting"
	if s.store != nil {
		if ag, err := s.store.GetAgent(agentID); err == nil && ag.Busy != isBusy {
			if ctx == nil {
				ctx = context.Background()
			}
			_, _ = s.store.UpdateAgentFields(ctx, agentID, func(a *store.Agent) {
				a.Busy = isBusy
			})
			changed = true
		}
	}

	if changed && s.clientBus != nil {
		activity := s.resolveCurrentActivity(agentID, state, prompt)
		s.clientBus.Publish("update", agentID, map[string]any{
			"id":               agentID,
			"agent_id":         agentID,
			"state":            state,
			"live_state":       state,
			"busy":             isBusy,
			"busy_since":       since,
			"needs_answer":     state == "waiting",
			"current_activity": activity,
		})
	}
}

// resolveCurrentActivity returns a fresh 1-line description of what agentID is doing now:
// active in_progress task title (preferred) or the start of the current turn's request,
// secrets filtered. Returns "" for sleeping/offline agents or when nothing fresh exists.
func (s *Server) resolveCurrentActivity(agentID, liveState, lastPrompt string) string {
	if liveState == "sleeping" || liveState == "" {
		return ""
	}
	if s.store != nil {
		if tasks, err := s.store.ListTasks(""); err == nil {
			var best store.Task
			for _, t := range tasks {
				if t.OwnerAgentID == agentID && t.Status == "in_progress" {
					if best.ID == "" || t.UpdatedAt > best.UpdatedAt {
						best = t
					}
				}
			}
			if best.ID != "" {
				if line := cleanActivityLine(best.Title); line != "" {
					return line
				}
			}
		}
	}
	if liveState == "working" || liveState == "waiting" {
		return lastPrompt
	}
	return ""
}

// enrichAgentLiveState populates LiveState, Busy, BusySince, and CurrentActivity on a.
func (s *Server) enrichAgentLiveState(a *store.Agent) {
	if a == nil {
		return
	}
	s.liveMu.Lock()
	entry := s.liveState[a.ID]
	var st, prompt string
	var since int64
	if entry != nil {
		st = entry.State
		since = entry.Since
		prompt = entry.LastPrompt
	}
	s.liveMu.Unlock()

	if a.Status == "sleeping" || a.Status == "offline" || a.Status == "held" || a.RetiredAt != 0 {
		a.LiveState = "sleeping"
		a.Busy = false
		a.BusySince = since
		a.CurrentActivity = ""
		return
	}

	if st == "" || st == "sleeping" {
		// Agent is online (e.g. just after hub restart before first hook/sync): default to idle.
		st = "idle"
		if since == 0 {
			since = a.LastActivityAt
			if since == 0 {
				since = a.LastSeenAt
			}
		}
	}
	a.LiveState = st
	a.Busy = st == "working" || st == "waiting"
	a.BusySince = since
	a.CurrentActivity = s.resolveCurrentActivity(a.ID, st, prompt)
}

func (s *Server) enrichAgentsLiveState(list []store.Agent) {
	for i := range list {
		s.enrichAgentLiveState(&list[i])
	}
}

// SyncAgentLiveStates reconciles each agent's live state against its real terminal
// status via launcher.Controller.Inspect, preventing missed Stop hooks from leaving
// an agent "working" forever and catching killed/exited terminals cleanly.
func (s *Server) SyncAgentLiveStates(ctx context.Context) {
	if s.store == nil {
		return
	}
	ctrl, hasCtrl := s.launcher.(launcher.Controller)
	if !hasCtrl {
		return
	}
	agents, err := s.store.ListAgents("")
	if err != nil {
		return
	}
	for _, ag := range agents {
		if ag.RetiredAt != 0 || ag.Status == "held" {
			continue
		}
		if s.isAgentStopping(ag.ID) {
			continue
		}
		ref := s.getTerminal(ag.ID)
		if ref == "" {
			if ag.Status == "sleeping" || ag.Status == "offline" {
				s.setAgentLiveState(ctx, ag.ID, "sleeping", "", true)
			}
			continue
		}
		iCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		info, iErr := ctrl.Inspect(iCtx, ref)
		cancel()
		if iErr != nil {
			if errors.Is(iErr, launcher.ErrTerminalNotFound) {
				// Killed/removed terminal: clear terminal_ref and mark offline/sleeping.
				s.setTerminal(ag.ID, "")
				_, _ = s.store.UpdateAgentFields(ctx, ag.ID, func(a *store.Agent) {
					if a.Status == "online" || a.Status == "stuck" {
						a.Status = "offline"
					}
					a.Busy = false
				})
				s.setAgentLiveState(ctx, ag.ID, "sleeping", "", true)
			}
			continue
		}
		stateLow := strings.ToLower(strings.TrimSpace(info.State))
		if stateLow == "exited" || stateLow == "killed" || stateLow == "dead" {
			s.setTerminal(ag.ID, "")
			_, _ = s.store.UpdateAgentFields(ctx, ag.ID, func(a *store.Agent) {
				if a.Status == "online" || a.Status == "stuck" {
					a.Status = "offline"
				}
				a.Busy = false
			})
			s.setAgentLiveState(ctx, ag.ID, "sleeping", "", true)
			continue
		}

		switch strings.ToLower(strings.TrimSpace(info.Status)) {
		case "blocked":
			s.setAgentLiveState(ctx, ag.ID, "waiting", "", false)
		case "working":
			s.setAgentLiveState(ctx, ag.ID, "working", "", false)
		case "idle", "done":
			s.setAgentLiveState(ctx, ag.ID, "idle", "", false)
		}
	}
}
