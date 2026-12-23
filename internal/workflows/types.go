package workflows

// Workflow is a declarative DAG stored as a plain file in <home>/workflows/<id>.json
// so both humans (via Web UI / git) and agents can inspect and diff it.
type Workflow struct {
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	Version         int            `json:"version"`
	Space           string         `json:"space"`
	Kind            string         `json:"kind"`            // "known" | "dynamic"
	RunConcurrency  string         `json:"run_concurrency"` // "serial" (default) | "parallel"
	Description     string         `json:"description,omitempty"`
	Defaults        WorkflowLimits `json:"defaults,omitempty"`
	Nodes           []Node         `json:"nodes"`
	FilePath        string         `json:"file_path,omitempty"`
	ContentSHA256   string         `json:"content_sha256,omitempty"`
	ApprovedSHA256  string         `json:"approved_sha256,omitempty"`
	PendingApproval bool           `json:"pending_approval"`
	Layers          [][]string     `json:"layers,omitempty"`
}

type WorkflowLimits struct {
	TimeoutMinutes int `json:"timeout_minutes,omitempty"`
	Retries        int `json:"retries,omitempty"`
}

type Node struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Type           string            `json:"type"` // "agent" (default) | "approval" | "condition"
	Agent          string            `json:"agent,omitempty"`
	Role           string            `json:"role,omitempty"`
	Needs          []string          `json:"needs,omitempty"`
	Join           string            `json:"join,omitempty"` // "all" (default) | "any"
	When           string            `json:"when,omitempty"`
	Prompt         string            `json:"prompt,omitempty"`
	Model          string            `json:"model,omitempty"`  // optional per-step model override
	Effort         string            `json:"effort,omitempty"` // optional per-step effort override
	SideEffects    bool              `json:"side_effects,omitempty"`
	Retries        int               `json:"retries,omitempty"`
	TimeoutMinutes int               `json:"timeout_minutes,omitempty"`
	Options        []string          `json:"options,omitempty"`
	Outputs        map[string]string `json:"outputs,omitempty"`
}

type Revision struct {
	ID            string `json:"id"`
	WorkflowID    string `json:"workflow_id"`
	Version       int    `json:"version"`
	ContentSHA256 string `json:"content_sha256"`
	ApprovedBy    string `json:"approved_by"`
	ApprovedAt    int64  `json:"approved_at"`
	SnapshotText  string `json:"snapshot_text,omitempty"`
}

type Run struct {
	ID         string                `json:"id"`
	WorkflowID string                `json:"workflow_id"`
	Version    int                   `json:"version"`
	Status     string                `json:"status"` // queued, running, waiting_human, done, failed
	Input      map[string]string     `json:"input,omitempty"`
	NodeStates map[string]*NodeState `json:"node_states"`
	CreatedAt  int64                 `json:"created_at"`
	FinishedAt int64                 `json:"finished_at,omitempty"`
}

type NodeState struct {
	NodeID         string            `json:"node_id"`
	Name           string            `json:"name"`
	Type           string            `json:"type"`
	Status         string            `json:"status"` // pending, waiting_slot, running, waiting_human, done, failed, skipped, stuck
	TaskID         string            `json:"task_id,omitempty"`
	InboxID        string            `json:"inbox_id,omitempty"`
	AgentID        string            `json:"agent_id,omitempty"`
	AgentName      string            `json:"agent_name,omitempty"`
	Model          string            `json:"model,omitempty"`
	Effort         string            `json:"effort,omitempty"`
	ModelOverride  bool              `json:"model_override,omitempty"`
	Attempts       int               `json:"attempts"`
	RenderedPrompt string            `json:"rendered_prompt,omitempty"`
	Decision       string            `json:"decision,omitempty"`
	Outputs        map[string]string `json:"outputs,omitempty"`
	StartedAt      int64             `json:"started_at,omitempty"`
	FinishedAt     int64             `json:"finished_at,omitempty"`
	Error          string            `json:"error,omitempty"`
}
