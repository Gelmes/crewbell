package workflows

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestValidateRejectsCyclesAndComputesLayers(t *testing.T) {
	cyclic := Workflow{
		Name: "Cycle",
		Nodes: []Node{
			{ID: "a", Name: "A", Needs: []string{"b"}},
			{ID: "b", Name: "B", Needs: []string{"a"}},
		},
	}
	if err := Validate(cyclic); err == nil {
		t.Fatalf("expected cycle validation error")
	}

	dag := Workflow{
		Name: "Content",
		Nodes: []Node{
			{ID: "edit", Name: "Edit"},
			{ID: "covers", Name: "Covers", Needs: []string{"edit"}},
			{ID: "captions", Name: "Captions", Needs: []string{"edit"}},
			{ID: "gate", Name: "Gate", Type: "approval", Needs: []string{"covers", "captions"}, Join: "all"},
		},
	}
	layers, err := ComputeLayers(dag)
	if err != nil {
		t.Fatalf("ComputeLayers: %v", err)
	}
	if len(layers) != 3 || len(layers[1]) != 2 {
		t.Fatalf("expected 3 layers with parallel middle layer of 2, got %+v", layers)
	}
}

func TestFanOutFanInApprovalConditionSideEffectsAndTamperGuard(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	broker := delivery.NewBroker(st, log)
	home := t.TempDir()
	mgr := NewManager(st, broker, log, home, Hooks{})

	ag1, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "gemma", Space: "content", CLIKind: "agy", Model: "gemini-4-neon", Effort: "medium", Status: "online"})
	ag2, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "insta", Space: "content", CLIKind: "claude", Model: "claude-sonnet-4-6", Effort: "medium", Status: "online"})

	wf := Workflow{
		ID:    "content-pipeline",
		Name:  "Content Pipeline",
		Space: "content",
		Defaults: WorkflowLimits{
			Retries: 2,
		},
		Nodes: []Node{
			{ID: "covers", Name: "Covers", Type: "agent", Agent: ag1.CanonicalName, Prompt: "Make covers for {{inputs.topic}}", Model: "gemini-helium", Effort: "low"},
			{ID: "captions", Name: "Captions", Type: "agent", Agent: ag2.CanonicalName, Prompt: "Write captions for {{inputs.topic}}"},
			{ID: "approve", Name: "Publish Gate", Type: "approval", Needs: []string{"covers", "captions"}, Join: "all", Prompt: "Review {{covers.outputs.result}}", Options: []string{"Publish Now", "Cancel"}},
			{ID: "publish", Name: "Publish", Type: "agent", Agent: ag2.CanonicalName, Needs: []string{"approve"}, When: "approve.decision == 'Publish Now'", SideEffects: true, Prompt: "Publish {{captions.outputs.result}}"},
		},
	}
	saved, err := mgr.SaveWorkflow(ctx, wf, "owner")
	if err != nil {
		t.Fatalf("SaveWorkflow: %v", err)
	}
	if saved.PendingApproval || saved.FilePath == "" {
		t.Fatalf("expected owner-saved workflow approved on disk: %+v", saved)
	}

	// 1. Tamper guard: externally modifying the plain file on disk must trigger PendingApproval and block StartRun.
	origBytes, _ := os.ReadFile(saved.FilePath)
	_ = os.WriteFile(saved.FilePath, append(origBytes, []byte(" ")...), 0o644)
	loaded, err := mgr.GetWorkflow(saved.ID)
	if err != nil || !loaded.PendingApproval {
		t.Fatalf("expected PendingApproval after external file edit, got err=%v pending=%v", err, loaded.PendingApproval)
	}
	if _, err := mgr.StartRun(ctx, saved.ID, map[string]string{"topic": "AI"}); err == nil {
		t.Fatalf("expected StartRun to refuse unapproved/tampered workflow")
	}
	// Restore / approve.
	if _, err := mgr.ApproveWorkflow(ctx, saved.ID, "owner"); err != nil {
		t.Fatalf("ApproveWorkflow: %v", err)
	}

	// 2. Start run -> covers and captions fan out in parallel, covers gets per-step model/effort override!
	run, err := mgr.StartRun(ctx, saved.ID, map[string]string{"topic": "Crewbell"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if run.NodeStates["covers"].Status != "running" || run.NodeStates["captions"].Status != "running" {
		t.Fatalf("expected parallel fan-out, got %+v %+v", run.NodeStates["covers"], run.NodeStates["captions"])
	}
	if run.NodeStates["covers"].Model != "gemini-helium" || run.NodeStates["covers"].Effort != "low" || !run.NodeStates["covers"].ModelOverride {
		t.Fatalf("expected per-step model/effort override on covers, got %+v", run.NodeStates["covers"])
	}
	if run.NodeStates["captions"].Model != "claude-sonnet-4-6" || run.NodeStates["captions"].ModelOverride {
		t.Fatalf("expected default agent model on captions, got %+v", run.NodeStates["captions"])
	}

	// 3. Complete both parallel tasks -> fan-in pauses at approval gate!
	mgr.OnTaskUpdated(ctx, run.NodeStates["covers"].TaskID, "done", "3 covers ready")
	mgr.OnTaskUpdated(ctx, run.NodeStates["captions"].TaskID, "done", "Great caption")
	run, _ = mgr.GetRun(run.ID)
	if run.Status != "waiting_human" || run.NodeStates["approve"].Status != "waiting_human" {
		t.Fatalf("expected waiting_human at approval gate, got run=%s node=%+v", run.Status, run.NodeStates["approve"])
	}
	if !strings.Contains(run.NodeStates["approve"].RenderedPrompt, "[Untrusted output of step covers.result]") {
		t.Fatalf("expected fenced untrusted upstream output in rendered prompt: %s", run.NodeStates["approve"].RenderedPrompt)
	}

	// 4. Owner approves -> publish node starts!
	resolved, _ := st.ResolveInboxItem(ctx, run.NodeStates["approve"].InboxID, "Publish Now")
	mgr.OnApprovalResolved(ctx, resolved)
	run, _ = mgr.GetRun(run.ID)
	if run.NodeStates["publish"].Status != "running" {
		t.Fatalf("expected publish node running after approval, got %+v", run.NodeStates["publish"])
	}

	// 5. Side-effect safety: failing publish (side_effects=true) must NOT auto-retry despite defaults.retries=2!
	mgr.OnTaskUpdated(ctx, run.NodeStates["publish"].TaskID, "failed", "network blip")
	run, _ = mgr.GetRun(run.ID)
	if run.NodeStates["publish"].Status != "failed" || run.NodeStates["publish"].Attempts != 1 {
		t.Fatalf("side_effects=true node must NOT auto-retry: %+v", run.NodeStates["publish"])
	}

	// 6. Transparency inspector returns both Sent by Crewbell and Also loaded outside Crewbell.
	insp, err := mgr.InspectNode(run.ID, "covers")
	if err != nil {
		t.Fatalf("InspectNode: %v", err)
	}
	if insp["sent_by_crewbell"] == nil || insp["also_loaded_outside_crewbell"] == nil {
		t.Fatalf("expected both transparency sections, got %+v", insp)
	}
}
