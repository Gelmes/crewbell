package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/embed"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/identity"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/mcp"
	"github.com/crewbell/crewbell/internal/pipelines"
	"github.com/crewbell/crewbell/internal/schedules"
	"github.com/crewbell/crewbell/internal/store"
	"github.com/crewbell/crewbell/internal/version"
	"github.com/crewbell/crewbell/internal/webpush"
	"github.com/crewbell/crewbell/internal/workflows"
)

// Server exposes Crewbell's versioned /v1 REST + SSE + MCP HTTP endpoints.
type Server struct {
	store                     *store.Store
	identity                  *identity.Manager
	broker                    *delivery.Broker
	mcp                       *mcp.Server
	pipelines                 *pipelines.Runner
	workflows                 *workflows.Manager
	schedules                 *schedules.Runner
	auth                      *AuthGuard
	launcher                  launcher.Backend
	baseURL                   string
	homeDir                   string
	hubIDVal                  string
	termMu                    sync.Mutex
	terminals                 map[string]string // agent_id -> terminal_ref
	stoppingAgents            map[string]bool   // agent_id -> true while SleepAgent is stopping its terminal
	startMuMapMu              sync.Mutex
	startLocks                map[string]*sync.Mutex // per-agent lock serializing StartAgent
	inboxResolveMu            sync.Mutex
	inboxResolveLocks         map[string]*sync.Mutex // per-item lock serializing inbox resolution + actions
	freshLaunches             map[string]bool        // agent_id -> inject Start Context Pack on next SessionStart
	turnCtxHash               map[string]string      // "agent_id:gen" -> sha256 of last injected turn context
	turnRulesHash             map[string]string      // "agent_id:gen" -> sha256 of last injected full active rules
	wakeQueue                 []string               // FIFO wake queue when max_live_agents cap is reached
	wakeMu                    sync.Mutex
	agentSendMu               map[string]*sync.Mutex   // agent_id -> serializes check + send + markWakeDelivered
	pendingWakes              map[string][]pendingWake // agent_id -> waiting messages to deliver once ready
	stuckRecoverAttempts      map[string]int           // msg_id -> number of RecoverStuckWakes attempts (capped at 3)
	wakeDelivered             map[string]bool          // msg_id -> already delivered or uncertain (never re-type)
	recoveryWatchers          map[string]string        // agent_id -> terminal_ref being watched
	launchReady               map[string]bool          // "agent_id:gen" -> true once this launch has been ready (idle/done/auth hook)
	schedMsgMap               map[string]string        // msg_id -> schedule_id (only from scheduler)
	wakeTimeoutDur            time.Duration            // optional override for tests
	recoveryPollDur           time.Duration            // optional override for tests
	launchTimeoutDur          time.Duration            // optional override for tests (default 30s)
	allowTempFileRootsForTest bool                     // test-only hook so t.TempDir() under AppData\Local\Temp can be used in unit tests
	pairMu                    sync.Mutex
	pairCodes                 map[string]pairCodeEntry
	pushMu                    sync.Mutex
	pushExpiredMu             sync.Mutex
	pushSender                *webpush.Sender
	webauthnMu                sync.Mutex
	waChallenges              map[string]webAuthnChallengeEntry
	mirrorMu                  sync.Mutex
	mirrorMisses              map[string]int
	peerlinkProbeFn           func() bool // optional test override for :7899 reachability
	embedMu                   sync.Mutex
	embedder                  embed.Embedder
	ramCacheMu                sync.Mutex
	ramCacheMB                map[string]int // agent_id -> last sampled process tree RAM MB
	ramCacheAt                time.Time
	ramSampling               bool
	blockedMu                 sync.Mutex
	blockedSince              map[string]*blockedAgentState // agent_id -> continuous blocked-question tracking
	blockedAlertDelay         time.Duration                 // optional override for tests (default 60s)
	blockedNowFn              func() time.Time              // optional override for tests
	liveMu                    sync.Mutex
	liveState                 map[string]*agentLiveEntry // agent_id -> live working/waiting/idle/sleeping state
	liveNowFn                 func() time.Time           // optional override for tests
	convCacheMu               sync.Mutex
	convCache                 map[string]*claudeFileCache // file path -> incremental parsed JSONL cache
	clientBus                 *clientEventBus
	questions                 *questionManager
	log                       *events.Logger
	startedAt                 time.Time
	onStop                    func()
	mux                       *http.ServeMux
}

