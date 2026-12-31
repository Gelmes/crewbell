package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/ondemand"
	"github.com/crewbell/crewbell/internal/store"
)

func (s *Server) routesOnDemand() {
	s.mux.HandleFunc("GET /v1/settings", s.handleGetSettings)
	s.mux.HandleFunc("PUT /v1/settings", s.handlePutSettings)
	s.mux.HandleFunc("PATCH /v1/agents/{id}", s.handlePatchAgent)
	s.mux.HandleFunc("POST /v1/agents/{id}/start", s.handleStartAgent)
	s.mux.HandleFunc("POST /v1/agents/{id}/sleep", s.handleSleepAgent)
	s.mux.HandleFunc("POST /v1/agents/{id}/release", s.handleReleaseAgent)
	s.mux.HandleFunc("POST /v1/agents/release-batch", s.handleReleaseBatch)
	s.mux.HandleFunc("GET /v1/agents/context-pack", s.handleAgentContextPack)
	s.mux.HandleFunc("GET /v1/agents/turn-context", s.handleAgentTurnContext)
	s.mux.HandleFunc("GET /v1/agents/{id}/context-pack", s.handleOwnerContextPack)
	s.mux.HandleFunc("POST /v1/agents/telemetry", s.handleAgentTelemetry)
	s.mux.HandleFunc("GET /v1/cost", s.handleCost)
	s.mux.HandleFunc("GET /v1/pipelines", s.handleListPipelines)
	s.mux.HandleFunc("POST /v1/pipelines", s.handleCreatePipeline)
	s.mux.HandleFunc("POST /v1/pipelines/{id}/run", s.handleRunPipeline)
	s.mux.HandleFunc("GET /v1/pipeline-runs", s.handleListPipelineRuns)
}

func (s *Server) dayEndCutoff() string {
	return s.store.GetConfig("day_end_cutoff", ondemand.DefaultDayEndCutoff)
}

func (s *Server) maxLiveAgents() int {
	raw := s.store.GetConfig("max_live_agents", strconv.Itoa(ondemand.DefaultMaxLiveAgents))
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return ondemand.DefaultMaxLiveAgents
	}
	return n
}

func (s *Server) countLiveAgents() int {
	agents, err := s.store.ListAgents("")
	if err != nil {
		return 0
	}
	n := 0
	for _, a := range agents {
		if a.Status == "online" || a.Status == "stuck" {
			n++
		}
	}
	return n
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, s.settingsPayload())
}

