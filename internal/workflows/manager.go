package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/ondemand"
	"github.com/crewbell/crewbell/internal/store"
)

// Hooks connect the workflow engine to the hub's on-demand launcher.
type Hooks struct {
	EnsureRunning func(ctx context.Context, agentID string) (status string, err error)
}

// Manager stores workflows as plain files in <home>/workflows/, tracks hash-bound revisions
// in SQLite, and executes DAG runs with fan-out/fan-in, approval gates, and transparency inspection.
type Manager struct {
	mu      sync.Mutex
	store   *store.Store
	broker  *delivery.Broker
	log     *events.Logger
	hooks   Hooks
	homeDir string
	memDir  string // fallback temp dir when homeDir is empty (e.g. in-memory tests)
}

func NewManager(st *store.Store, broker *delivery.Broker, log *events.Logger, homeDir string, hooks Hooks) *Manager {
	return &Manager{store: st, broker: broker, log: log, homeDir: homeDir, hooks: hooks}
}

func (m *Manager) SetHomeDir(dir string) {
	m.mu.Lock()
	m.homeDir = dir
	m.mu.Unlock()
}

func (m *Manager) workflowsDir() (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	base := m.homeDir
	if base == "" {
		if m.memDir == "" {
			d, err := os.MkdirTemp("", "crewbell-wf-*")
			if err != nil {
				return "", err
			}
			m.memDir = d
		}
		base = m.memDir
	}
	dir := filepath.Join(base, "workflows")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// SaveWorkflow validates, writes the plain file to <home>/workflows/<id>.json,
// and records a revision snapshot in SQLite.
func (m *Manager) SaveWorkflow(ctx context.Context, wf Workflow, approvedBy string) (Workflow, error) {
	if wf.ID == "" {
		wf.ID = SanitizeID(wf.Name)
	} else {
		wf.ID = SanitizeID(wf.ID)
	}
	if wf.Space == "" {
		wf.Space = "default"
	}
	if wf.Kind == "" {
		wf.Kind = "known"
	}
	if wf.RunConcurrency == "" {
		wf.RunConcurrency = "serial"
	}
	for i := range wf.Nodes {
		if wf.Nodes[i].Type == "" {
			wf.Nodes[i].Type = "agent"
		}
		if wf.Nodes[i].Join == "" {
			wf.Nodes[i].Join = "all"
		}
	}
	if err := Validate(wf); err != nil {
		return Workflow{}, err
	}
	layers, _ := ComputeLayers(wf)

	// Increment version relative to latest revision.
	revs, _ := m.ListRevisions(wf.ID)
	nextVer := 1
	if len(revs) > 0 {
		nextVer = revs[0].Version + 1
	}
	wf.Version = nextVer

	// Serialize clean plain file (strip runtime-computed fields before writing).
	diskCopy := wf
	diskCopy.FilePath = ""
	diskCopy.ContentSHA256 = ""
	diskCopy.ApprovedSHA256 = ""
	diskCopy.PendingApproval = false
	diskCopy.Layers = nil
	raw, err := json.MarshalIndent(diskCopy, "", "  ")
	if err != nil {
		return Workflow{}, err
	}
	raw = append(raw, '\n')
	hash := ContentHash(raw)

	dir, err := m.workflowsDir()
	if err != nil {
		return Workflow{}, err
	}
	fp := filepath.Join(dir, wf.ID+".json")
	if err := os.WriteFile(fp, raw, 0o644); err != nil {
		return Workflow{}, err
	}

	now := time.Now().Unix()
	approvedAt := int64(0)
	if approvedBy != "" {
		approvedAt = now
	}
	err = m.store.WriteTx(ctx, func(tx *sql.Tx) error {
		revID, err := store.NextIDTx(tx, "wf_rev", "wrv")
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO workflow_revisions(id, workflow_id, version, content_sha256, approved_by, approved_at, snapshot_text)
			VALUES(?, ?, ?, ?, ?, ?, ?)`,
			revID, wf.ID, wf.Version, hash, approvedBy, approvedAt, string(raw))
		return err
	})
	if err != nil {
		return Workflow{}, err
	}

	wf.FilePath = fp
	wf.ContentSHA256 = hash
	if approvedBy != "" {
		wf.ApprovedSHA256 = hash
		wf.PendingApproval = false
	} else {
		wf.PendingApproval = true
	}
	wf.Layers = layers
	if m.log != nil {
		m.log.Info("workflow.save", "workflow", wf.ID, "version", wf.Version, "sha256", hash[:12], "approved_by", approvedBy)
	}
	return wf, nil
}

// GetWorkflow loads a workflow directly from its plain file and checks hash-bound approval status.
func (m *Manager) GetWorkflow(id string) (Workflow, error) {
	dir, err := m.workflowsDir()
	if err != nil {
		return Workflow{}, err
	}
	fp := filepath.Join(dir, SanitizeID(id)+".json")
	raw, err := os.ReadFile(fp)
	if os.IsNotExist(err) {
		return Workflow{}, store.ErrNotFound
	}
	if err != nil {
		return Workflow{}, err
	}
	var wf Workflow
	if err := json.Unmarshal(raw, &wf); err != nil {
		return Workflow{}, fmt.Errorf("parse workflow %s: %w", fp, err)
	}
	if wf.ID == "" {
		wf.ID = SanitizeID(id)
	}
	if wf.RunConcurrency == "" {
		wf.RunConcurrency = "serial"
	}
	wf.FilePath = fp
	wf.ContentSHA256 = ContentHash(raw)
	wf.Layers, _ = ComputeLayers(wf)

	// Hash-bound pre-approval check: compare on-disk hash with latest approved revision.
	revs, _ := m.ListRevisions(wf.ID)
	for _, r := range revs {
		if r.ApprovedBy != "" {
			wf.ApprovedSHA256 = r.ContentSHA256
			break
		}
	}
	wf.PendingApproval = wf.ApprovedSHA256 == "" || wf.ApprovedSHA256 != wf.ContentSHA256
	return wf, nil
}

func (m *Manager) ListWorkflows() ([]Workflow, error) {
	dir, err := m.workflowsDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []Workflow
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if wf, err := m.GetWorkflow(id); err == nil {
			out = append(out, wf)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *Manager) ListRevisions(workflowID string) ([]Revision, error) {
	rows, err := m.store.DB().Query(`SELECT id, workflow_id, version, content_sha256, approved_by, approved_at, snapshot_text
		FROM workflow_revisions WHERE workflow_id = ? ORDER BY version DESC`, SanitizeID(workflowID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Revision
	for rows.Next() {
		var r Revision
		if err := rows.Scan(&r.ID, &r.WorkflowID, &r.Version, &r.ContentSHA256, &r.ApprovedBy, &r.ApprovedAt, &r.SnapshotText); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ApproveWorkflow approves the current on-disk content_sha256 of a workflow.
func (m *Manager) ApproveWorkflow(ctx context.Context, workflowID, approvedBy string) (Workflow, error) {
	wf, err := m.GetWorkflow(workflowID)
	if err != nil {
		return Workflow{}, err
	}
	if err := Validate(wf); err != nil {
		return Workflow{}, err
	}
	raw, err := os.ReadFile(wf.FilePath)
	if err != nil {
		return Workflow{}, err
	}
	hash := ContentHash(raw)
	revs, _ := m.ListRevisions(wf.ID)
	nextVer := wf.Version
	if len(revs) > 0 && revs[0].Version >= nextVer {
		nextVer = revs[0].Version + 1
	}
	if nextVer < 1 {
		nextVer = 1
	}
	err = m.store.WriteTx(ctx, func(tx *sql.Tx) error {
		revID, err := store.NextIDTx(tx, "wf_rev", "wrv")
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO workflow_revisions(id, workflow_id, version, content_sha256, approved_by, approved_at, snapshot_text)
			VALUES(?, ?, ?, ?, ?, ?, ?)`,
			revID, wf.ID, nextVer, hash, approvedBy, time.Now().Unix(), string(raw))
		return err
	})
	if err != nil {
		return Workflow{}, err
	}
	return m.GetWorkflow(wf.ID)
}