func New(st *store.Store, log *events.Logger) *Server {
	return NewWithKey(st, log, "")
}

func NewWithKey(st *store.Store, log *events.Logger, hubKey string) *Server {
	mgr := identity.NewManager(st)
	broker := delivery.NewBroker(st, log)
	mgr.OnFence(broker.Fence)
	s := &Server{
		store:                st,
		identity:             mgr,
		broker:               broker,
		mcp:                  mcp.NewWithServices(st, broker, mgr),
		auth:                 NewAuthGuard(hubKey),
		terminals:            make(map[string]string),
		stoppingAgents:       make(map[string]bool),
		startLocks:           make(map[string]*sync.Mutex),
		inboxResolveLocks:    make(map[string]*sync.Mutex),
		freshLaunches:        make(map[string]bool),
		turnCtxHash:          make(map[string]string),
		turnRulesHash:        make(map[string]string),
		pendingWakes:         make(map[string][]pendingWake),
		stuckRecoverAttempts: make(map[string]int),
		wakeDelivered:        make(map[string]bool),
		recoveryWatchers:     make(map[string]string),
		launchReady:          make(map[string]bool),
		schedMsgMap:          make(map[string]string),
		pairCodes:            make(map[string]pairCodeEntry),
		waChallenges:         make(map[string]webAuthnChallengeEntry),
		blockedSince:         make(map[string]*blockedAgentState),
		liveState:            make(map[string]*agentLiveEntry),
		convCache:            make(map[string]*claudeFileCache),
		clientBus:            newClientEventBus(),
		questions:            newQuestionManager(),
		log:                  log,
		startedAt:            time.Now(),
		mux:                  http.NewServeMux(),
	}
	s.auth.SetStore(st)
	// Single choke-point hooks: every InboxItem create/resolve and every Broker message
	// (including agent-created questions, spawns, workflows, schedules, and messages to user)
	// immediately fans out to /v1/client/events SSE subscribers.
	st.OnInboxChanged(func(it store.InboxItem) {
		if !isOwnerOnlyInboxKind(it.Kind) {
			s.clientBus.Publish("inbox", it.ID, formatClientInboxItem(it))
		}
		s.dispatchInboxPush(it)
	})
	broker.OnMessage(func(m delivery.Message) {
		s.clientBus.Publish("message", m.ID, m)
	})
	s.pipelines = pipelines.NewRunner(st, broker, log, pipelines.Hooks{
		EnsureRunning: func(ctx context.Context, agentID string) error {
			_, err := s.StartAgent(ctx, agentID, false, false)
			return err
		},
		SleepOneShot: func(ctx context.Context, agentID string) error {
			return s.SleepAgentScheduled(ctx, agentID, "one_shot")
		},
	})
	s.workflows = workflows.NewManager(st, broker, log, "", workflows.Hooks{
		EnsureRunning: func(ctx context.Context, agentID string) (string, error) {
			res, err := s.StartAgent(ctx, agentID, false, false)
			if err != nil {
				return "", err
			}
			st, _ := res["status"].(string)
			return st, nil
		},
	})
	s.schedules = schedules.NewRunner(st, broker, log, schedules.Hooks{
		EnsureRunning: func(ctx context.Context, agentID string) error {
			_, err := s.StartAgent(ctx, agentID, false, false)
			return err
		},
		HasWaker: func() bool {
			_, ok := s.launcher.(launcher.Waker)
			return ok
		},
	})
	s.mcp.OnTaskUpdate(func(ctx context.Context, t store.Task) {
		s.pipelines.OnTaskUpdated(ctx, t)
		note := ""
		if len(t.Notes) > 0 {
			note = t.Notes[len(t.Notes)-1].Text
		}
		s.workflows.OnTaskUpdated(ctx, t.ID, t.Status, note)
		s.clientBus.Publish("update", t.ID, map[string]any{"kind": "task", "task": t})
	})
	s.mcp.OnAgentSleep(func(ctx context.Context, agentID, handoff string) {
		_ = s.SleepAgent(ctx, agentID, "agent_sleep", handoff)
	})
	s.mcp.OnClearContext(func(ctx context.Context, agentID, notes string) {
		_ = s.SleepAgent(ctx, agentID, "clear_context", notes)
		_, _ = s.StartAgent(ctx, agentID, true, true)
	})
	s.routes()
	s.routesM2()
	s.routesM3()
	s.routesSpawns()
	s.routesOnDemand()
	s.routesWorkflows()
	s.routesTerminal()
	s.routesClient()
	s.routesQuestions()
	s.routesLiveState()
	s.routesPush()
	s.routesWebAuthn()
	s.routesInboxAsk()
	s.routesInboxHistory()
	s.routesSchedules()
	s.routesAvatars()
	s.routesFiles()
	s.reconcileStaleSchedulesOnStartup()
	s.hubIDVal = s.ensureHubID(context.Background())
	return s
}