func (s *Server) settingsPayload() map[string]any {
	return map[string]any{
		"day_end_cutoff":            s.dayEndCutoff(),
		"max_live_agents":           s.maxLiveAgents(),
		"runtime_models":            ondemand.LoadRuntimeModels(s.store, s.homeDir),
		"pair_base_url":             s.configuredPairBaseURL(),
		"client_origins":            strings.TrimSpace(s.store.GetConfig("client_origins", "")),
		"webauthn_rp_id":            strings.TrimSpace(s.store.GetConfig("webauthn_rp_id", "")),
		"webauthn_origin":           strings.TrimSpace(s.store.GetConfig("webauthn_origin", "")),
		"vapid_subject":             s.configuredVAPIDSubject(),
		"app_dir":                   s.configuredAppDir(),
		"peerlink_mirror_enabled":   s.peerlinkMirrorEnabled(),
		"peerlink_mirror_url":       s.peerlinkMirrorURL(),
		"peerlink_mirror_token_set": s.peerlinkMirrorToken() != "",
		"file_denied_dirs":          strings.TrimSpace(s.store.GetConfig("file_denied_dirs", "")),
		"file_allowed_roots":        strings.TrimSpace(s.store.GetConfig("file_allowed_roots", "")),
	}
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		DayEndCutoff          *string                                 `json:"day_end_cutoff"`
		MaxLiveAgents         *int                                    `json:"max_live_agents"`
		RuntimeModels         map[string]ondemand.RuntimeModelCatalog `json:"runtime_models"`
		PairBaseURL           *string                                 `json:"pair_base_url"`
		ClientOrigins         *string                                 `json:"client_origins"`
		WebAuthnRPID          *string                                 `json:"webauthn_rp_id"`
		WebAuthnOrigin        *string                                 `json:"webauthn_origin"`
		VAPIDSubject          *string                                 `json:"vapid_subject"`
		AppDir                *string                                 `json:"app_dir"`
		PeerlinkMirrorEnabled *bool                                   `json:"peerlink_mirror_enabled"`
		PeerlinkMirrorURL     *string                                 `json:"peerlink_mirror_url"`
		PeerlinkMirrorToken   *string                                 `json:"peerlink_mirror_token"`
		FileDeniedDirs        *string                                 `json:"file_denied_dirs"`
		FileAllowedRoots      *string                                 `json:"file_allowed_roots"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.DayEndCutoff != nil {
		if _, _, ok := ondemand.ParseHHMM(*body.DayEndCutoff); !ok {
			writeErr(w, http.StatusBadRequest, "day_end_cutoff must be HH:MM (24-hour)")
			return
		}
		_ = s.store.SetConfig(r.Context(), "day_end_cutoff", strings.TrimSpace(*body.DayEndCutoff))
	}
	if body.MaxLiveAgents != nil {
		if *body.MaxLiveAgents < 1 {
			writeErr(w, http.StatusBadRequest, "max_live_agents must be >= 1")
			return
		}
		_ = s.store.SetConfig(r.Context(), "max_live_agents", strconv.Itoa(*body.MaxLiveAgents))
	}
	if len(body.RuntimeModels) > 0 {
		if raw, err := json.Marshal(body.RuntimeModels); err == nil {
			_ = s.store.SetConfig(r.Context(), "runtime_models_json", string(raw))
		}
	}
	if body.PairBaseURL != nil {
		_ = s.store.SetConfig(r.Context(), "pair_base_url", strings.TrimRight(strings.TrimSpace(*body.PairBaseURL), "/"))
	}
	if body.ClientOrigins != nil {
		_ = s.store.SetConfig(r.Context(), "client_origins", strings.TrimSpace(*body.ClientOrigins))
	}
	if body.WebAuthnRPID != nil {
		_ = s.store.SetConfig(r.Context(), "webauthn_rp_id", strings.TrimSpace(*body.WebAuthnRPID))
	}
	if body.WebAuthnOrigin != nil {
		_ = s.store.SetConfig(r.Context(), "webauthn_origin", strings.TrimRight(strings.TrimSpace(*body.WebAuthnOrigin), "/"))
	}
	if body.VAPIDSubject != nil {
		_ = s.store.SetConfig(r.Context(), "vapid_subject", strings.TrimSpace(*body.VAPIDSubject))
	}
	if body.AppDir != nil {
		_ = s.store.SetConfig(r.Context(), "app_dir", strings.TrimSpace(*body.AppDir))
	}
	if body.PeerlinkMirrorURL != nil {
		u, err := validateLoopbackMirrorURL(*body.PeerlinkMirrorURL)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = s.store.SetConfig(r.Context(), "peerlink_mirror_url", u)
	}
	if body.PeerlinkMirrorToken != nil {
		_ = s.store.SetConfig(r.Context(), "peerlink_mirror_token", strings.TrimSpace(*body.PeerlinkMirrorToken))
	}
	if body.PeerlinkMirrorEnabled != nil {
		val := "false"
		if *body.PeerlinkMirrorEnabled {
			val = "true"
		}
		_ = s.store.SetConfig(r.Context(), "peerlink_mirror_enabled", val)
	}
	if body.FileDeniedDirs != nil {
		_ = s.store.SetConfig(r.Context(), "file_denied_dirs", strings.TrimSpace(*body.FileDeniedDirs))
	}
	if body.FileAllowedRoots != nil {
		_ = s.store.SetConfig(r.Context(), "file_allowed_roots", strings.TrimSpace(*body.FileAllowedRoots))
	}
	writeJSON(w, http.StatusOK, s.settingsPayload())
}

func (s *Server) handlePatchAgent(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	var body struct {
		RunStyle            *string `json:"run_style"`
		IdleTimeoutHours    *int    `json:"idle_timeout_hours"`
		ScheduleExpr        *string `json:"schedule_expr"`
		ContextLimitTokens  *int64  `json:"context_limit_tokens"`
		Role                *string `json:"role"`
		Summary             *string `json:"summary"`
		CLIKind             *string `json:"cli_kind"`
		Model               *string `json:"model"`
		Effort              *string `json:"effort"`
		PermissionMode      *string `json:"permission_mode"`
		LastConversationID  *string `json:"last_conversation_id"`
		PrivateConversation *bool   `json:"private_conversation"`
		Avatar              *string `json:"avatar"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	if err := dec.Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var avatarBytes []byte
	clearAvatar := false
	if body.Avatar != nil {
		if strings.TrimSpace(*body.Avatar) == "" {
			clearAvatar = true
		} else {
			var err error
			avatarBytes, _, err = store.DecodeAvatarInput(*body.Avatar)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
		}
	}
	if body.RunStyle != nil && !ondemand.ValidRunStyle(*body.RunStyle) {
		writeErr(w, http.StatusBadRequest, "invalid run_style (workday|always-on|wake-on-message|scheduled|one-shot)")
		return
	}
	if body.IdleTimeoutHours != nil && *body.IdleTimeoutHours != 0 && *body.IdleTimeoutHours < ondemand.MinIdleTimeoutHours {
		writeErr(w, http.StatusBadRequest, "idle_timeout_hours must be 0 (disabled) or >= 2 hours")
		return
	}
	if body.PermissionMode != nil {
		pm := strings.ToLower(strings.TrimSpace(*body.PermissionMode))
		if pm == "" {
			pm = "ask"
		}
		if pm != "ask" && pm != "full_auto" {
			writeErr(w, http.StatusBadRequest, "invalid permission_mode (ask|full_auto)")
			return
		}
		*body.PermissionMode = pm
	}
	if body.LastConversationID != nil {
		cur, gErr := s.store.GetAgent(id)
		if errors.Is(gErr, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "agent not found")
			return
		}
		if gErr != nil {
			writeErr(w, http.StatusInternalServerError, gErr.Error())
			return
		}
		if cur.Status == "online" || cur.Status == "stuck" {
			writeErr(w, http.StatusConflict, fmt.Sprintf("cannot change last_conversation_id while agent %s is %s", cur.ID, cur.Status))
			return
		}
		norm := normalizeConversationID(*body.LastConversationID)
		if norm != "" {
			if cErr := s.checkConversationAvailable(r.Context(), norm, id); cErr != nil {
				writeErr(w, http.StatusConflict, cErr.Error())
				return
			}
		}
		*body.LastConversationID = norm
	}
	runtimeChanged := false
	permChanged := false
	oldPerm := ""
	oldConvID := ""
	convReplaced := false
	updated, err := s.store.UpdateAgentFields(r.Context(), id, func(a *store.Agent) {
		if body.RunStyle != nil {
			a.RunStyle = strings.ToLower(strings.TrimSpace(*body.RunStyle))
		}
		if body.IdleTimeoutHours != nil {
			a.IdleTimeoutHours = *body.IdleTimeoutHours
		}
		if body.ScheduleExpr != nil {
			a.ScheduleExpr = strings.TrimSpace(*body.ScheduleExpr)
		}
		if body.ContextLimitTokens != nil && *body.ContextLimitTokens > 0 {
			a.ContextLimitTokens = *body.ContextLimitTokens
		}
		if body.Role != nil {
			a.Role = strings.TrimSpace(*body.Role)
		}
		if body.Summary != nil {
			a.Summary = strings.TrimSpace(*body.Summary)
		}
		if body.CLIKind != nil {
			nv := strings.ToLower(strings.TrimSpace(*body.CLIKind))
			if nv != "" && nv != a.CLIKind {
				a.CLIKind = nv
				runtimeChanged = true
			}
		}
		if body.Model != nil {
			nv := strings.TrimSpace(*body.Model)
			if nv != a.Model {
				a.Model = nv
				runtimeChanged = true
			}
		}
		if body.Effort != nil {
			nv := strings.ToLower(strings.TrimSpace(*body.Effort))
			if nv != a.Effort {
				a.Effort = nv
				runtimeChanged = true
			}
		}
		if body.PermissionMode != nil {
			cur := a.PermissionMode
			if cur == "" {
				cur = "ask"
			}
			if *body.PermissionMode != cur {
				oldPerm = cur
				a.PermissionMode = *body.PermissionMode
				permChanged = true
				runtimeChanged = true
			}
		}
		if body.LastConversationID != nil {
			if a.LastConversationID != "" && a.LastConversationID != *body.LastConversationID {
				oldConvID = a.LastConversationID
				convReplaced = true
			}
			a.LastConversationID = *body.LastConversationID
		}
		if body.PrivateConversation != nil {
			a.PrivateConversation = *body.PrivateConversation
		}
	})
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if convReplaced {
		s.log.Info("agent.conversation_replaced", "agent", id, "old_conversation_id", oldConvID, "new_conversation_id", updated.LastConversationID, "via", "patch")
	}
	if clearAvatar {
		if delErr := s.store.DeleteAgentAvatar(r.Context(), id); delErr != nil {
			writeErr(w, http.StatusInternalServerError, delErr.Error())
			return
		}
		updated.AvatarHash = ""
		updated.AvatarURL = ""
	} else if len(avatarBytes) > 0 {
		withAv, avErr := s.store.SetAgentAvatar(r.Context(), id, avatarBytes)
		if avErr != nil {
			writeErr(w, http.StatusInternalServerError, avErr.Error())
			return
		}
		updated = withAv
	}
	if permChanged {
		s.log.Info("agent.permission_mode", "agent", updated.ID, "name", updated.CanonicalName, "from", oldPerm, "to", updated.PermissionMode, "actor", "owner")
	}
	resp := map[string]any{"agent": updated}
	var notes []string
	if permChanged && updated.PermissionMode == "full_auto" {
		notes = append(notes, "First start in Full auto will show Claude Code's one-time Bypass Permissions warning; you must accept it yourself (Crewbell never accepts it for you).")
	}
	if runtimeChanged && updated.Status == "online" {
		resp["restart_needed"] = true
		notes = append(notes, "Permission/model/effort change applies on next start or resume; restart required for this live session.")
	}
	if len(notes) > 0 {
		resp["note"] = strings.Join(notes, " ")
	}
	// Preserve top-level agent fields for backward compatibility with callers decoding store.Agent directly.
	raw, _ := json.Marshal(updated)
	var flat map[string]any
	_ = json.Unmarshal(raw, &flat)
	if resp["restart_needed"] == true {
		flat["restart_needed"] = true
	}
	if note, ok := resp["note"]; ok {
		flat["note"] = note
	}
	writeJSON(w, http.StatusOK, flat)
}

func (s *Server) agentStartLock(agentID string) *sync.Mutex {
	s.startMuMapMu.Lock()
	defer s.startMuMapMu.Unlock()
	mu, ok := s.startLocks[agentID]
	if !ok {
		mu = &sync.Mutex{}
		s.startLocks[agentID] = mu
	}
	return mu
}

// SetLaunchTimeoutForTest overrides the StartAgent launch timeout in unit tests.
func (s *Server) SetLaunchTimeoutForTest(d time.Duration) {
	s.launchTimeoutDur = d
}

