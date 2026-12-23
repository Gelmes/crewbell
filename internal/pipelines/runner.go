package pipelines

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

// Hooks lets the pipeline runner wake/sleep agents via the hub without circular imports.
type Hooks struct {
	EnsureRunning func(ctx context.Context, agentID string) error
	SleepOneShot  func(ctx context.Context, agentID string) error
}

// Runner executes saved multi-step workflows, serial by default with FIFO queueing.
type Runner struct {
	store  *store.Store
	broker *delivery.Broker
	log    *events.Logger
	hooks  Hooks
	mu     sync.Mutex
}

func NewRunner(st *store.Store, broker *delivery.Broker, log *events.Logger, hooks Hooks) *Runner {
	return &Runner{store: st, broker: broker, log: log, hooks: hooks}
}

// StartRun creates a PipelineRun; if the pipeline is serial and already running, queues it FIFO.
func (r *Runner) StartRun(ctx context.Context, pipelineID, input string) (store.PipelineRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	p, err := r.store.GetPipeline(pipelineID)
	if err != nil {
		return store.PipelineRun{}, err
	}
	if len(p.Steps) == 0 {
		return store.PipelineRun{}, fmt.Errorf("pipeline %s has no steps", p.ID)
	}

	states := make([]store.PipelineStepState, len(p.Steps))
	for i, st := range p.Steps {
		states[i] = store.PipelineStepState{Step: i, Name: st.Name, Status: "pending"}
	}

	hasActive := false
	if p.Concurrency != "parallel" {
		if runs, err := r.store.ListPipelineRuns(p.ID); err == nil {
			for _, existing := range runs {
				if existing.Status == "running" {
					hasActive = true
					break
				}
			}
		}
	}

	runStatus := "running"
	if hasActive {
		runStatus = "queued"
	}
	run, err := r.store.CreatePipelineRun(ctx, store.PipelineRun{
		PipelineID:  p.ID,
		Status:      runStatus,
		CurrentStep: 0,
		StepStates:  states,
		InputText:   input,
	})
	if err != nil {
		return store.PipelineRun{}, err
	}
	if run.Status == "running" {
		if err := r.dispatchStep(ctx, p, &run, 0, input); err != nil {
			run.Status = "failed"
			run.FinishedAt = time.Now().Unix()
			_ = r.store.UpdatePipelineRun(ctx, run)
			return run, err
		}
	}
	return run, nil
}

// OnTaskUpdated advances any running pipeline whose current step owns task.ID.
func (r *Runner) OnTaskUpdated(ctx context.Context, task store.Task) {
	if task.Status != "done" && task.Status != "failed" && task.Status != "cancelled" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	runs, err := r.store.ListPipelineRuns("")
	if err != nil {
		return
	}
	for _, run := range runs {
		if run.Status != "running" || run.CurrentStep >= len(run.StepStates) {
			continue
		}
		if run.StepStates[run.CurrentStep].TaskID != task.ID {
			continue
		}
		p, err := r.store.GetPipeline(run.PipelineID)
		if err != nil {
			return
		}
		note := ""
		if len(task.Notes) > 0 {
			note = task.Notes[len(task.Notes)-1].Text
		}
		stepIdx := run.CurrentStep
		run.StepStates[stepIdx].Status = task.Status
		run.StepStates[stepIdx].Note = note

		// Sleep one-shot agents once their step finishes.
		if task.OwnerAgentID != "" && r.hooks.SleepOneShot != nil {
			if a, err := r.store.GetAgent(task.OwnerAgentID); err == nil {
				if a.RunStyle == "one-shot" || p.Steps[stepIdx].RunStyle == "one-shot" {
					go r.hooks.SleepOneShot(context.Background(), a.ID)
				}
			}
		}

		if task.Status != "done" && p.Steps[stepIdx].OnFailure != "continue" {
			run.Status = "failed"
			run.FinishedAt = time.Now().Unix()
			_ = r.store.UpdatePipelineRun(ctx, run)
			_, _ = r.store.CreateInboxItem(ctx, store.InboxItem{
				Kind:  "fyi",
				Space: p.Space,
				RefID: run.ID,
				Title: fmt.Sprintf("Pipeline %s failed at step %d (%s)", p.Name, stepIdx+1, p.Steps[stepIdx].Name),
				Body:  note,
			})
			r.promoteNextQueued(ctx, p)
			return
		}

		next := stepIdx + 1
		if next >= len(p.Steps) {
			run.Status = "done"
			run.FinishedAt = time.Now().Unix()
			_ = r.store.UpdatePipelineRun(ctx, run)
			_, _ = r.store.CreateInboxItem(ctx, store.InboxItem{
				Kind:  "fyi",
				Space: p.Space,
				RefID: run.ID,
				Title: fmt.Sprintf("Pipeline %s completed (%d steps)", p.Name, len(p.Steps)),
				Body:  note,
			})
			r.promoteNextQueued(ctx, p)
			return
		}

		run.CurrentStep = next
		if err := r.dispatchStep(ctx, p, &run, next, note); err != nil {
			run.Status = "failed"
			run.FinishedAt = time.Now().Unix()
			_ = r.store.UpdatePipelineRun(ctx, run)
			r.promoteNextQueued(ctx, p)
		}
		return
	}
}

