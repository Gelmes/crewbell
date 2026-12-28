package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/crewbell/crewbell/internal/store"
	"github.com/crewbell/crewbell/internal/workflows"
)

func (s *Server) routesWorkflows() {
	s.mux.HandleFunc("GET /v1/workflows", s.handleListWorkflows)
	s.mux.HandleFunc("POST /v1/workflows", s.handleSaveWorkflow)
	s.mux.HandleFunc("POST /v1/workflows/propose", s.handleProposeWorkflow)
	s.mux.HandleFunc("GET /v1/workflows/{id}", s.handleGetWorkflow)
	s.mux.HandleFunc("PUT /v1/workflows/{id}", s.handleUpdateWorkflow)
	s.mux.HandleFunc("POST /v1/workflows/{id}/approve", s.handleApproveWorkflow)
	s.mux.HandleFunc("GET /v1/workflows/{id}/revisions", s.handleListWorkflowRevisions)
	s.mux.HandleFunc("POST /v1/workflows/{id}/revert", s.handleRevertWorkflow)
	s.mux.HandleFunc("POST /v1/workflows/{id}/run", s.handleRunWorkflow)
	s.mux.HandleFunc("GET /v1/workflow-runs", s.handleListWorkflowRuns)
	s.mux.HandleFunc("GET /v1/workflow-runs/{runId}/nodes/{nodeId}/inspect", s.handleInspectWorkflowNode)
	s.mux.HandleFunc("GET /v1/org", s.handleOrgChart)
}

func (s *Server) handleListWorkflows(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	list, err := s.workflows.ListWorkflows()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"workflows": nonNil(list)})
}

func (s *Server) handleGetWorkflow(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	wf, err := s.workflows.GetWorkflow(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "workflow not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, wf)
}

func (s *Server) handleSaveWorkflow(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var wf workflows.Workflow
	if err := readJSON(r, &wf); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, err := s.workflows.SaveWorkflow(r.Context(), wf, "owner")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, saved)
}

func (s *Server) handleUpdateWorkflow(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var wf workflows.Workflow
	if err := readJSON(r, &wf); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	wf.ID = r.PathValue("id")
	saved, err := s.workflows.SaveWorkflow(r.Context(), wf, "owner")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	revs, _ := s.workflows.ListRevisions(saved.ID)
	diff := ""
	if len(revs) >= 2 {
		diff = workflows.UnifiedDiff(revs[1].SnapshotText, revs[0].SnapshotText)
	}
	writeJSON(w, http.StatusOK, map[string]any{"workflow": saved, "diff": diff})
}

// handleProposeWorkflow lets an agent propose a dynamic workflow graph; always requires owner Inbox approval.
func (s *Server) handleProposeWorkflow(w http.ResponseWriter, r *http.Request) {
	by := "user"
	if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		l, ok := s.authLaunch(w, r)
		if !ok {
			return
		}
		by = l.AgentID
	} else if !s.auth.IsOwner(r) {
		writeErr(w, http.StatusUnauthorized, "launch token or owner auth required")
		return
	}
	var wf workflows.Workflow
	if err := readJSON(r, &wf); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	wf.Kind = "dynamic"
	saved, err := s.workflows.SaveWorkflow(r.Context(), wf, "")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, _ := json.Marshal(map[string]any{"workflow_id": saved.ID, "sha256": saved.ContentSHA256})
	it, err := s.store.CreateInboxItem(r.Context(), store.InboxItem{
		Kind:        "workflow_proposal",
		AgentID:     by,
		Space:       saved.Space,
		RefID:       saved.ID,
		Title:       fmt.Sprintf("Approve dynamic workflow: %s (%d steps)", saved.Name, len(saved.Nodes)),
		Body:        fmt.Sprintf("Proposed by %s. Saved to %s (pending approval).", by, saved.FilePath),
		PayloadJSON: string(raw),
		Options:     []string{"Approve Workflow", "Deny"},
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"workflow": saved, "inbox_id": it.ID, "status": "pending_approval"})
}