// RevertWorkflow restores a previous revision snapshot to disk and records an owner-approved revision.
func (m *Manager) RevertWorkflow(ctx context.Context, workflowID string, targetVersion int, approvedBy string) (Workflow, error) {
	revs, err := m.ListRevisions(workflowID)
	if err != nil {
		return Workflow{}, err
	}
	for _, r := range revs {
		if r.Version == targetVersion {
			var wf Workflow
			if err := json.Unmarshal([]byte(r.SnapshotText), &wf); err != nil {
				return Workflow{}, err
			}
			return m.SaveWorkflow(ctx, wf, approvedBy)
		}
	}
	return Workflow{}, store.ErrNotFound
}

// StartRun creates a new workflow run (refusing unapproved/tampered workflows) and dispatches ready nodes.
func (m *Manager) StartRun(ctx context.Context, workflowID string, input map[string]string) (Run, error) {
	wf, err := m.GetWorkflow(workflowID)
	if err != nil {
		return Run{}, err
	}
	if wf.PendingApproval {
		return Run{}, fmt.Errorf("workflow %q has unapproved changes (hash mismatch); owner approval required before running", wf.ID)
	}
	if err := Validate(wf); err != nil {
		return Run{}, err
	}
	if input == nil {
		input = map[string]string{}
	}

	// Enforce serial concurrency default: queue if another run is active.
	status := "running"
	if wf.RunConcurrency != "parallel" {
		existing, _ := m.ListRuns(wf.ID)
		for _, r := range existing {
			if r.Status == "running" || r.Status == "waiting_human" {
				status = "queued"
				break
			}
		}
	}

	states := make(map[string]*NodeState, len(wf.Nodes))
	for _, n := range wf.Nodes {
		t := n.Type
		if t == "" {
			t = "agent"
		}
		states[n.ID] = &NodeState{NodeID: n.ID, Name: n.Name, Type: t, Status: "pending"}
	}
	run := Run{
		WorkflowID: wf.ID,
		Version:    wf.Version,
		Status:     status,
		Input:      input,
		NodeStates: states,
		CreatedAt:  time.Now().Unix(),
	}
	inJSON, _ := json.Marshal(run.Input)
	stJSON, _ := json.Marshal(run.NodeStates)
	err = m.store.WriteTx(ctx, func(tx *sql.Tx) error {
		id, err := store.NextIDTx(tx, "wf_run", "wfr")
		if err != nil {
			return err
		}
		run.ID = id
		_, err = tx.Exec(`INSERT INTO workflow_runs(id, workflow_id, version, status, input_json, node_states_json, created_at, finished_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, 0)`,
			run.ID, run.WorkflowID, run.Version, run.Status, string(inJSON), string(stJSON), run.CreatedAt)
		return err
	})
	if err != nil {
		return Run{}, err
	}
	if run.Status == "running" {
		return m.advanceRun(ctx, wf, run)
	}
	return run, nil
}