// StartAgent launches (or resumes) an agent on demand.
// ownerOverride=true bypasses max_live_agents with a warning; wake-on-message enforces the cap + FIFO queue.
func (s *Server) StartAgent(ctx context.Context, agentID string, forceFresh, ownerOverride bool) (map[string]any, error) {
	mu := s.agentStartLock(agentID)
	mu.Lock()
	defer mu.Unlock()

	a, err := s.store.GetAgent(agentID)
	if err != nil {
		return nil, err
	}
	if a.RetiredAt != 0 {
		return nil, fmt.Errorf("agent %s is permanently retired", agentID)
	}
	if err := s.peerlinkRunningError(a); err != nil {
		return map[string]any{"status": "running_in_peerlink", "agent_id": a.ID, "name": a.CanonicalName}, err
	}
	if a.Status == "held" {
		if !ownerOverride {
			return map[string]any{"status": "held", "agent_id": a.ID, "name": a.CanonicalName},
				fmt.Errorf("agent %s (%s) is held (still on peerlink) and will not auto-start until released", a.CanonicalName, a.ID)
		}
		// Explicit owner Start releases the held agent.
		_, _ = s.store.UpdateAgentFields(ctx, a.ID, func(ag *store.Agent) {
			if ag.Status == "held" {
				ag.Status = "offline"
			}
		})
		a.Status = "offline"
		s.log.Info("agent.release", "agent", a.ID, "name", a.CanonicalName, "via", "owner_start")
	}
	// Never launch a second copy while the agent's terminal is still alive, whatever its status (online, stuck, etc.).
	if existingRef := s.getTerminal(agentID); existingRef != "" {
		if ctrl, ok := s.launcher.(launcher.Controller); ok {
			inspectCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			info, ierr := ctrl.Inspect(inspectCtx, existingRef)
			cancel()
			if ierr == nil && (info.State == "" || info.State == "live") {
				return map[string]any{"status": "already_online", "agent_id": a.ID, "terminal": existingRef, "agent_status": a.Status}, nil
			}
			if ierr != nil && !errors.Is(ierr, launcher.ErrTerminalNotFound) && (a.Status == "online" || a.Status == "stuck") {
				return map[string]any{"status": "already_online", "agent_id": a.ID, "terminal": existingRef, "agent_status": a.Status}, nil
			}
			// Terminal confirmed exited or removed (not_found): clear stale terminal ref and online status before relaunching.
			s.setTerminal(agentID, "")
			if a.Status == "online" || a.Status == "stuck" {
				_, _ = s.store.UpdateAgentFields(ctx, a.ID, func(ag *store.Agent) {
					if ag.Status == "online" || ag.Status == "stuck" {
						ag.Status = "offline"
					}
				})
				a.Status = "offline"
			}
		} else if a.Status == "online" || a.Status == "stuck" {
			return map[string]any{"status": "already_online", "agent_id": a.ID, "terminal": existingRef, "agent_status": a.Status}, nil
		}
	}

	// Before minting a new launch token (which would fence the running agent's token),
	// check if this agent already has a verified live terminal we can adopt directly.
	if finder, ok := s.launcher.(launcher.TerminalFinder); ok {
		findCtx, findCancel := context.WithTimeout(ctx, 2*time.Second)
		info, addr, fErr := finder.FindByName(findCtx, a.CanonicalName)
		findCancel()
		if fErr == nil && addr != "" && strings.EqualFold(strings.TrimSpace(info.State), "live") {
			if reason := verifyTerminalForAdoption(a, info); reason == "" {
				s.setTerminal(a.ID, addr)
				if a.Status != "online" {
					_, _ = s.store.UpdateAgentFields(ctx, a.ID, func(ag *store.Agent) { ag.Status = "online" })
					a.Status = "online"
				}
				s.log.Info("agent.adopt_terminal", "agent", a.ID, "name", a.CanonicalName, "terminal", addr, "pre_mint", true)
				return map[string]any{
					"status": "already_online", "agent_id": a.ID, "terminal": addr, "agent_status": a.Status,
				}, nil
			} else {
				s.log.Info("agent.adopt_terminal_refused", "agent", a.ID, "name", a.CanonicalName, "terminal", addr, "reason", reason)
				return nil, fmt.Errorf("terminal %s already uses name %q but does not belong to %s (%s): %s", addr, a.CanonicalName, a.CanonicalName, a.ID, reason)
			}
		}
	}

	warning := ""
	live := s.countLiveAgents()
	capLimit := s.maxLiveAgents()
	if live >= capLimit {
		if !ownerOverride {
			s.enqueueWake(a.ID)
			capRef := "cap:" + a.ID
			hasOpenCapCard := false
			if openItems, err := s.store.ListInbox("open"); err == nil {
				for _, it := range openItems {
					if it.RefID == capRef {
						hasOpenCapCard = true
						break
					}
				}
			}
			if !hasOpenCapCard {
				_, _ = s.store.CreateInboxItem(ctx, store.InboxItem{
					Kind:    "fyi",
					AgentID: a.ID,
					Space:   a.Space,
					RefID:   capRef,
					Title:   fmt.Sprintf("%s queued (live cap %d/%d reached)", a.CanonicalName, live, capLimit),
					Body:    fmt.Sprintf("Agent %s has queued mail waiting for a live slot. Sleep an idle agent or raise max_live_agents.", a.CanonicalName),
				})
			}
			return map[string]any{"status": "queued_cap", "agent_id": a.ID, "live": live, "max_live_agents": capLimit}, nil
		}
		warning = fmt.Sprintf("exceeded max_live_agents (%d/%d) via owner override", live+1, capLimit)
	}

	now := time.Now()
	cutoff := s.dayEndCutoff()
	mode := ondemand.ChooseLaunchMode(a, now, cutoff, forceFresh)
	resumeID := ""
	if mode == "resume" {
		resumeID = a.LastConversationID
		if err := s.checkConversationAvailable(ctx, resumeID, a.ID); err != nil {
			return nil, err
		}
		// For agy, verify ~/.gemini/antigravity-cli/conversations/<id>.db exists BEFORE
		// launching: agy keeps running and silently starts a fresh empty chat if missing.
		if strings.EqualFold(strings.TrimSpace(a.CLIKind), "agy") && strings.TrimSpace(resumeID) != "" {
			if dbPath, ok := agyConversationDBPath(resumeID); ok {
				if _, statErr := os.Stat(dbPath); os.IsNotExist(statErr) {
					s.log.Info("launch.conversation_missing", "agent", a.ID, "name", a.CanonicalName, "old_conversation_id", resumeID, "reason", "agy_db_missing", "path", dbPath)
					s.postMissingConversationCard(a.ID, a.CanonicalName, a.Space, resumeID)
					return nil, fmt.Errorf("saved agy conversation %s not found (%s); posted Inbox card offering Start fresh", resumeID, dbPath)
				}
			}
		}
	}

	launch, err := s.identity.MintLaunch(ctx, a.ID, "start_"+mode)
	if err != nil {
		return nil, err
	}
	workday := ondemand.WorkdayKey(now, cutoff)
	_, _ = s.store.UpdateAgentFields(ctx, a.ID, func(ag *store.Agent) {
		ag.LastSessionDay = workday
		ag.LastActivityAt = now.Unix()
		if mode == "fresh" {
			ag.ContextTokens = 0
		}
	})
	s.setFreshLaunch(a.ID, mode == "fresh")

	if s.launcher == nil || !s.launcher.Available() {
		return map[string]any{"status": "minted_no_launcher", "agent_id": a.ID, "mode": mode, "generation": launch.Generation, "warning": warning}, nil
	}
	exe, _ := os.Executable()
	sp := launcher.Spec{
		AgentID: a.ID, Name: a.CanonicalName, Space: a.Space, Dir: a.Cwd,
		CLIKind: a.CLIKind, Token: launch.Token, BaseURL: s.baseURL, CrewbellEx: exe,
		ResumeID: resumeID, Model: a.Model, Effort: a.Effort, PermissionMode: a.PermissionMode,
	}
	// Decouple the actual launch + terminal registration from the caller's request context
	// so cancelling `crewbell open` mid-launch cannot strand an untracked terminal or lose state.
	launchTimeout := 30 * time.Second
	if s.launchTimeoutDur > 0 {
		launchTimeout = s.launchTimeoutDur
	}
	launchCtx, launchCancel := context.WithTimeout(context.WithoutCancel(ctx), launchTimeout)
	defer launchCancel()

	handle, err := s.launcher.Launch(launchCtx, sp)
	if err != nil {
		// Give post-failure lookup & rollback their OWN fresh time limit: if Launch failed
		// because launchCtx timed out, reusing launchCtx would make FindByName,
		// RestorePreviousLaunch, and the offline status reset all fail immediately.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()

		isNameTaken := errors.Is(err, launcher.ErrTerminalNameTaken) || strings.Contains(strings.ToLower(err.Error()), "name_taken")
		if finder, ok := s.launcher.(launcher.TerminalFinder); ok {
			if info, addr, fErr := finder.FindByName(cleanupCtx, a.CanonicalName); fErr == nil && addr != "" && strings.EqualFold(strings.TrimSpace(info.State), "live") {
				if reason := verifyTerminalForAdoption(a, info); reason == "" {
					if terminalUsesToken(info, launch.Token) {
						s.setTerminal(a.ID, addr)
						s.log.Info("agent.adopt_terminal", "agent", a.ID, "name", a.CanonicalName, "terminal", addr, "after_launch_err", true, "kept_new_token", true)
						return map[string]any{
							"status": "started", "agent_id": a.ID, "name": a.CanonicalName,
							"mode": mode, "generation": launch.Generation,
							"handle": launcher.Handle{Backend: s.launcher.Name(), TerminalRef: addr}, "warning": warning,
						}, nil
					}
					_ = s.identity.RestorePreviousLaunch(cleanupCtx, a.ID, launch.Generation)
					s.setTerminal(a.ID, addr)
					s.log.Info("agent.adopt_terminal", "agent", a.ID, "name", a.CanonicalName, "terminal", addr)
					return map[string]any{
						"status": "already_online", "agent_id": a.ID, "terminal": addr, "agent_status": a.Status,
					}, nil
				} else if isNameTaken {
					_ = s.identity.RestorePreviousLaunch(cleanupCtx, a.ID, launch.Generation)
					s.log.Info("agent.adopt_terminal_refused", "agent", a.ID, "name", a.CanonicalName, "terminal", addr, "reason", reason)
					return nil, fmt.Errorf("terminal %s already uses name %q but does not belong to %s (%s): %s", addr, a.CanonicalName, a.CanonicalName, a.ID, reason)
				}
			}
		}
		// Restore the previous launch (and delete the unused launch row) on EVERY failed launch
		// so a running agent's token is not left fenced and subsequent starts never collide.
		_ = s.identity.RestorePreviousLaunch(cleanupCtx, a.ID, launch.Generation)
		// Never leave an agent marked "online" with no terminal after a failed launch,
		// so the next incoming message will wake it once the problem is resolved.
		if s.getTerminal(a.ID) == "" {
			_, _ = s.store.UpdateAgentFields(cleanupCtx, a.ID, func(ag *store.Agent) {
				if ag.Status == "online" {
					ag.Status = "offline"
				}
			})
		}
		return nil, err
	}
	s.setTerminal(a.ID, handle.TerminalRef)
	s.setAgentLiveState(ctx, a.ID, "idle", "", true)
	if mode == "resume" && resumeID != "" {
		if ctrl, ok := s.launcher.(launcher.Controller); ok {
			go s.watchResumeLaunch(a.ID, a.CanonicalName, a.Space, resumeID, handle.TerminalRef, ctrl)
		}
	}
	s.log.Info("agent.start", "agent", a.ID, "mode", mode, "gen", launch.Generation, "terminal", handle.TerminalRef)
	return map[string]any{
		"status": "started", "agent_id": a.ID, "name": a.CanonicalName,
		"mode": mode, "generation": launch.Generation, "handle": handle, "warning": warning,
	}, nil
}