func (s *Server) handleApproveWorkflow(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	wf, err := s.workflows.ApproveWorkflow(r.Context(), r.PathValue("id"), "owner")
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "workflow not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, wf)
}

func (s *Server) handleListWorkflowRevisions(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	revs, err := s.workflows.ListRevisions(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	diff := ""
	if len(revs) >= 2 {
		diff = workflows.UnifiedDiff(revs[1].SnapshotText, revs[0].SnapshotText)
	}
	writeJSON(w, http.StatusOK, map[string]any{"revisions": nonNil(revs), "latest_diff": diff})
}

func (s *Server) handleRevertWorkflow(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		Version int `json:"version"`
	}
	if err := readJSON(r, &body); err != nil || body.Version <= 0 {
		writeErr(w, http.StatusBadRequest, "version > 0 is required")
		return
	}
	wf, err := s.workflows.RevertWorkflow(r.Context(), r.PathValue("id"), body.Version, "owner")
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "revision not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, wf)
}

func (s *Server) handleRunWorkflow(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		Input map[string]string `json:"input"`
	}
	_ = readJSON(r, &body)
	run, err := s.workflows.StartRun(r.Context(), r.PathValue("id"), body.Input)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "workflow not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, run)
}

func (s *Server) handleListWorkflowRuns(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	runs, err := s.workflows.ListRuns(r.URL.Query().Get("workflow_id"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": nonNil(runs)})
}

func (s *Server) handleInspectWorkflowNode(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	info, err := s.workflows.InspectNode(r.PathValue("runId"), r.PathValue("nodeId"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "run or node not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
}

// handleOrgChart returns the "Who" view over spaces, leads, members/workers, and their workflow step assignments.
func (s *Server) handleOrgChart(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	spaces, _ := s.store.ListSpaces()
	agents, _ := s.store.ListAgents("")
	wfs, _ := s.workflows.ListWorkflows()

	type stepRef struct {
		WorkflowID   string `json:"workflow_id"`
		WorkflowName string `json:"workflow_name"`
		NodeID       string `json:"node_id"`
		NodeName     string `json:"node_name"`
	}
	stepsByAgent := map[string][]stepRef{}
	for _, wf := range wfs {
		for _, n := range wf.Nodes {
			if n.Type != "" && n.Type != "agent" {
				continue
			}
			for _, a := range agents {
				if (n.Agent != "" && (a.ID == n.Agent || strings.EqualFold(a.CanonicalName, n.Agent))) ||
					(n.Agent == "" && n.Role != "" && strings.EqualFold(a.Space, wf.Space) && strings.EqualFold(a.Role, n.Role)) {
					stepsByAgent[a.ID] = append(stepsByAgent[a.ID], stepRef{
						WorkflowID: wf.ID, WorkflowName: wf.Name, NodeID: n.ID, NodeName: n.Name,
					})
				}
			}
		}
	}

	spaceLead := map[string]string{}
	spaceSet := map[string]bool{}
	for _, sp := range spaces {
		spaceSet[sp.Name] = true
		spaceLead[sp.Name] = sp.LeadAgent
	}
	for _, a := range agents {
		spaceSet[a.Space] = true
	}

	var out []map[string]any
	for spName := range spaceSet {
		leadRef := spaceLead[spName]
		var lead any
		var members []map[string]any
		for _, a := range agents {
			if a.Space != spName {
				continue
			}
			card := map[string]any{
				"id":             a.ID,
				"canonical_name": a.CanonicalName,
				"avatar_url":     a.AvatarURL,
				"role":           a.Role,
				"cli_kind":       a.CLIKind,
				"model":          a.Model,
				"effort":         a.Effort,
				"status":         a.Status,
				"is_worker":      a.IsWorker,
				"hired_by":       a.HiredBy,
				"workflow_steps": nonNil(stepsByAgent[a.ID]),
			}
			if leadRef != "" && (a.ID == leadRef || strings.EqualFold(a.CanonicalName, leadRef)) {
				lead = card
			} else {
				members = append(members, card)
			}
		}
		out = append(out, map[string]any{
			"space":   spName,
			"lead":    lead,
			"members": nonNil(members),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"spaces": nonNil(out)})
}
