package pipelines

import (
	"context"
	"testing"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestSerialPipelineChainingAndQueueing(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	log, _ := events.Open("")
	broker := delivery.NewBroker(st, log)

	a1, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "writer", Space: "team"})
	a2, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "reviewer", Space: "team"})

	var woken []string
	runner := NewRunner(st, broker, log, Hooks{
		EnsureRunning: func(_ context.Context, id string) error {
			woken = append(woken, id)
			return nil
		},
	})

	p, err := st.CreatePipeline(ctx, store.Pipeline{
		Name: "draft-and-review", Space: "team", Concurrency: "serial",
		Steps: []store.PipelineStep{
			{Name: "Draft", AgentRef: "writer", Prompt: "Write draft"},
			{Name: "Review", AgentRef: "reviewer", Prompt: "Review draft"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	r1, err := runner.StartRun(ctx, p.ID, "topic: crewbell")
	if err != nil || r1.Status != "running" {
		t.Fatalf("expected r1 running, got %+v err=%v", r1, err)
	}
	// Second run on serial pipeline must queue, not overlap!
	r2, err := runner.StartRun(ctx, p.ID, "topic: second")
	if err != nil || r2.Status != "queued" {
		t.Fatalf("expected r2 queued, got %+v err=%v", r2, err)
	}

	// Complete step 1 -> step 2 dispatches to reviewer.
	t1, _ := st.UpdateTaskStatus(ctx, r1.StepStates[0].TaskID, "done", &store.TaskNote{By: a1.ID, Text: "Draft v1 ready"})
	runner.OnTaskUpdated(ctx, t1)

	runs, _ := st.ListPipelineRuns(p.ID)
	if runs[0].CurrentStep != 1 || runs[0].StepStates[1].Status != "running" {
		t.Fatalf("expected r1 at step 1 running, got %+v", runs[0])
	}

	// Complete step 2 -> r1 done, r2 promoted FIFO to running!
	t2, _ := st.UpdateTaskStatus(ctx, runs[0].StepStates[1].TaskID, "done", &store.TaskNote{By: a2.ID, Text: "Approved"})
	runner.OnTaskUpdated(ctx, t2)

	runs, _ = st.ListPipelineRuns(p.ID)
	if runs[0].Status != "done" || runs[1].Status != "running" {
		t.Fatalf("expected r1 done and r2 promoted to running, got r1=%s r2=%s", runs[0].Status, runs[1].Status)
	}
	if len(woken) < 3 {
		t.Fatalf("expected on-demand wakes for steps, got %v", woken)
	}
}