// verifyTerminalForAdoption checks that an existing terminal discovered via FindByName
// is live, belongs to this agent (by crewbell.agent label or CREWBELL_AGENT env arg,
// refusing on any mismatch), runs in this agent's folder, and executes this agent's CLI
// as the program right after the last "--" (or argv[0]). Returns "" if safe to adopt, or a reason.
func verifyTerminalForAdoption(a store.Agent, info launcher.TerminalInfo) string {
	if !strings.EqualFold(strings.TrimSpace(info.State), "live") {
		return fmt.Sprintf("terminal state is %q, not live", info.State)
	}

	// 1. Verify ownership strictly: require crewbell.agent label or CREWBELL_AGENT=<a.ID>,
	// and refuse on ANY mismatch (never accept a hand-run CLI with only a conversation ID).
	belongs := false
	if lbl := strings.TrimSpace(info.Labels["crewbell.agent"]); lbl != "" {
		if !strings.EqualFold(lbl, a.ID) {
			return fmt.Sprintf("terminal label crewbell.agent=%s does not match %s", lbl, a.ID)
		}
		belongs = true
	}
	for _, arg := range info.Argv {
		trimmed := strings.TrimSpace(arg)
		if len(trimmed) >= len("CREWBELL_AGENT=") && strings.EqualFold(trimmed[:len("CREWBELL_AGENT=")], "CREWBELL_AGENT=") {
			val := strings.TrimSpace(trimmed[len("CREWBELL_AGENT="):])
			if !strings.EqualFold(val, a.ID) {
				return fmt.Sprintf("terminal env CREWBELL_AGENT=%s does not match %s", val, a.ID)
			}
			belongs = true
		}
	}
	if !belongs {
		return "no matching crewbell.agent label or CREWBELL_AGENT env"
	}

	// 2. Verify folder matches agent's Cwd (if agent has a Cwd).
	if wantCwd := strings.TrimSpace(a.Cwd); wantCwd != "" {
		gotCwd := strings.TrimSpace(info.Cwd)
		if gotCwd == "" {
			return "terminal cwd is empty"
		}
		norm := func(p string) string {
			p = filepath.Clean(p)
			if runtime.GOOS == "windows" {
				p = strings.ToLower(p)
			}
			return p
		}
		if norm(gotCwd) != norm(wantCwd) {
			return fmt.Sprintf("terminal cwd %q does not match agent cwd %q", gotCwd, wantCwd)
		}
	}

	// 3. Verify program matches agent's CLI kind: inspect the executable right after the last "--"
	// (the command wrapped by `crewbell exec ... -- <cli>`), or argv[0] if no "--" is present.
	cliKind := strings.ToLower(strings.TrimSpace(a.CLIKind))
	if cliKind == "claude" || cliKind == "agy" {
		prog := ""
		lastDashDash := -1
		for i, arg := range info.Argv {
			if strings.TrimSpace(arg) == "--" {
				lastDashDash = i
			}
		}
		if lastDashDash >= 0 && lastDashDash+1 < len(info.Argv) {
			prog = info.Argv[lastDashDash+1]
		} else if lastDashDash < 0 && len(info.Argv) > 0 {
			prog = info.Argv[0]
		}
		base := strings.ToLower(filepath.Base(strings.TrimSpace(prog)))
		base = strings.TrimSuffix(base, ".exe")
		base = strings.TrimSuffix(base, ".cmd")
		if base != cliKind {
			return fmt.Sprintf("terminal program %q does not match %s", prog, cliKind)
		}
	}
	return ""
}

func terminalUsesToken(info launcher.TerminalInfo, token string) bool {
	if strings.TrimSpace(token) == "" {
		return false
	}
	want := "CREWBELL_TOKEN=" + token
	for _, arg := range info.Argv {
		if strings.TrimSpace(arg) == want {
			return true
		}
	}
	return false
}

