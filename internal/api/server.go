package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/identity"
	"github.com/crewbell/crewbell/internal/mcp"
	"github.com/crewbell/crewbell/internal/store"
	"github.com/crewbell/crewbell/internal/version"
)

// Server exposes Crewbell's versioned /v1 REST + SSE + MCP HTTP endpoints.
type Server struct {
	store     *store.Store
	identity  *identity.Manager
	broker    *delivery.Broker
	mcp       *mcp.Server
	log       *events.Logger
	startedAt time.Time
	mux       *http.ServeMux
}

func New(st *store.Store, log *events.Logger) *Server {
	mgr := identity.NewManager(st)
	broker := delivery.NewBroker(st, log)
	mgr.OnFence(broker.Fence)
	s := &Server{
		store:     st,
		identity:  mgr,
		broker:    broker,
		mcp:       mcp.New(st),
		log:       log,
		startedAt: time.Now(),
		mux:       http.NewServeMux(),
	}
	s.routes()
	s.routesM2()
	s.routesM3()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Crewbell-Protocol", strconv.Itoa(version.ProtocolVersion))
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /v1/status", s.handleStatus)
	s.mux.HandleFunc("GET /v1/spaces", s.handleListSpaces)
	s.mux.HandleFunc("POST /v1/spaces", s.handleUpsertSpace)
	s.mux.HandleFunc("GET /v1/agents", s.handleListAgents)
	s.mux.HandleFunc("POST /v1/agents", s.handleCreateAgent)
	s.mux.HandleFunc("GET /v1/tasks", s.handleListTasks)
	s.mux.HandleFunc("POST /v1/tasks", s.handleCreateTask)
	s.mux.HandleFunc("GET /v1/rules", s.handleListRules)
	s.mux.HandleFunc("POST /v1/rules", s.handleCreateRule)
	s.mux.HandleFunc("GET /v1/inbox", s.handleListInbox)
	s.mux.HandleFunc("POST /v1/inbox/{id}/resolve", s.handleResolveInbox)
	s.mux.HandleFunc("POST /v1/mcp", s.handleMCP)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"name":     "crewbell",
		"version":  version.Version,
		"protocol": version.ProtocolVersion,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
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

func (s *Server) handleListSpaces(w http.ResponseWriter, _ *http.Request) {
	list, err := s.store.ListSpaces()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"spaces": nonNil(list)})
}

func (s *Server) handleUpsertSpace(w http.ResponseWriter, r *http.Request) {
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
	list, err := s.store.ListAgents(r.URL.Query().Get("space"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": nonNil(list)})
}

func (s *Server) handleCreateAgent(w http.ResponseWriter, r *http.Request) {
	var a store.Agent
	if err := readJSON(r, &a); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(a.CanonicalName) == "" {
		writeErr(w, http.StatusBadRequest, "canonical_name is required")
		return
	}
	created, err := s.store.CreateAgent(r.Context(), a)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("agent.create", "agent", created.ID, "name", created.CanonicalName, "space", created.Space)
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListTasks(r.URL.Query().Get("space"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": nonNil(list)})
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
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
	onlyActive := r.URL.Query().Get("active") == "1"
	list, err := s.store.ListRules(r.URL.Query().Get("space"), onlyActive)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": nonNil(list)})
}

func (s *Server) handleCreateRule(w http.ResponseWriter, r *http.Request) {
	var rule store.Rule
	if err := readJSON(r, &rule); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(rule.Text) == "" {
		writeErr(w, http.StatusBadRequest, "text is required")
		return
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
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "open"
	}
	list, err := s.store.ListInbox(status)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": nonNil(list)})
}

func (s *Server) handleResolveInbox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Resolution string `json:"resolution"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	resolved, err := s.store.ResolveInboxItem(r.Context(), id, body.Resolution)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "inbox item not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("inbox.resolve", "item", resolved.ID, "resolution", resolved.Resolution)
	writeJSON(w, http.StatusOK, resolved)
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	agentID := strings.TrimSpace(r.Header.Get("X-Crewbell-Agent"))
	out, ok := s.mcp.HandleRequest(r.Context(), agentID, body)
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