func (s *Server) ensureHubID(ctx context.Context) string {
	if s.store == nil {
		return randomHex(16)
	}
	if existing := strings.TrimSpace(s.store.GetConfig("hub_id", "")); len(existing) >= 16 {
		return existing
	}
	id := randomHex(16) // 32 random hex chars, never derived from hostname or address
	_ = s.store.SetConfig(ctx, "hub_id", id)
	return id
}

func (s *Server) hubID() string {
	if s.hubIDVal != "" {
		return s.hubIDVal
	}
	s.hubIDVal = s.ensureHubID(context.Background())
	return s.hubIDVal
}

func (s *Server) HubKey() string        { return s.auth.HubKey() }
func (s *Server) OnShutdown(fn func())  { s.onStop = fn }
func (s *Server) SetHomeDir(dir string) { s.homeDir = dir; s.workflows.SetHomeDir(dir) }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Crewbell-Protocol", strconv.Itoa(version.ProtocolVersion))
	if !s.auth.CheckTransport(w, r) {
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) requireOwner(w http.ResponseWriter, r *http.Request) bool {
	if !s.auth.IsOwner(r) {
		writeErr(w, http.StatusUnauthorized, "owner authentication required — run 'crewbell web' to sign in")
		return false
	}
	return true
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /v1/health", s.handleHealth)
	s.mux.HandleFunc("POST /v1/auth/link", s.handleMintLoginLink)
	s.mux.HandleFunc("GET /auth/login", s.handleRedeemLoginLink)
	s.mux.HandleFunc("POST /v1/shutdown", s.handleShutdown)
	s.mux.HandleFunc("GET /v1/status", s.handleStatus)
	s.mux.HandleFunc("GET /v1/spaces", s.handleListSpaces)
	s.mux.HandleFunc("POST /v1/spaces", s.handleUpsertSpace)
	s.mux.HandleFunc("GET /v1/agents", s.handleListAgents)
	s.mux.HandleFunc("POST /v1/agents", s.handleCreateAgent)
	s.mux.HandleFunc("GET /v1/tasks", s.handleListTasks)
	s.mux.HandleFunc("POST /v1/tasks", s.handleCreateTask)
	s.mux.HandleFunc("GET /v1/rules", s.handleListRules)
	s.mux.HandleFunc("POST /v1/rules", s.handleCreateRule)
	s.registerRuleRoutes()
	s.mux.HandleFunc("GET /v1/inbox", s.handleListInbox)
	s.mux.HandleFunc("POST /v1/inbox/adopt-peerlink", s.handleAdoptPeerlinkInbox)
	s.mux.HandleFunc("POST /v1/inbox/{id}/resolve", s.handleResolveInbox)
	s.mux.HandleFunc("POST /v1/mcp", s.handleMCP)
}

func (s *Server) handleMintLoginLink(w http.ResponseWriter, r *http.Request) {
	if !s.auth.IsHubKey(r) {
		writeErr(w, http.StatusUnauthorized, "hub key required")
		return
	}
	tok := s.auth.MintOneTimeLink()
	writeJSON(w, http.StatusOK, map[string]any{"token": tok, "path": "/auth/login?token=" + tok})
}