func agyConversationDBPath(resumeID string) (string, bool) {
	id := strings.TrimPrefix(strings.TrimSpace(resumeID), "agy-")
	if id == "" || strings.ContainsAny(id, `/\`) {
		return "", false
	}
	dir := strings.TrimSpace(os.Getenv("CREWBELL_AGY_CONVERSATIONS_DIR"))
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", false
		}
		dir = filepath.Join(home, ".gemini", "antigravity-cli", "conversations")
	}
	return filepath.Join(dir, id+".db"), true
}

func (s *Server) resolveOpenStuckCard(agentID, reason string) {
	stuckRef := "stuck:" + agentID
	openItems, err := s.store.ListInbox("open")
	if err != nil {
		return
	}
	for _, it := range openItems {
		if it.RefID == stuckRef {
			rCtx, rCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = s.store.ResolveInboxItem(rCtx, it.ID, reason)
			rCancel()
		}
	}
}

func (s *Server) postMissingConversationCard(agentID, agentName, space, resumeID string) {
	// Clear any open "Start stuck" card for this agent so the owner sees only one actionable card.
	s.resolveOpenStuckCard(agentID, "superseded by missing-conversation card")
	refKey := "missing_conv:" + agentID + ":" + resumeID
	if openItems, lErr := s.store.ListInbox("open"); lErr == nil {
		for _, it := range openItems {
			if it.RefID == refKey {
				return
			}
		}
	}
	cCtx, cCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cCancel()
	_, _ = s.store.CreateInboxItem(cCtx, store.InboxItem{
		Kind:    "resume_missing",
		AgentID: agentID,
		Space:   space,
		RefID:   refKey,
		Title:   fmt.Sprintf("%s's saved conversation wasn't found", agentName),
		Body:    fmt.Sprintf("%s (%s) could not resume its saved conversation ID (%s) because it was not found.\n\nNothing was erased or started fresh automatically. Choose \"Start fresh\" to launch %s with a new conversation, or \"Dismiss\" to leave it offline.", agentName, agentID, resumeID, agentName),
		Options: []string{"Start fresh", "Dismiss"},
	})
}

var (
	missingConvClaudeRe = regexp.MustCompile(`(?i)^(error:\s*)?no conversation found with session id\b`)
	missingConvAgyRe    = regexp.MustCompile(`(?i)^(warning|error):\s*conversation\s+"[^"]+"\s+not found\b`)
	missingConvPlainRe  = regexp.MustCompile(`(?i)^conversation not found\b`)
)

func isMissingConversationOutput(screen string) bool {
	for _, rawLine := range strings.Split(screen, "\n") {
		line := strings.TrimSpace(strings.TrimRight(rawLine, "\r"))
		if line == "" {
			continue
		}
		if missingConvClaudeRe.MatchString(line) || missingConvAgyRe.MatchString(line) || missingConvPlainRe.MatchString(line) {
			return true
		}
	}
	return false
}

// deliverQueuedAfterFreshStart delivers any messages that were waiting for agentID
// before a missing-conversation "Start fresh" launch or a max_live_agents wake-queue promotion.
func (s *Server) deliverQueuedAfterFreshStart(agentID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	msgs, err := s.broker.ListUnseen(ctx, agentID)
	cancel()
	if err != nil || len(msgs) == 0 {
		return
	}
	for _, m := range msgs {
		s.deliverOrRecover(agentID, m)
	}
}

// watchResumeLaunch watches a freshly launched resume terminal briefly to detect if the CLI
// immediately exits because the saved conversation ID doesn't exist (e.g. Claude printing
// "No conversation found with session ID"). It NEVER starts fresh automatically or erases
// the saved ID; instead it marks the agent offline, logs the old ID, and creates an owner
// Inbox card offering "Start fresh".
func (s *Server) watchResumeLaunch(agentID, agentName, space, resumeID, ref string, ctrl launcher.Controller) {
	poll := 400 * time.Millisecond
	if p := s.recoveryPollInterval(); p > 0 && p < poll {
		poll = p
	}
	deadline := time.Now().Add(15 * time.Second)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for range ticker.C {
		if time.Now().After(deadline) {
			return
		}
		if s.getTerminal(agentID) != ref {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		info, err := ctrl.Inspect(ctx, ref)
		cancel()
		if err != nil {
			if errors.Is(err, launcher.ErrTerminalNotFound) {
				return
			}
			continue
		}
		st := strings.ToLower(strings.TrimSpace(info.Status))
		if (info.State == "" || strings.EqualFold(info.State, "live")) && (st == "idle" || st == "done" || st == "working") {
			// CLI is running normally; resume succeeded.
			return
		}
		if info.State != "" && !strings.EqualFold(info.State, "live") {
			rCtx, rCancel := context.WithTimeout(context.Background(), 2*time.Second)
			screen, _ := ctrl.Read(rCtx, ref)
			rCancel()
			if !isMissingConversationOutput(screen) {
				return
			}
			s.setTerminal(agentID, "")
			offCtx, offCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = s.store.UpdateAgentFields(offCtx, agentID, func(ag *store.Agent) {
				if ag.Status == "online" || ag.Status == "stuck" {
					ag.Status = "offline"
				}
			})
			offCancel()

			s.log.Info("launch.conversation_missing", "agent", agentID, "name", agentName, "old_conversation_id", resumeID, "terminal", ref)
			s.postMissingConversationCard(agentID, agentName, space, resumeID)
			return
		}
	}
}

// deliverQueuedAfterRelease wakes and delivers any unseen non-announcement messages
// that accumulated while agentID was held on peerlink.
func (s *Server) deliverQueuedAfterRelease(agentID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	msgs, err := s.broker.ListUnseen(ctx, agentID)
	cancel()
	if err != nil || len(msgs) == 0 {
		return
	}
	for _, m := range msgs {
		if strings.EqualFold(strings.TrimSpace(m.Kind), "announcement") && !m.Wake {
			continue
		}
		m.Wake = true
		s.deliverOrRecover(agentID, m)
	}
}

func (s *Server) handleStartAgent(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		ForceFresh bool `json:"force_fresh"`
	}
	_ = readJSON(r, &body)
	id := r.PathValue("id")
	res, err := s.StartAgent(r.Context(), id, body.ForceFresh, true)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if st, _ := res["status"].(string); st == "started" {
		go s.deliverQueuedAfterFreshStart(id)
	}
	writeJSON(w, http.StatusOK, res)
}

// peerlinkRunningError returns an error if peerlink is not retired and a still
// appears in ~/.peerlink/running.json, preventing duplicate sessions across both tools.
func (s *Server) peerlinkRunningError(a store.Agent) error {
	if !s.isPeerlinkRetired() && isRunningInPeerlink(a) {
		return fmt.Errorf("agent %s (%s) is still running in peerlink (~/.peerlink/running.json); stop it in peerlink first", a.CanonicalName, a.ID)
	}
	return nil
}

// isRunningInPeerlink checks ~/.peerlink/running.json strictly read-only to prevent
// releasing a held agent while peerlink still has a live process for it.
func isRunningInPeerlink(a store.Agent) bool {
	p := strings.TrimSpace(os.Getenv("CREWBELL_PEERLINK_RUNNING_JSON"))
	if p == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return false
		}
		p = home + string(os.PathSeparator) + ".peerlink" + string(os.PathSeparator) + "running.json"
	}
	b, err := os.ReadFile(p)
	if err != nil || len(b) == 0 {
		return false
	}
	raw := strings.ToLower(string(b))
	if a.LastConversationID != "" && strings.Contains(raw, strings.ToLower(a.LastConversationID)) {
		return true
	}
	// Match bare agent ID only for held (imported) agents so a brand-new Crewbell
	// agent numbered "a1" does not collide with an unrelated peerlink agent "a1".
	if a.Status == "held" && a.ID != "" && strings.Contains(raw, `"`+strings.ToLower(a.ID)+`"`) {
		return true
	}
	if a.CanonicalName != "" && strings.Contains(raw, `"`+strings.ToLower(a.CanonicalName)+`"`) {
		return true
	}
	return false
}