func (m *Manager) GetRun(runID string) (Run, error) {
	row := m.store.DB().QueryRow(`SELECT id, workflow_id, version, status, input_json, node_states_json, created_at, finished_at
		FROM workflow_runs WHERE id = ?`, runID)
	return scanRun(row)
}

func (m *Manager) ListRuns(workflowID string) ([]Run, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if workflowID != "" {
		rows, err = m.store.DB().Query(`SELECT id, workflow_id, version, status, input_json, node_states_json, created_at, finished_at
			FROM workflow_runs WHERE workflow_id = ? ORDER BY created_at DESC`, SanitizeID(workflowID))
	} else {
		rows, err = m.store.DB().Query(`SELECT id, workflow_id, version, status, input_json, node_states_json, created_at, finished_at
			FROM workflow_runs ORDER BY created_at DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (m *Manager) saveRun(ctx context.Context, run Run) error {
	stJSON, _ := json.Marshal(run.NodeStates)
	return m.store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE workflow_runs SET status=?, node_states_json=?, finished_at=? WHERE id=?`,
			run.Status, string(stJSON), run.FinishedAt, run.ID)
		return err
	})
}

func (m *Manager) advanceRun(ctx context.Context, wf Workflow, run Run) (Run, error) {
	nodeByID := make(map[string]Node, len(wf.Nodes))
	for _, n := range wf.Nodes {
		nodeByID[n.ID] = n
	}

	// Loop until no more immediate transitions (e.g. skipped branches or condition nodes) happen.
	for {
		progressed := false
		for _, n := range wf.Nodes {
			st := run.NodeStates[n.ID]
			if st == nil || st.Status != "pending" {
				continue
			}
			ready, impossible := depsSatisfied(n, run.NodeStates)
			if impossible {
				st.Status = "skipped"
				st.FinishedAt = time.Now().Unix()
				progressed = true
				continue
			}
			if !ready {
				continue
			}
			if !EvalWhen(n.When, run.NodeStates) {
				st.Status = "skipped"
				st.FinishedAt = time.Now().Unix()
				progressed = true
				continue
			}
			if err := m.dispatchNode(ctx, wf, &run, n, st); err != nil {
				st.Status = "failed"
				st.Error = err.Error()
				st.FinishedAt = time.Now().Unix()
			}
			progressed = true
		}
		if !progressed {
			break
		}
	}

	// Compute overall run status.
	hasRunning, hasHuman, hasFailed, hasPending := false, false, false, false
	for _, st := range run.NodeStates {
		switch st.Status {
		case "running", "waiting_slot":
			hasRunning = true
		case "waiting_human":
			hasHuman = true
		case "failed":
			hasFailed = true
		case "pending":
			hasPending = true
		}
	}
	switch {
	case hasFailed && !hasRunning && !hasHuman:
		run.Status = "failed"
		run.FinishedAt = time.Now().Unix()
	case hasHuman && !hasRunning:
		run.Status = "waiting_human"
	case !hasRunning && !hasHuman && !hasPending:
		run.Status = "done"
		run.FinishedAt = time.Now().Unix()
	default:
		run.Status = "running"
	}
	_ = m.saveRun(ctx, run)

	// If this run finished, promote next queued run for serial workflows.
	if (run.Status == "done" || run.Status == "failed") && wf.RunConcurrency != "parallel" {
		runs, _ := m.ListRuns(wf.ID)
		for i := len(runs) - 1; i >= 0; i-- {
			if runs[i].Status == "queued" {
				runs[i].Status = "running"
				_, _ = m.advanceRun(ctx, wf, runs[i])
				break
			}
		}
	}
	return run, nil
}

