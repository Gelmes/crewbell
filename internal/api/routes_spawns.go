package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/ondemand"
	"github.com/crewbell/crewbell/internal/store"
)

type spawnPayload struct {
	Dir      string `json:"dir"`
	Purpose  string `json:"purpose"`
	Space    string `json:"space"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	CLIKind  string `json:"cli_kind"`
	ResumeID string `json:"resume_id,omitempty"`
	Worker   bool   `json:"worker"`
	By       string `json:"by"`
}

func (s *Server) routesSpawns() {
	s.mux.HandleFunc("POST /v1/spawns", s.handleRequestSpawn)
	s.mux.HandleFunc("POST /v1/agents/{id}/relaunch", s.handleRelaunchAgent)
}

func (s *Server) setTerminal(agentID, ref string) {
	s.termMu.Lock()
	if ref == "" {
		delete(s.terminals, agentID)
	} else {
		s.terminals[agentID] = ref
	}
	s.termMu.Unlock()
}

func (s *Server) getTerminal(agentID string) string {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	return s.terminals[agentID]
}

// SetLauncher installs the pluggable launcher backend (e.g. HerdrBackend or RecordBackend).
func (s *Server) SetLauncher(b launcher.Backend, baseURL string) {
	s.launcher = b
	s.baseURL = baseURL
	if waker, ok := b.(launcher.Waker); ok {
		s.broker.OnDeliver(func(agentID string, msg delivery.Message) {
			ref := s.getTerminal(agentID)
			if ref == "" {
				// Wake-on-message for sleeping registered agents (respects max_live_agents cap + FIFO queue).
				if a, err := s.store.GetAgent(agentID); err == nil && a.RetiredAt == 0 && a.Status != "online" {
					if a.RunStyle == "workday" || a.RunStyle == "wake-on-message" || a.RunStyle == "one-shot" {
						ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
						_, _ = s.StartAgent(ctx, agentID, false, false)
						cancel()
					}
				}
				return
			}
			from := msg.FromName
			if from == "" {
				from = msg.FromAgentID
			}
			framed := fmt.Sprintf("[Crewbell] %s · cb:%s\n%s", from, msg.ID, msg.Text)
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			if err := waker.Send(ctx, ref, framed); err != nil {
				s.log.Info("wake.error", "agent", agentID, "terminal", ref, "err", err.Error())
			}
		})
	}
}

// handleRequestSpawn queues a spawn approval in the owner's Inbox. Nothing starts without owner approval.
func (s *Server) handleRequestSpawn(w http.ResponseWriter, r *http.Request) {
	var by string
	if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		l, ok := s.authLaunch(w, r)
		if !ok {
			return
		}
		by = l.AgentID
	} else if s.auth.IsOwner(r) {
		by = "user"
	} else {
		writeErr(w, http.StatusUnauthorized, "launch token or owner auth required")
		return
	}

	var req spawnPayload
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Dir) == "" || strings.TrimSpace(req.Purpose) == "" {
		writeErr(w, http.StatusBadRequest, "dir and purpose are required")
		return
	}
	if req.Space == "" {
		req.Space = "default"
	}
	if req.CLIKind == "" {
		req.CLIKind = "claude"
	}
	if req.Name == "" {
		req.Name = "agent"
	}
	req.By = by
	raw, _ := json.Marshal(req)

	it, err := s.store.CreateInboxItem(r.Context(), store.InboxItem{
		Kind:        "spawn",
		AgentID:     by,
		Space:       req.Space,
		Title:       fmt.Sprintf("Start %s (%s) in %s", req.Name, req.CLIKind, req.Dir),
		Body:        req.Purpose,
		PayloadJSON: string(raw),
		Options:     []string{"Approve & Launch", "Deny"},
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("spawn.request", "item", it.ID, "by", by, "name", req.Name, "cli", req.CLIKind, "dir", req.Dir)
	writeJSON(w, http.StatusCreated, map[string]any{"id": it.ID, "status": "pending_approval"})
}

// maybeLaunchApprovedSpawn is called after an owner resolves a "spawn" Inbox item.
func (s *Server) maybeLaunchApprovedSpawn(ctx context.Context, item store.InboxItem) (map[string]any, error) {
	if item.Kind != "spawn" {
		return nil, nil
	}
	res := strings.ToLower(strings.TrimSpace(item.Resolution))
	if !strings.HasPrefix(res, "approve") {
		return map[string]any{"spawn_status": "denied"}, nil
	}
	var p spawnPayload
	if err := json.Unmarshal([]byte(item.PayloadJSON), &p); err != nil {
		return nil, fmt.Errorf("decode spawn payload: %w", err)
	}
	agent, err := s.store.CreateAgent(ctx, store.Agent{
		CanonicalName:  p.Name,
		Space:          p.Space,
		Cwd:            p.Dir,
		Role:           p.Role,
		Summary:        p.Purpose,
		CLIKind:        p.CLIKind,
		IsWorker:       p.Worker,
		HiredBy:        p.By,
		LastSessionDay: ondemand.WorkdayKey(time.Now(), s.dayEndCutoff()),
		LastActivityAt: time.Now().Unix(),
	})
	if err != nil {
		return nil, err
	}
	launch, err := s.identity.MintLaunch(ctx, agent.ID, "spawn")
	if err != nil {
		return nil, err
	}
	if s.launcher == nil || !s.launcher.Available() {
		return map[string]any{
			"spawn_status": "approved_no_launcher",
			"agent_id":     agent.ID,
			"generation":   launch.Generation,
		}, nil
	}
	exe, _ := os.Executable()
	handle, err := s.launcher.Launch(ctx, launcher.Spec{
		SpawnID:    item.ID,
		AgentID:    agent.ID,
		Name:       agent.CanonicalName,
		Space:      agent.Space,
		Dir:        agent.Cwd,
		CLIKind:    agent.CLIKind,
		Token:      launch.Token,
		BaseURL:    s.baseURL,
		CrewbellEx: exe,
		ResumeID:   p.ResumeID,
	})
	if err != nil {
		return nil, err
	}
	s.setTerminal(agent.ID, handle.TerminalRef)
	s.log.Info("spawn.launched", "item", item.ID, "agent", agent.ID, "backend", handle.Backend, "terminal", handle.TerminalRef)
	return map[string]any{
		"spawn_status": "launched",
		"agent_id":     agent.ID,
		"generation":   launch.Generation,
		"handle":       handle,
	}, nil
}

// handleRelaunchAgent mints generation+1 for an existing agent (fencing any previous generation)
// and launches a fresh terminal with the same agent_id and canonical_name.
func (s *Server) handleRelaunchAgent(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	agent, err := s.store.GetAgent(id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	launch, err := s.identity.MintLaunch(r.Context(), agent.ID, "restart")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.launcher == nil || !s.launcher.Available() {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":     "minted_no_launcher",
			"agent_id":   agent.ID,
			"generation": launch.Generation,
		})
		return
	}
	exe, _ := os.Executable()
	handle, err := s.launcher.Launch(r.Context(), launcher.Spec{
		AgentID:    agent.ID,
		Name:       agent.CanonicalName,
		Space:      agent.Space,
		Dir:        agent.Cwd,
		CLIKind:    agent.CLIKind,
		Token:      launch.Token,
		BaseURL:    s.baseURL,
		CrewbellEx: exe,
	})
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	s.setTerminal(agent.ID, handle.TerminalRef)
	s.log.Info("agent.relaunch", "agent", agent.ID, "gen", launch.Generation, "terminal", handle.TerminalRef)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "relaunched",
		"agent_id":   agent.ID,
		"name":       agent.CanonicalName,
		"generation": launch.Generation,
		"handle":     handle,
	})
}