func (s *Server) handleRedeemLoginLink(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimSpace(r.URL.Query().Get("token"))
	sess, ok := s.auth.RedeemOneTimeLink(tok)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "invalid or expired sign-in link")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sess,
		Path:     "/",
		MaxAge:   int(sessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if !s.auth.IsHubKey(r) {
		writeErr(w, http.StatusUnauthorized, "hub key required")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	if s.onStop != nil {
		go s.onStop()
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"name":     "crewbell",
		"version":  version.Version,
		"build":    version.BuildID(),
		"protocol": version.ProtocolVersion,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	agents, _ := s.store.ListAgents("")
	inbox, _ := s.store.ListInbox("open")
	tasks, _ := s.store.ListTasks("")
	writeJSON(w, http.StatusOK, map[string]any{
		"version":    version.Version,
		"protocol":   version.ProtocolVersion,
		"uptime_s":   int64(time.Since(s.startedAt).Seconds()),
		"agents":     len(agents),
		"inbox_open": len(inbox),
		"tasks":      len(tasks),
	})
}

func (s *Server) handleListSpaces(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	list, err := s.store.ListSpaces()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"spaces": nonNil(list)})
}

func (s *Server) handleUpsertSpace(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var sp store.Space
	if err := readJSON(r, &sp); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.store.UpsertSpace(r.Context(), sp); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("space.upsert", "space", sp.Name, "lead", sp.LeadAgent)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "space": sp.Name})
}

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	list, err := s.store.ListAgents(r.URL.Query().Get("space"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.enrichAgentsLiveState(list)
	writeJSON(w, http.StatusOK, map[string]any{"agents": nonNil(list)})
}

func (s *Server) handleCreateAgent(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		store.Agent
		Avatar string `json:"avatar"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	if err := dec.Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a := body.Agent
	if strings.TrimSpace(a.CanonicalName) == "" {
		writeErr(w, http.StatusBadRequest, "canonical_name is required")
		return
	}
	var avatarBytes []byte
	if strings.TrimSpace(body.Avatar) != "" {
		var err error
		avatarBytes, _, err = store.DecodeAvatarInput(body.Avatar)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	pm := strings.ToLower(strings.TrimSpace(a.PermissionMode))
	if pm == "" {
		pm = "ask"
	}
	if pm != "ask" && pm != "full_auto" {
		writeErr(w, http.StatusBadRequest, "invalid permission_mode (ask|full_auto)")
		return
	}
	a.PermissionMode = pm
	created, err := s.store.CreateAgent(r.Context(), a)
	if errors.Is(err, store.ErrNameTaken) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(avatarBytes) > 0 {
		if withAv, avErr := s.store.SetAgentAvatar(r.Context(), created.ID, avatarBytes); avErr == nil {
			created = withAv
		}
	}
	s.log.Info("agent.create", "agent", created.ID, "name", created.CanonicalName, "space", created.Space)
	if created.PermissionMode == "full_auto" {
		s.log.Info("agent.permission_mode", "agent", created.ID, "name", created.CanonicalName, "from", "ask", "to", "full_auto", "actor", "owner")
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	list, err := s.store.ListTasks(r.URL.Query().Get("space"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": nonNil(list)})
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var t store.Task
	if err := readJSON(r, &t); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(t.Title) == "" {
		writeErr(w, http.StatusBadRequest, "title is required")
		return
	}
	created, err := s.store.CreateTask(r.Context(), t)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("task.create", "task", created.ID, "owner", created.OwnerAgentID)
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleListRules(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	space := r.URL.Query().Get("space")
	onlyActive := r.URL.Query().Get("active") == "1"
	includeRemoved := r.URL.Query().Get("include_removed") == "1"
	list, err := s.store.ListRulesWithOptions(space, onlyActive, includeRemoved)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	removedCount := 0
	if all, rerr := s.store.ListRulesWithOptions(space, false, true); rerr == nil {
		for _, rl := range all {
			if rl.RemovedAt > 0 {
				removedCount++
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": nonNil(list), "removed_count": removedCount})
}

func (s *Server) handleCreateRule(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var rule store.Rule
	if err := readJSON(r, &rule); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(rule.Text) == "" {
		writeErr(w, http.StatusBadRequest, "text is required")
		return
	}
	if strings.TrimSpace(rule.Status) == "" {
		rule.Status = "active"
	}
	if strings.TrimSpace(rule.ProposedBy) == "" {
		rule.ProposedBy = "owner"
	}
	created, err := s.store.CreateRule(r.Context(), rule)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("rule.create", "rule", created.ID, "status", created.Status)
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleListInbox(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "open"
	}
	list, err := s.store.ListInbox(status)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": s.enrichInboxItems(list)})
}

func (s *Server) inboxResolveLock(itemID string) *sync.Mutex {
	s.inboxResolveMu.Lock()
	defer s.inboxResolveMu.Unlock()
	mu, ok := s.inboxResolveLocks[itemID]
	if !ok {
		mu = &sync.Mutex{}
		s.inboxResolveLocks[itemID] = mu
	}
	return mu
}

type inboxResolveRequest struct {
	Resolution string `json:"resolution"`
	Note       string `json:"note"`
	Typed      bool   `json:"typed"`
}

func (s *Server) handleResolveInbox(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body inboxResolveRequest
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.resolveInboxCommon(w, r, r.PathValue("id"), body, true, false, "owner")
}

// resolveInboxCommon is the single shared resolution path used by both the PC owner
// route (/v1/inbox/{id}/resolve) and the phone/client route (/v1/client/inbox/{id}/resolve).
// It runs all approval side-effects (schedule enable, workflow approval/gate, Start fresh,
// spawn launch) BEFORE closing the card so that if an action fails, the card stays open
// with the failure reason instead of closing silently.
func (s *Server) resolveInboxCommon(w http.ResponseWriter, r *http.Request, id string, body inboxResolveRequest, isOwner, forClient bool, via string) {
	rawRes := strings.TrimSpace(body.Resolution)
	rawNote := strings.TrimSpace(body.Note)
	resText := rawRes
	if rawNote != "" {
		if resText == "" {
			resText = rawNote
		} else {
			resText = resText + "\n\nNote: " + rawNote
		}
	}
	if forClient && resText == "" {
		writeErr(w, http.StatusBadRequest, "resolution is required")
		return
	}
	body.Resolution = resText

	mu := s.inboxResolveLock(id)
	mu.Lock()
	defer mu.Unlock()

	curItem, curErr := s.store.GetInboxItem(id)
	if errors.Is(curErr, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "inbox item not found")
		return
	}
	if curErr != nil {
		writeErr(w, http.StatusInternalServerError, curErr.Error())
		return
	}
	if isBlockedAlertRef(curItem.RefID) && isBlockedCardDisallowedResolution(rawRes) {
		writeErr(w, http.StatusConflict, "Answer this in the terminal; this card cannot approve or deny the command.")
		return
	}
	if !isOwner && isOwnerOnlyInboxKind(curItem.Kind) {
		writeErr(w, http.StatusForbidden, "owner-only approval item cannot be resolved by a remote client")
		return
	}
	if !isOwner && strings.EqualFold(strings.TrimSpace(curItem.Kind), "rule_proposal") {
		writeErr(w, http.StatusForbidden, "proposed rules must be answered on the PC")
		return
	}
	if curItem.Status != "open" {
		itemOut := any(curItem)
		if forClient {
			itemOut = formatClientInboxItem(curItem)
		}
		if strings.EqualFold(strings.TrimSpace(curItem.Resolution), strings.TrimSpace(body.Resolution)) {
			writeJSON(w, http.StatusOK, map[string]any{"item": itemOut, "idempotent": true})
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":          "inbox item already resolved",
			"already_closed": true,
			"item":           itemOut,
			"status":         curItem.Status,
			"resolution":     curItem.Resolution,
		})
		return
	}

	mirrored := false
	sentTo := ""
	var mirrorFallbackMeta *peerlinkMirrorMeta
	if meta, isMir := parsePeerlinkMirrorMeta(curItem.PayloadJSON); isMir {
		if s.peerlinkMirrorEnabled() {
			handled, fwSentTo, fwErr := s.forwardMirroredResolution(r.Context(), curItem, body.Resolution)
			if handled {
				mirrored = true
				sentTo = fwSentTo
				if fwErr != nil {
					writeErr(w, http.StatusBadGateway, fwErr.Error())
					return
				}
			}
		} else {
			// Mirror is off: resolve locally and deliver directly to the released Crewbell agent.
			mirrored = true
			mCopy := meta
			mirrorFallbackMeta = &mCopy
		}
	}

	// If this resolve should deliver a reply to a local Crewbell agent, verify the target BEFORE
	// executing actions or closing the card so a reply with no active agent or space lead is
	// never silently dropped. Exception: pressing a button + note on an agentless system card
	// (push key, passkey, workflow gate) still executes the button and keeps the note on the card.
	var replyMsg *delivery.Message
	var replyTarget *inboxReplyTarget
	sentNote := ""
	if (!mirrored || mirrorFallbackMeta != nil) &&
		shouldDeliverInboxReply(curItem, rawRes, rawNote, body.Typed, mirrorFallbackMeta != nil) {
		t, tErr := s.resolveInboxReplyTarget(curItem, mirrorFallbackMeta)
		if tErr != nil {
			if isButtonWithNoteOnAgentlessCard(curItem, rawRes, rawNote, mirrorFallbackMeta != nil) {
				sentNote = "Saved note on card (no active agent or space lead to notify)"
			} else {
				writeErr(w, http.StatusUnprocessableEntity, tErr.Error())
				return
			}
		} else {
			replyTarget = &t
			m := buildInboxReplyMessage(curItem, body.Resolution, t)
			replyMsg = &m
		}
	}

	// Run the card's approval/start action and closing with a detached context so a
	// phone disconnecting mid-launch cannot abort the launch or leave a stranded agent
	// row behind.
	actionCtx, actionCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 45*time.Second)
	defer actionCancel()

	// Run the card's approval/start action BEFORE closing the card, so any failure
	// leaves the card open with a clear error instead of silently closing it.
	isApproved := strings.HasPrefix(strings.ToLower(strings.TrimSpace(body.Resolution)), "approve")
	if curItem.Kind == "schedule_approval" && isApproved && curItem.RefID != "" {
		if guardErr := s.checkScheduleEnableAllowed(curItem.RefID); guardErr != nil {
			s.log.Warn("schedule.enable_blocked", "schedule", curItem.RefID, "error", guardErr.Error())
			writeErr(w, http.StatusConflict, guardErr.Error())
			return
		}
		if _, uErr := s.store.UpdateSchedule(actionCtx, curItem.RefID, func(sc *store.Schedule) {
			sc.ApprovalStatus = "approved"
			sc.Enabled = true
		}); uErr != nil {
			writeErr(w, http.StatusConflict, uErr.Error())
			return
		}
	}
	if curItem.Kind == "workflow_proposal" && isApproved && curItem.RefID != "" {
		if _, wErr := s.workflows.ApproveWorkflow(actionCtx, curItem.RefID, "owner"); wErr != nil {
			writeErr(w, http.StatusConflict, wErr.Error())
			return
		}
	}
	if curItem.Kind == "rule_proposal" && curItem.RefID != "" {
		lowRes := strings.ToLower(strings.TrimSpace(body.Resolution))
		if isApproved {
			if _, rErr := s.store.UpdateRule(actionCtx, curItem.RefID, func(cur *store.Rule) {
				cur.Status = "active"
			}, "owner"); rErr != nil {
				writeErr(w, http.StatusConflict, rErr.Error())
				return
			}
		} else if strings.HasPrefix(lowRes, "reject") ||
			strings.HasPrefix(lowRes, "deny") ||
			strings.HasPrefix(lowRes, "decline") {
			if _, rErr := s.store.RemoveRule(actionCtx, curItem.RefID, "owner"); rErr != nil && !errors.Is(rErr, store.ErrRuleRemoved) {
				writeErr(w, http.StatusConflict, rErr.Error())
				return
			}
		}
	}
	if curItem.Kind == "workflow_gate" {
		candidate := curItem
		candidate.Resolution = body.Resolution
		if gErr := s.workflows.OnApprovalResolved(actionCtx, candidate); gErr != nil {
			writeErr(w, http.StatusConflict, gErr.Error())
			return
		}
	}
	isStartFresh := curItem.Kind == "resume_missing" && strings.EqualFold(rawRes, "start fresh") && curItem.AgentID != ""
	if isStartFresh {
		if _, startErr := s.StartAgent(actionCtx, curItem.AgentID, true, true); startErr != nil {
			writeErr(w, http.StatusConflict, startErr.Error())
			return
		}
	}
	var extra map[string]any
	if curItem.Kind == "spawn" {
		candidate := curItem
		candidate.Resolution = body.Resolution
		var launchErr error
		extra, launchErr = s.maybeLaunchApprovedSpawn(actionCtx, candidate)
		if launchErr != nil {
			writeErr(w, http.StatusConflict, launchErr.Error())
			return
		}
	}

	resolved, _, err := s.broker.ResolveInboxAndSend(actionCtx, id, body.Resolution, replyMsg, isStartFresh)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "inbox item not found")
		return
	}
	if errors.Is(err, store.ErrAlreadyResolved) {
		itemOut := any(curItem)
		if forClient {
			itemOut = formatClientInboxItem(curItem)
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":          "inbox item already resolved",
			"already_closed": true,
			"item":           itemOut,
			"status":         curItem.Status,
			"resolution":     curItem.Resolution,
		})
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if replyTarget != nil {
		sentTo, sentNote = inboxReplyDisplayTarget(*replyTarget)
	}
	if isStartFresh {
		s.resolveOpenStuckCard(resolved.AgentID, "resolved by Start fresh")
		go s.deliverQueuedAfterFreshStart(resolved.AgentID)
	}
	if resolved.Kind == "push_key_approval" {
		s.handlePushKeyApprovalResolved(r.Context(), resolved)
	}
	if resolved.Kind == "webauthn_approval" {
		s.handleWebAuthnApprovalResolved(r.Context(), resolved)
	}
	s.log.Info("inbox.resolve", "item", resolved.ID, "kind", resolved.Kind, "resolution", resolved.Resolution, "via", via)

	if forClient {
		resp := map[string]any{"item": formatClientInboxItem(resolved)}
		if extra != nil {
			resp["spawn"] = extra
		}
		if sentTo != "" {
			resp["sent_to"] = sentTo
		}
		if sentNote != "" {
			resp["sent_note"] = sentNote
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if extra != nil {
		resp := map[string]any{"item": resolved, "spawn": extra}
		if sentTo != "" {
			resp["sent_to"] = sentTo
		}
		if sentNote != "" {
			resp["sent_note"] = sentNote
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if sentTo != "" || sentNote != "" {
		writeJSON(w, http.StatusOK, struct {
			store.InboxItem
			SentTo   string `json:"sent_to,omitempty"`
			SentNote string `json:"sent_note,omitempty"`
		}{InboxItem: resolved, SentTo: sentTo, SentNote: sentNote})
		return
	}
	writeJSON(w, http.StatusOK, resolved)
}

// SweepExpiredDefaults finds open Inbox items created AFTER this feature was first
// enabled (kv_config "defaults_enabled_at") whose default_at deadline has passed,
// resolves them with their default value, and delivers the default answer to the agent.
// Pre-existing overdue open questions from before the upgrade are left untouched.
func (s *Server) SweepExpiredDefaults(ctx context.Context) int {
	if s.store == nil || s.broker == nil {
		return 0
	}
	now := time.Now().Unix()
	var enabledAt int64
	if raw := strings.TrimSpace(s.store.GetConfig("defaults_enabled_at", "")); raw != "" {
		if v, pErr := strconv.ParseInt(raw, 10, 64); pErr == nil && v > 0 {
			enabledAt = v
		}
	}
	if enabledAt == 0 {
		enabledAt = now
		_ = s.store.SetConfig(ctx, "defaults_enabled_at", strconv.FormatInt(enabledAt, 10))
	}
	openItems, err := s.store.ListInbox("open")
	if err != nil {
		return 0
	}
	applied := 0
	for _, it := range openItems {
		if !strings.EqualFold(strings.TrimSpace(it.Kind), "question") {
			continue
		}
		if it.CreatedAt < enabledAt {
			continue
		}
		if it.DefaultAt <= 0 || it.DefaultAt > now || strings.TrimSpace(it.DefaultValue) == "" {
			continue
		}
		mu := s.inboxResolveLock(it.ID)
		mu.Lock()
		cur, gErr := s.store.GetInboxItem(it.ID)
		if gErr != nil || cur.Status != "open" || !strings.EqualFold(strings.TrimSpace(cur.Kind), "question") || cur.CreatedAt < enabledAt || cur.DefaultAt <= 0 || cur.DefaultAt > now || strings.TrimSpace(cur.DefaultValue) == "" {
			mu.Unlock()
			continue
		}
		defaultVal := strings.TrimSpace(cur.DefaultValue)
		resText := "Default applied: " + defaultVal
		var replyMsg *delivery.Message
		if t, tErr := s.resolveInboxReplyTarget(cur, nil); tErr == nil {
			m := buildInboxDefaultAppliedMessage(cur, defaultVal, t)
			replyMsg = &m
		}
		resolved, _, rErr := s.broker.ResolveInboxAndSend(ctx, cur.ID, resText, replyMsg, false)
		mu.Unlock()
		if rErr != nil {
			continue
		}
		applied++
		s.log.Info("inbox.default_applied", "item", resolved.ID, "agent", resolved.AgentID, "default", cur.DefaultValue)
	}
	return applied
}

// SyncPendingRuleCards ensures every pending, non-removed standing rule has an open
// rule_proposal Inbox card (for example, rules that were already waiting before upgrade).
// Idempotent across restarts: rules that already have an open card get no duplicate.
func (s *Server) SyncPendingRuleCards(ctx context.Context) int {
	if s.store == nil {
		return 0
	}
	rules, err := s.store.ListRules("", false)
	if err != nil {
		return 0
	}
	openItems, err := s.store.ListInbox("open")
	if err != nil {
		return 0
	}
	hasCard := make(map[string]bool, len(openItems))
	for _, it := range openItems {
		if strings.EqualFold(strings.TrimSpace(it.Kind), "rule_proposal") && it.RefID != "" {
			hasCard[it.RefID] = true
		}
	}
	created := 0
	for _, r := range rules {
		if r.Status != "pending" || r.RemovedAt != 0 || hasCard[r.ID] {
			continue
		}
		proposerName := strings.TrimSpace(r.ProposedBy)
		if proposerName != "" {
			if ag, gErr := s.store.GetAgent(proposerName); gErr == nil && strings.TrimSpace(ag.CanonicalName) != "" {
				proposerName = strings.TrimSpace(ag.CanonicalName)
			}
		}
		if proposerName == "" {
			proposerName = "Agent"
		}
		scopeLabel := "all spaces"
		if sp := strings.TrimSpace(r.Space); sp != "" && sp != "*" {
			scopeLabel = "space " + sp
		}
		if _, cErr := s.store.CreateInboxItem(ctx, store.InboxItem{
			Kind:    "rule_proposal",
			AgentID: r.ProposedBy,
			Space:   r.Space,
			RefID:   r.ID,
			Title:   fmt.Sprintf("%s proposed rule %s (%s)", proposerName, r.ID, scopeLabel),
			Body:    r.Text,
			Options: []string{"Approve", "Reject"},
		}); cErr == nil {
			hasCard[r.ID] = true
			created++
		}
	}
	return created
}

func isMCPToolCall(body []byte) bool {
	var req struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
	}
	if json.Unmarshal(body, &req) != nil {
		return false
	}
	return req.ID != nil && req.Method == "tools/call"
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	l, ok := s.authLaunch(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	// Only an actual tool call (tools/call) proves an agent turn is running.
	// Startup/keepalive MCP traffic (initialize, notifications/initialized,
	// tools/list, ping) happens before any turn begins and must NOT promote
	// SessionStart-injected delivered_transport messages to seen_in_turn.
	if isMCPToolCall(body) {
		_ = s.broker.ConfirmTransportSeen(r.Context(), l.AgentID)
		s.settleSeenSchedulesForAgent(l.AgentID)
	}
	out, ok := s.mcp.HandleRequest(r.Context(), l.AgentID, body)
	if !ok {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func readJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 2<<20))
	return dec.Decode(dst)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