func depsSatisfied(n Node, states map[string]*NodeState) (ready bool, impossible bool) {
	if len(n.Needs) == 0 {
		return true, false
	}
	join := n.Join
	if join == "" {
		join = "all"
	}
	doneCount := 0
	deadCount := 0
	for _, dep := range n.Needs {
		st := states[dep]
		if st == nil {
			continue
		}
		switch st.Status {
		case "done":
			doneCount++
		case "failed", "skipped":
			deadCount++
		}
	}
	if join == "any" {
		if doneCount > 0 {
			return true, false
		}
		if deadCount == len(n.Needs) {
			return false, true
		}
		return false, false
	}
	if deadCount > 0 {
		return false, true
	}
	return doneCount == len(n.Needs), false
}

func (m *Manager) dispatchNode(ctx context.Context, wf Workflow, run *Run, n Node, st *NodeState) error {
	st.StartedAt = time.Now().Unix()
	st.Attempts++
	st.RenderedPrompt = RenderPrompt(n.Prompt, run.Input, run.NodeStates)

	if n.Type == "condition" {
		st.Status = "done"
		st.FinishedAt = time.Now().Unix()
		return nil
	}
	if n.Type == "approval" {
		opts := n.Options
		if len(opts) == 0 {
			opts = []string{"Approve", "Cancel"}
		}
		it, err := m.store.CreateInboxItem(ctx, store.InboxItem{
			Kind:    "workflow_gate",
			AgentID: "workflow:" + wf.ID,
			Space:   wf.Space,
			RefID:   run.ID + ":" + n.ID,
			Title:   fmt.Sprintf("[%s] %s", wf.Name, n.Name),
			Body:    st.RenderedPrompt,
			Options: opts,
		})
		if err != nil {
			return err
		}
		st.InboxID = it.ID
		st.Status = "waiting_human"
		return nil
	}

	// Agent node: resolve agent: or role:
	ag, err := m.resolveNodeAgent(wf.Space, n)
	if err != nil {
		return err
	}
	st.AgentID = ag.ID
	st.AgentName = ag.CanonicalName
	st.Model = ag.Model
	st.Effort = ag.Effort
	if strings.TrimSpace(n.Model) != "" {
		st.Model = strings.TrimSpace(n.Model)
		st.ModelOverride = true
	}
	if strings.TrimSpace(n.Effort) != "" {
		st.Effort = strings.TrimSpace(n.Effort)
		st.ModelOverride = true
	}

	if m.hooks.EnsureRunning != nil && ag.Status != "online" {
		wakeStatus, err := m.hooks.EnsureRunning(ctx, ag.ID)
		if err != nil {
			return fmt.Errorf("wake agent %s: %w", ag.CanonicalName, err)
		}
		if wakeStatus == "queued_cap" {
			st.Status = "waiting_slot"
		}
	}

	task, err := m.store.CreateTask(ctx, store.Task{
		OwnerAgentID: ag.ID,
		Space:        wf.Space,
		Title:        fmt.Sprintf("[%s] %s", wf.Name, n.Name),
	})
	if err != nil {
		return err
	}
	st.TaskID = task.ID
	if st.Status != "waiting_slot" {
		st.Status = "running"
	}

	msgText := st.RenderedPrompt
	if st.ModelOverride {
		msgText = fmt.Sprintf("[Step model/effort override: model=%s effort=%s]\n\n%s", st.Model, st.Effort, msgText)
	}
	if m.broker != nil {
		_, _ = m.broker.Send(ctx, delivery.Message{
			FromAgentID: "workflow:" + wf.ID,
			FromName:    "workflow:" + wf.Name,
			ToKind:      "agent",
			ToRef:       ag.ID,
			Kind:        "task",
			TaskID:      task.ID,
			Text:        msgText,
			Wake:        true,
		})
	}
	return nil
}