func (s *Server) handleReleaseAgent(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		Force bool `json:"force"`
	}
	_ = readJSON(r, &body)
	id := r.PathValue("id")
	cur, err := s.store.GetAgent(id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !body.Force && !s.isPeerlinkRetired() && isRunningInPeerlink(cur) {
		writeErr(w, http.StatusConflict, fmt.Sprintf("agent %s (%s) is still running in peerlink (~/.peerlink/running.json); stop it in peerlink first or pass force=true", cur.CanonicalName, cur.ID))
		return
	}
	wasHeld := cur.Status == "held"
	updated, err := s.store.UpdateAgentFields(r.Context(), id, func(a *store.Agent) {
		if a.Status == "held" {
			a.Status = "offline"
		}
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if wasHeld {
		go s.deliverQueuedAfterRelease(updated.ID)
	}
	s.log.Info("agent.release", "agent", updated.ID, "name", updated.CanonicalName, "force", body.Force)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent": updated})
}

func (s *Server) handleReleaseBatch(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		IDs   []string `json:"ids"`
		Force bool     `json:"force"`
	}
	if err := readJSON(r, &body); err != nil || len(body.IDs) == 0 {
		writeErr(w, http.StatusBadRequest, "ids array is required")
		return
	}
	var released []string
	var blocked []string
	for _, id := range body.IDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		cur, err := s.store.GetAgent(id)
		if err != nil {
			continue
		}
		if !body.Force && !s.isPeerlinkRetired() && isRunningInPeerlink(cur) {
			blocked = append(blocked, fmt.Sprintf("%s (%s)", cur.CanonicalName, cur.ID))
			continue
		}
		wasHeld := cur.Status == "held"
		if _, err := s.store.UpdateAgentFields(r.Context(), id, func(a *store.Agent) {
			if a.Status == "held" {
				a.Status = "offline"
			}
		}); err == nil {
			released = append(released, id)
			if wasHeld {
				go s.deliverQueuedAfterRelease(id)
			}
		}
	}
	if len(blocked) > 0 && len(released) == 0 {
		writeErr(w, http.StatusConflict, "still running in peerlink (~/.peerlink/running.json): "+strings.Join(blocked, ", "))
		return
	}
	s.log.Info("agent.release_batch", "count", len(released), "ids", strings.Join(released, ","), "blocked", strings.Join(blocked, ","))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "released": nonNil(released), "blocked": nonNil(blocked)})
}

func (s *Server) setAgentStopping(agentID string, stopping bool) {
	s.termMu.Lock()
	if stopping {
		s.stoppingAgents[agentID] = true
	} else {
		delete(s.stoppingAgents, agentID)
	}
	s.termMu.Unlock()
}

func (s *Server) isAgentStopping(agentID string) bool {
	s.termMu.Lock()
	v := s.stoppingAgents[agentID]
	s.termMu.Unlock()
	return v
}

// SleepAgent puts a live agent to sleep temporarily (preserving agent_id, name, session, and handoff),
// then promotes the oldest agent waiting in the max_live_agents FIFO queue.
func (s *Server) SleepAgent(ctx context.Context, agentID, reason, handoffText string) error {
	// Serialize SleepAgent with StartAgent so a waking message arriving while the agent is
	// going to sleep waits for the old terminal to stop and then launches a fresh terminal cleanly.
	startMu := s.agentStartLock(agentID)
	startMu.Lock()
	unlocked := false
	unlockStart := func() {
		if !unlocked {
			unlocked = true
			startMu.Unlock()
		}
	}
	defer unlockStart()

	a, err := s.store.GetAgent(agentID)
	if err != nil {
		return err
	}
	if reason == "" {
		reason = "owner_sleep"
	}
	source := "snapshot_fallback"
	if strings.TrimSpace(handoffText) != "" {
		source = "agent_written"
	} else {
		handoffText = s.buildSnapshotHandoff(a)
	}
	var openIDs []string
	if tasks, err := s.store.ListTasks(a.Space); err == nil {
		for _, t := range tasks {
			if t.OwnerAgentID == a.ID && (t.Status == "open" || t.Status == "in_progress") {
				openIDs = append(openIDs, t.ID)
			}
		}
	}
	_, _ = s.store.CreateHandoff(ctx, store.AgentHandoff{
		AgentID: a.ID, Reason: reason, Source: source, Summary: handoffText,
		OpenTasks: openIDs, SessionID: a.LastConversationID, ContextTokens: a.ContextTokens,
	})

	ref := s.getTerminal(a.ID)

	// Snapshot already-unread messages before sleep begins so an older unread waking message
	// (e.g. when the owner presses Sleep or day_end fires) does not immediately re-wake the agent.
	preSleepUnseen := make(map[string]bool)
	if existing, err := s.broker.ListUnseen(ctx, a.ID); err == nil {
		for _, m := range existing {
			preSleepUnseen[m.ID] = true
		}
	}

	// Atomically fence all active launch tokens and mark the agent sleeping BEFORE stopping
	// the terminal. Late hooks from the dying process are rejected (cannot flip status back
	// to "online" or pull/ack new messages) and nothing is typed into the dying terminal.
	s.setAgentStopping(a.ID, true)
	defer s.setAgentStopping(a.ID, false)
	if ref != "" {
		s.setTerminal(a.ID, "")
	}
	if err := s.identity.FenceAndSleep(ctx, a.ID); err != nil {
		_, _ = s.store.UpdateAgentFields(ctx, a.ID, func(ag *store.Agent) {
			ag.Status = "sleeping"
			ag.Busy = false
		})
	}
	s.broker.Fence(a.ID, a.ActiveGeneration+1)

	if ref != "" {
		if ctrl, ok := s.launcher.(launcher.Controller); ok {
			_ = ctrl.Stop(ctx, ref)
		}
	}
	// Re-assert sleeping state and fenced launches after stop, before releasing the start lock.
	_ = s.identity.FenceAndSleep(ctx, a.ID)
	s.setAgentLiveState(ctx, a.ID, "sleeping", "", true)
	s.setAgentStopping(a.ID, false)
	unlockStart()

	s.log.Info("agent.sleep", "agent", a.ID, "reason", reason, "handoff_source", source)

	// If a NEW waking message arrived while we were stopping, wake this agent back up
	// so it never sits asleep with an unhandled waking message.
	if msgs, err := s.broker.ListUnseen(ctx, a.ID); err == nil {
		for _, m := range msgs {
			if m.Wake && !preSleepUnseen[m.ID] {
				go s.deliverOrRecover(a.ID, m)
				return nil
			}
		}
	}

	// Promote next agent in FIFO wake queue if a slot is now free.
	s.promoteWakeQueue(ctx)
	return nil
}

func (s *Server) buildSnapshotHandoff(a store.Agent) string {
	var parts []string
	if a.Summary != "" {
		parts = append(parts, "Summary: "+a.Summary)
	}
	if tasks, err := s.store.ListTasks(a.Space); err == nil {
		for _, t := range tasks {
			if t.OwnerAgentID == a.ID && (t.Status == "open" || t.Status == "in_progress") {
				parts = append(parts, fmt.Sprintf("Open task %s: %s", t.ID, t.Title))
			}
		}
	}
	if len(parts) == 0 {
		return fmt.Sprintf("Agent %s went to sleep cleanly.", a.CanonicalName)
	}
	return strings.Join(parts, "\n")
}

func (s *Server) handleSleepAgent(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		Reason  string `json:"reason"`
		Handoff string `json:"handoff"`
	}
	_ = readJSON(r, &body)
	if err := s.SleepAgent(r.Context(), r.PathValue("id"), body.Reason, body.Handoff); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "agent not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "sleeping"})
}

func (s *Server) recordTurnContextHash(agentID string, gen int64, ctxText string) (changed bool) {
	key := fmt.Sprintf("%s:%d", agentID, gen)
	h := hashClientToken(ctxText)
	s.termMu.Lock()
	defer s.termMu.Unlock()
	if s.turnCtxHash == nil {
		s.turnCtxHash = make(map[string]string)
	}
	if s.turnCtxHash[key] == h {
		return false
	}
	s.turnCtxHash[key] = h
	return true
}

