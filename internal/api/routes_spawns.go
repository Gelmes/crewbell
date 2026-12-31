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
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = s.store.UpdateAgentFields(ctx, agentID, func(a *store.Agent) {
		a.TerminalRef = ref
	})
}

// clearEndedTerminalIfMatch atomically clears agentID's terminal_ref and marks it
// offline/not-busy ONLY if its current terminal ref still equals expectedRef.
func (s *Server) clearEndedTerminalIfMatch(ctx context.Context, agentID, expectedRef string) bool {
	s.termMu.Lock()
	if s.terminals[agentID] != expectedRef {
		s.termMu.Unlock()
		return false
	}
	delete(s.terminals, agentID)
	s.termMu.Unlock()
	_, _ = s.store.UpdateAgentFields(ctx, agentID, func(a *store.Agent) {
		if a.TerminalRef == expectedRef || a.TerminalRef == "" {
			a.TerminalRef = ""
			if a.Status == "online" || a.Status == "stuck" {
				a.Status = "offline"
			}
			a.Busy = false
		}
	})
	return true
}

func (s *Server) getTerminal(agentID string) string {
	s.termMu.Lock()
	ref := s.terminals[agentID]
	s.termMu.Unlock()
	if ref != "" {
		return ref
	}
	if a, err := s.store.GetAgent(agentID); err == nil && a.TerminalRef != "" {
		s.termMu.Lock()
		s.terminals[agentID] = a.TerminalRef
		s.termMu.Unlock()
		return a.TerminalRef
	}
	return ""
}

func normalizeConversationID(id string) string {
	return strings.TrimPrefix(strings.TrimSpace(id), "agy-")
}

// checkConversationAvailable refuses to run the same conversation in two live sessions simultaneously.
func (s *Server) checkConversationAvailable(ctx context.Context, convID, excludeAgentID string) error {
	norm := normalizeConversationID(convID)
	if norm == "" {
		return nil
	}
	agents, err := s.store.ListAgents("")
	if err != nil {
		return nil
	}
	for _, a := range agents {
		if a.RetiredAt != 0 || a.ID == excludeAgentID || (a.Status != "online" && a.Status != "stuck") {
			continue
		}
		if normalizeConversationID(a.LastConversationID) != norm {
			continue
		}
		// If we have a terminal controller and a persisted terminal ref, verify the terminal isn't already dead.
		if a.TerminalRef != "" {
			if ctrl, ok := s.launcher.(launcher.Controller); ok {
				cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
				info, ierr := ctrl.Inspect(cctx, a.TerminalRef)
				cancel()
				if errors.Is(ierr, launcher.ErrTerminalNotFound) || (ierr == nil && info.State != "" && info.State != "live") {
					continue
				}
			}
		}
		return fmt.Errorf("conversation %s is already active in live agent %s (%s)", norm, a.CanonicalName, a.ID)
	}
	return nil
}

// SetLauncher installs the pluggable launcher backend (e.g. HerdrBackend or RecordBackend).
func (s *Server) SetLauncher(b launcher.Backend, baseURL string) {
	s.launcher = b
	s.baseURL = baseURL
	s.broker.OnDeliver(func(agentID string, msg delivery.Message) {
		s.deliverOrRecover(agentID, msg)
	})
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
	if err := s.checkConversationAvailable(r.Context(), req.ResumeID, ""); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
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
	if err := s.checkConversationAvailable(ctx, p.ResumeID, ""); err != nil {
		return nil, err
	}
	if err := s.peerlinkRunningError(store.Agent{
		CanonicalName:      p.Name,
		LastConversationID: normalizeConversationID(p.ResumeID),
	}); err != nil {
		return nil, err
	}
	agent, err := s.store.CreateAgent(ctx, store.Agent{
		CanonicalName:      p.Name,
		Space:              p.Space,
		Cwd:                p.Dir,
		Role:               p.Role,
		Summary:            p.Purpose,
		CLIKind:            p.CLIKind,
		IsWorker:           p.Worker,
		HiredBy:            p.By,
		LastConversationID: normalizeConversationID(p.ResumeID),
		LastSessionDay:     ondemand.WorkdayKey(time.Now(), s.dayEndCutoff()),
		LastActivityAt:     time.Now().Unix(),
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
		SpawnID:        item.ID,
		AgentID:        agent.ID,
		Name:           agent.CanonicalName,
		Space:          agent.Space,
		Dir:            agent.Cwd,
		CLIKind:        agent.CLIKind,
		Token:          launch.Token,
		BaseURL:        s.baseURL,
		CrewbellEx:     exe,
		ResumeID:       p.ResumeID,
		Model:          agent.Model,
		Effort:         agent.Effort,
		PermissionMode: agent.PermissionMode,
	})
	if err != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = s.identity.Retire(cleanupCtx, agent.ID)
		cleanupCancel()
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
	if err := s.peerlinkRunningError(agent); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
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
		AgentID:        agent.ID,
		Name:           agent.CanonicalName,
		Space:          agent.Space,
		Dir:            agent.Cwd,
		CLIKind:        agent.CLIKind,
		Token:          launch.Token,
		BaseURL:        s.baseURL,
		CrewbellEx:     exe,
		Model:          agent.Model,
		Effort:         agent.Effort,
		PermissionMode: agent.PermissionMode,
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