func (m *Manager) resolveNodeAgent(space string, n Node) (store.Agent, error) {
	if strings.TrimSpace(n.Agent) != "" {
		ref := strings.TrimSpace(n.Agent)
		ag, err := m.store.ResolveAgentRef(ref, space)
		if err != nil {
			return store.Agent{}, fmt.Errorf("node %q: agent %q: %w", n.ID, ref, err)
		}
		return ag, nil
	}
	agents, err := m.store.ListAgents("")
	if err != nil {
		return store.Agent{}, err
	}
	if strings.TrimSpace(n.Role) != "" {
		role := strings.TrimSpace(n.Role)
		var matches []store.Agent
		for _, a := range agents {
			if strings.EqualFold(a.Space, space) && strings.EqualFold(a.Role, role) {
				matches = append(matches, a)
			}
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
		return store.Agent{}, fmt.Errorf("node %q: role %q matched %d agents in space %q (expected exactly 1)", n.ID, role, len(matches), space)
	}
	return store.Agent{}, fmt.Errorf("node %q: agent or role is required", n.ID)
}

// OnTaskUpdated advances any workflow run waiting on taskID.
// Enforces side_effects safety: side_effects=true nodes NEVER auto-retry.
func (m *Manager) OnTaskUpdated(ctx context.Context, taskID, status, note string) {
	runs, err := m.ListRuns("")
	if err != nil {
		return
	}
	for _, run := range runs {
		if run.Status != "running" && run.Status != "waiting_human" {
			continue
		}
		var targetNodeID string
		for nid, st := range run.NodeStates {
			if st.TaskID == taskID && (st.Status == "running" || st.Status == "waiting_slot") {
				targetNodeID = nid
				break
			}
		}
		if targetNodeID == "" {
			continue
		}
		wf, err := m.GetWorkflow(run.WorkflowID)
		if err != nil {
			continue
		}
		st := run.NodeStates[targetNodeID]
		var nodeDef Node
		for _, n := range wf.Nodes {
			if n.ID == targetNodeID {
				nodeDef = n
				break
			}
		}
		switch status {
		case "done":
			st.Status = "done"
			st.FinishedAt = time.Now().Unix()
			if st.Outputs == nil {
				st.Outputs = map[string]string{}
			}
			if strings.TrimSpace(note) != "" {
				st.Outputs["result"] = note
				// Also parse JSON object notes into structured output keys if valid JSON.
				var kv map[string]any
				if json.Unmarshal([]byte(note), &kv) == nil {
					for k, v := range kv {
						st.Outputs[k] = fmt.Sprint(v)
					}
				}
			}
		case "failed", "cancelled":
			maxRetries := nodeDef.Retries
			if maxRetries == 0 {
				maxRetries = wf.Defaults.Retries
			}
			// Side-effect safety: side_effects=true NEVER auto-retries!
			if !nodeDef.SideEffects && st.Attempts <= maxRetries {
				_ = m.dispatchNode(ctx, wf, &run, nodeDef, st)
				_ = m.saveRun(ctx, run)
				return
			}
			st.Status = "failed"
			st.Error = note
			st.FinishedAt = time.Now().Unix()
		default:
			return
		}
		_, _ = m.advanceRun(ctx, wf, run)
		return
	}
}

// OnApprovalResolved advances a workflow run when the owner clicks a button on a workflow_gate Inbox item.
func (m *Manager) OnApprovalResolved(ctx context.Context, item store.InboxItem) error {
	if item.Kind != "workflow_gate" || !strings.Contains(item.RefID, ":") {
		return nil
	}
	parts := strings.SplitN(item.RefID, ":", 2)
	runID, nodeID := parts[0], parts[1]
	run, err := m.GetRun(runID)
	if err != nil {
		return err
	}
	wf, err := m.GetWorkflow(run.WorkflowID)
	if err != nil {
		return err
	}
	st := run.NodeStates[nodeID]
	if st == nil || st.Status != "waiting_human" {
		return nil
	}
	st.Decision = item.Resolution
	st.Status = "done"
	st.FinishedAt = time.Now().Unix()
	_, err = m.advanceRun(ctx, wf, run)
	return err
}

// InspectNode returns the Honest Transparency View (2 explicit sections: Sent by Crewbell + Also loaded outside Crewbell).
func (m *Manager) InspectNode(runID, nodeID string) (map[string]any, error) {
	run, err := m.GetRun(runID)
	if err != nil {
		return nil, err
	}
	st := run.NodeStates[nodeID]
	if st == nil {
		return nil, store.ErrNotFound
	}
	var ag store.Agent
	var hasAgent bool
	if st.AgentID != "" {
		if a, err := m.store.GetAgent(st.AgentID); err == nil {
			ag = a
			hasAgent = true
		}
	}
	var taskRecord any
	if st.TaskID != "" {
		if t, err := m.store.GetTask(st.TaskID); err == nil {
			taskRecord = t
		}
	}
	contextPack := ""
	var outsideFiles []string
	if hasAgent {
		contextPack = ondemand.BuildContextPack(m.store, ag)
		if ag.Cwd != "" {
			for _, name := range []string{"CLAUDE.md", "AGENTS.md", ".agents/rules/AGENTS.md"} {
				p := filepath.Join(ag.Cwd, name)
				if _, err := os.Stat(p); err == nil {
					outsideFiles = append(outsideFiles, p)
				}
			}
		}
	}
	return map[string]any{
		"run_id":  run.ID,
		"node_id": nodeID,
		"sent_by_crewbell": map[string]any{
			"context_pack":    contextPack,
			"task":            taskRecord,
			"rendered_prompt": st.RenderedPrompt,
			"model":           st.Model,
			"effort":          st.Effort,
			"model_override":  st.ModelOverride,
			"context_tokens":  ag.ContextTokens,
			"context_source":  ag.ContextSource,
			"outputs":         st.Outputs,
			"decision":        st.Decision,
		},
		"also_loaded_outside_crewbell": map[string]any{
			"cli_kind":             ag.CLIKind,
			"cwd":                  ag.Cwd,
			"workspace_rule_files": outsideFiles,
			"resumed_conversation": ag.LastConversationID != "",
			"note":                 "Crewbell does not control workspace instruction files, runtime memory, enabled plugins, or prior turns in a resumed conversation.",
		},
	}, nil
}

type runScanner interface{ Scan(dest ...any) error }

func scanRun(r runScanner) (Run, error) {
	var run Run
	var inJSON, stJSON string
	err := r.Scan(&run.ID, &run.WorkflowID, &run.Version, &run.Status, &inJSON, &stJSON, &run.CreatedAt, &run.FinishedAt)
	if err == sql.ErrNoRows {
		return Run{}, store.ErrNotFound
	}
	if err != nil {
		return Run{}, err
	}
	_ = json.Unmarshal([]byte(inJSON), &run.Input)
	_ = json.Unmarshal([]byte(stJSON), &run.NodeStates)
	if run.NodeStates == nil {
		run.NodeStates = map[string]*NodeState{}
	}
	return run, nil
}