func (s *Server) recordTurnRulesHash(agentID string, gen int64, rulesSig string) bool {
	key := fmt.Sprintf("%s:%d", agentID, gen)
	h := hashClientToken(rulesSig)
	s.termMu.Lock()
	defer s.termMu.Unlock()
	if s.turnRulesHash == nil {
		s.turnRulesHash = make(map[string]string)
	}
	if s.turnRulesHash[key] == h {
		return false
	}
	s.turnRulesHash[key] = h
	return true
}

func (s *Server) handleAgentContextPack(w http.ResponseWriter, r *http.Request) {
	l, ok := s.authLaunch(w, r)
	if !ok {
		return
	}
	a, err := s.store.GetAgent(l.AgentID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	}
	s.setAgentLiveState(r.Context(), l.AgentID, "working", "", false)
	fullTurnCtx := ondemand.BuildTurnContext(s.store, a)
	compactTurnCtx := ondemand.BuildTurnContextWithOptions(s.store, a, true)
	rulesSig := ondemand.ActiveRulesSignature(s.store, a.Space)
	// Always record BOTH the rules hash and the compact turn-context hash at SessionStart
	// (fresh launch, wake-up, resume, or compaction) so subsequent unchanged turns emit nothing,
	// and turns where only threads/tasks/peers change carry a single short rules-unchanged line.
	s.recordTurnRulesHash(l.AgentID, l.Generation, rulesSig)
	s.recordTurnContextHash(l.AgentID, l.Generation, compactTurnCtx)
	if s.consumeFreshLaunch(l.AgentID) {
		writeJSON(w, http.StatusOK, map[string]any{
			"context_pack": ondemand.BuildContextPack(s.store, a),
			"turn_context": fullTurnCtx,
			"fresh":        true,
		})
		return
	}
	// Resumed/compacted sessions receive the full standing rules + context block at SessionStart.
	writeJSON(w, http.StatusOK, map[string]any{
		"context_pack": fullTurnCtx,
		"turn_context": fullTurnCtx,
		"fresh":        false,
	})
}

func (s *Server) handleAgentTurnContext(w http.ResponseWriter, r *http.Request) {
	l, ok := s.authLaunch(w, r)
	if !ok {
		return
	}
	a, err := s.store.GetAgent(l.AgentID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	}
	s.setAgentLiveState(r.Context(), l.AgentID, "working", "", false)
	rulesSig := ondemand.ActiveRulesSignature(s.store, a.Space)
	rulesChanged := s.recordTurnRulesHash(l.AgentID, l.Generation, rulesSig)
	compactTurnCtx := ondemand.BuildTurnContextWithOptions(s.store, a, true)
	if rulesChanged {
		// Rules were added/edited/removed, or SessionStart hasn't injected full rules for this
		// generation yet: deliver all active rules in full and sync compact hash for subsequent turns.
		fullTurnCtx := ondemand.BuildTurnContext(s.store, a)
		s.recordTurnContextHash(l.AgentID, l.Generation, compactTurnCtx)
		writeJSON(w, http.StatusOK, map[string]any{"turn_context": fullTurnCtx, "unchanged": false})
		return
	}
	if !s.recordTurnContextHash(l.AgentID, l.Generation, compactTurnCtx) {
		// Unchanged since SessionStart or previous turn: emit nothing to save tokens.
		writeJSON(w, http.StatusOK, map[string]any{"turn_context": "", "unchanged": true})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"turn_context": compactTurnCtx, "unchanged": false})
}

func (s *Server) handleOwnerContextPack(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	a, err := s.store.GetAgent(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"context_pack": ondemand.BuildContextPack(s.store, a)})
}