func (r *Runner) dispatchStep(ctx context.Context, p store.Pipeline, run *store.PipelineRun, stepIdx int, prevOutput string) error {
	step := p.Steps[stepIdx]
	targetID := r.resolveAgent(step.AgentRef)
	if targetID == "" {
		return fmt.Errorf("step %d agent %q not found", stepIdx+1, step.AgentRef)
	}
	title := fmt.Sprintf("[Pipeline %s · Step %d/%d] %s", p.Name, stepIdx+1, len(p.Steps), step.Name)
	task, err := r.store.CreateTask(ctx, store.Task{
		Space:        p.Space,
		Title:        title,
		OwnerAgentID: targetID,
		Status:       "open",
	})
	if err != nil {
		return err
	}
	run.StepStates[stepIdx].TaskID = task.ID
	run.StepStates[stepIdx].Status = "running"
	if err := r.store.UpdatePipelineRun(ctx, *run); err != nil {
		return err
	}

	if r.hooks.EnsureRunning != nil {
		_ = r.hooks.EnsureRunning(ctx, targetID)
	}

	prompt := fmt.Sprintf("[Task %s] %s", task.ID, step.Prompt)
	if strings.TrimSpace(prevOutput) != "" {
		prompt += "\n\nInput / previous step output:\n" + strings.TrimSpace(prevOutput)
	}
	_, err = r.broker.Send(ctx, delivery.Message{
		FromAgentID: "user",
		FromName:    "pipeline:" + p.Name,
		ToKind:      "agent",
		ToRef:       targetID,
		Kind:        "task",
		TaskID:      task.ID,
		Text:        prompt,
		Wake:        true,
	})
	if err == nil && r.log != nil {
		r.log.Info("pipeline.step", "run", run.ID, "pipeline", p.ID, "step", stepIdx+1, "task", task.ID, "agent", targetID)
	}
	return err
}

func (r *Runner) promoteNextQueued(ctx context.Context, p store.Pipeline) {
	runs, err := r.store.ListPipelineRuns(p.ID)
	if err != nil {
		return
	}
	for _, nextRun := range runs {
		if nextRun.Status != "queued" {
			continue
		}
		nextRun.Status = "running"
		nextRun.CurrentStep = 0
		if err := r.dispatchStep(ctx, p, &nextRun, 0, nextRun.InputText); err != nil {
			nextRun.Status = "failed"
			nextRun.FinishedAt = time.Now().Unix()
			_ = r.store.UpdatePipelineRun(ctx, nextRun)
		}
		return
	}
}

func (r *Runner) resolveAgent(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if a, err := r.store.GetAgent(ref); err == nil {
		return a.ID
	}
	if agents, err := r.store.ListAgents(""); err == nil {
		for _, a := range agents {
			if strings.EqualFold(a.CanonicalName, ref) {
				return a.ID
			}
		}
	}
	return ""
}