func (s *Server) handleAgentTelemetry(w http.ResponseWriter, r *http.Request) {
	l, ok := s.authLaunch(w, r)
	if !ok {
		return
	}
	var body struct {
		SessionID      string `json:"session_id"`
		TranscriptPath string `json:"transcript_path"`
		ContextTokens  int64  `json:"context_tokens"`
		ContextSource  string `json:"context_source"`
		TotalTokensIn  int64  `json:"total_tokens_in"`
		TotalTokensOut int64  `json:"total_tokens_out"`
		SkipIdle       bool   `json:"skip_idle"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.TranscriptPath != "" && body.ContextTokens == 0 {
		if ctxTok, totIn, totOut, ok := ondemand.ParseClaudeTranscriptUsage(body.TranscriptPath); ok {
			body.ContextTokens, body.TotalTokensIn, body.TotalTokensOut, body.ContextSource = ctxTok, totIn, totOut, "exact"
		} else if info, err := os.Stat(body.TranscriptPath); err == nil && info.Size() > 0 {
			body.ContextTokens = info.Size() / 6 // conservative estimate for non-Claude transcripts
			body.ContextSource = "estimated"
		}
	}
	if norm := normalizeConversationID(body.SessionID); norm != "" {
		if err := s.checkConversationAvailable(r.Context(), norm, l.AgentID); err != nil {
			s.log.Info("conversation.conflict", "agent", l.AgentID, "session_id", norm, "err", err.Error())
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		body.SessionID = norm
	}
	now := time.Now()
	workday := ondemand.WorkdayKey(now, s.dayEndCutoff())
	var oldTelemetryConv string
	_, err := s.store.UpdateAgentFields(r.Context(), l.AgentID, func(a *store.Agent) {
		if body.SessionID != "" {
			if a.LastConversationID != "" && a.LastConversationID != body.SessionID {
				oldTelemetryConv = a.LastConversationID
			}
			a.LastConversationID = body.SessionID
		}
		if body.TranscriptPath != "" {
			sessForPath := body.SessionID
			if sessForPath == "" {
				sessForPath = a.LastConversationID
			}
			if validPath, ok := validateClaudeTranscriptPath(body.TranscriptPath, sessForPath); ok {
				a.LastTranscriptPath = validPath
			}
		}
		a.LastSessionDay = workday
		a.LastActivityAt = now.Unix()
		if body.ContextTokens > 0 {
			a.ContextTokens = body.ContextTokens
		}
		if body.ContextSource != "" {
			a.ContextSource = body.ContextSource
		}
		if body.TotalTokensIn > 0 {
			a.TotalTokensIn = body.TotalTokensIn
		}
		if body.TotalTokensOut > 0 {
			a.TotalTokensOut = body.TotalTokensOut
		}
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if oldTelemetryConv != "" {
		s.log.Info("agent.conversation_replaced", "agent", l.AgentID, "old_conversation_id", oldTelemetryConv, "new_conversation_id", body.SessionID, "via", "telemetry")
	}
	if !body.SkipIdle {
		s.setAgentLiveState(r.Context(), l.AgentID, "idle", "", false)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) snapshotAgentRAMAsync(agents []store.Agent) map[string]int {
	s.ramCacheMu.Lock()
	cached := make(map[string]int, len(s.ramCacheMB))
	for k, v := range s.ramCacheMB {
		cached[k] = v
	}
	stale := s.ramCacheAt.IsZero() || time.Since(s.ramCacheAt) > 30*time.Second
	shouldTrigger := stale && !s.ramSampling
	if shouldTrigger {
		s.ramSampling = true
	}
	s.ramCacheMu.Unlock()

	if shouldTrigger {
		type target struct {
			id  string
			ref string
		}
		var targets []target
		for _, a := range agents {
			if a.Status == "online" {
				if ref := s.getTerminal(a.ID); ref != "" {
					targets = append(targets, target{id: a.ID, ref: ref})
				}
			}
		}
		go func() {
			next := make(map[string]int, len(targets))
			if ctrl, ok := s.launcher.(launcher.Controller); ok {
				for _, t := range targets {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					if info, err := ctrl.Inspect(ctx, t.ref); err == nil && info.PID > 0 {
						next[t.id] = ondemand.SampleProcessTreeRAMMB(info.PID)
					}
					cancel()
				}
			}
			s.ramCacheMu.Lock()
			s.ramCacheMB = next
			s.ramCacheAt = time.Now()
			s.ramSampling = false
			s.ramCacheMu.Unlock()
		}()
	}
	return cached
}

func (s *Server) handleCost(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	agents, err := s.store.ListAgents("")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ramByAgent := s.snapshotAgentRAMAsync(agents)
	now := time.Now()
	cutoff := s.dayEndCutoff()
	var liveCount, sleepingCount, totalRAM int
	var totalCtx int64
	type modelAgg struct {
		Model          string `json:"model"`
		Effort         string `json:"effort"`
		Agents         int    `json:"agents"`
		LiveAgents     int    `json:"live_agents"`
		ContextTokens  int64  `json:"context_tokens"`
		TotalTokensIn  int64  `json:"total_tokens_in"`
		TotalTokensOut int64  `json:"total_tokens_out"`
		SkipIdle       bool   `json:"skip_idle"`
	}
	byModelMap := map[string]*modelAgg{}
	rows := make([]map[string]any, 0, len(agents))
	for _, a := range agents {
		ramMB := 0
		if a.Status == "online" {
			liveCount++
			ramMB = ramByAgent[a.ID]
			totalRAM += ramMB
			totalCtx += a.ContextTokens
		} else {
			sleepingCount++
		}
		mLabel := a.Model
		if mLabel == "" {
			mLabel = a.CLIKind + " (default)"
		}
		eLabel := a.Effort
		if eLabel == "" {
			eLabel = "default"
		}
		aggKey := mLabel + "|" + eLabel
		agg := byModelMap[aggKey]
		if agg == nil {
			agg = &modelAgg{Model: mLabel, Effort: eLabel}
			byModelMap[aggKey] = agg
		}
		agg.Agents++
		if a.Status == "online" {
			agg.LiveAgents++
		}
		agg.ContextTokens += a.ContextTokens
		agg.TotalTokensIn += a.TotalTokensIn
		agg.TotalTokensOut += a.TotalTokensOut

		rows = append(rows, map[string]any{
			"agent_id":             a.ID,
			"canonical_name":       a.CanonicalName,
			"space":                a.Space,
			"run_style":            a.RunStyle,
			"status":               a.Status,
			"cli_kind":             a.CLIKind,
			"model":                a.Model,
			"effort":               a.Effort,
			"ram_mb":               ramMB,
			"context_tokens":       a.ContextTokens,
			"context_source":       a.ContextSource,
			"context_limit_tokens": a.ContextLimitTokens,
			"recommended_mode":     ondemand.ChooseLaunchMode(a, now, cutoff, false),
			"total_tokens_in":      a.TotalTokensIn,
			"total_tokens_out":     a.TotalTokensOut,
			"last_session_day":     a.LastSessionDay,
		})
	}
	byModel := make([]modelAgg, 0, len(byModelMap))
	for _, v := range byModelMap {
		byModel = append(byModel, *v)
	}
	avgRAM := 220
	if liveCount > 0 && totalRAM > 0 {
		avgRAM = totalRAM / liveCount
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"live_agents":            liveCount,
		"sleeping_agents":        sleepingCount,
		"max_live_agents":        s.maxLiveAgents(),
		"day_end_cutoff":         cutoff,
		"total_ram_mb":           totalRAM,
		"estimated_saved_ram_mb": sleepingCount * avgRAM,
		"total_context_tokens":   totalCtx,
		"by_model":               byModel,
		"agents":                 rows,
	})
}

func (s *Server) handleListPipelines(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	list, err := s.store.ListPipelines()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pipelines": nonNil(list)})
}

func (s *Server) handleCreatePipeline(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var p store.Pipeline
	if err := readJSON(r, &p); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(p.Name) == "" || len(p.Steps) == 0 {
		writeErr(w, http.StatusBadRequest, "name and at least one step are required")
		return
	}
	created, err := s.store.CreatePipeline(r.Context(), p)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleRunPipeline(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		Input string `json:"input"`
	}
	_ = readJSON(r, &body)
	run, err := s.pipelines.StartRun(r.Context(), r.PathValue("id"), body.Input)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, run)
}

func (s *Server) handleListPipelineRuns(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	runs, err := s.store.ListPipelineRuns(r.URL.Query().Get("pipeline_id"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": nonNil(runs)})
}

// ondemand.Actions implementation on Server.
func (s *Server) IsAgentBusy(ctx context.Context, agentID string) bool {
	ref := s.getTerminal(agentID)
	if ref == "" {
		return false
	}
	if ctrl, ok := s.launcher.(launcher.Controller); ok {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if info, err := ctrl.Inspect(cctx, ref); err == nil {
			return info.Status == "working"
		}
	}
	return false
}

func (s *Server) WakeAgent(ctx context.Context, agentID string) error {
	_, err := s.StartAgent(ctx, agentID, false, false)
	return err
}

func (s *Server) SleepAgentScheduled(ctx context.Context, agentID, reason string) error {
	a, err := s.store.GetAgent(agentID)
	if err != nil {
		return err
	}
	// Per design: ask for agent-written handoff only when next start will be fresh.
	if ondemand.NeedsAgentHandoff(a, reason, time.Now(), s.dayEndCutoff()) {
		if ref := s.getTerminal(agentID); ref != "" {
			if waker, ok := s.launcher.(launcher.Waker); ok {
				prompt := "[Crewbell] Workday sleep requested (" + reason + "). Summarize your key decisions, current state, and next steps, then call your Crewbell sleep tool with handoff=..."
				cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				_ = waker.Send(cctx, ref, prompt)
				cancel()
				// Wait briefly for agent to call sleep(handoff=...) before falling back to snapshot.
				deadline := time.Now().Add(90 * time.Second)
				for time.Now().Before(deadline) {
					if cur, err := s.store.GetAgent(agentID); err == nil && cur.Status == "sleeping" {
						return nil
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(3 * time.Second):
					}
				}
			}
		}
	}
	return s.SleepAgent(ctx, agentID, reason, "")
}

func (s *Server) isInWakeQueue(agentID string) bool {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	for _, id := range s.wakeQueue {
		if id == agentID {
			return true
		}
	}
	return false
}

// FIFO wake queue helpers for max_live_agents cap.
func (s *Server) enqueueWake(agentID string) {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	for _, id := range s.wakeQueue {
		if id == agentID {
			return
		}
	}
	s.wakeQueue = append(s.wakeQueue, agentID)
}

func (s *Server) promoteWakeQueue(ctx context.Context) {
	for s.countLiveAgents() < s.maxLiveAgents() {
		s.termMu.Lock()
		if len(s.wakeQueue) == 0 {
			s.termMu.Unlock()
			return
		}
		nextID := s.wakeQueue[0]
		s.wakeQueue = s.wakeQueue[1:]
		s.termMu.Unlock()
		res, err := s.StartAgent(ctx, nextID, false, false)
		if err != nil {
			continue
		}
		if st, _ := res["status"].(string); st == "started" || st == "already_online" {
			go s.deliverQueuedAfterFreshStart(nextID)
		}
	}
}

func (s *Server) setFreshLaunch(agentID string, fresh bool) {
	s.termMu.Lock()
	if fresh {
		s.freshLaunches[agentID] = true
	} else {
		delete(s.freshLaunches, agentID)
	}
	s.termMu.Unlock()
}

func (s *Server) consumeFreshLaunch(agentID string) bool {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	ok := s.freshLaunches[agentID]
	delete(s.freshLaunches, agentID)
	return ok
}

// SchedulerActions adapts Server to ondemand.Actions.
func (s *Server) SchedulerActions() ondemand.Actions {
	return &serverSchedulerAdapter{s: s}
}

type serverSchedulerAdapter struct{ s *Server }

func (a *serverSchedulerAdapter) IsAgentBusy(ctx context.Context, id string) bool {
	return a.s.IsAgentBusy(ctx, id)
}
func (a *serverSchedulerAdapter) SleepAgent(ctx context.Context, id, reason string) error {
	return a.s.SleepAgentScheduled(ctx, id, reason)
}
func (a *serverSchedulerAdapter) WakeAgent(ctx context.Context, id string) error {
	return a.s.WakeAgent(ctx, id)
}
