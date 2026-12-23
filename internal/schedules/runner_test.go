package schedules

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestCronGatePromptFileAndOneOffAt(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	broker := delivery.NewBroker(st, log)

	ag, err := st.CreateAgent(context.Background(), store.Agent{CanonicalName: "insta-graham", Space: "content", CLIKind: "claude"})
	if err != nil {
		t.Fatal(err)
	}

	pfile := filepath.Join(t.TempDir(), "post.txt")
	_ = os.WriteFile(pfile, []byte("Publish daily IG reel"), 0o600)

	gatePass := false
	woke := false
	r := NewRunner(st, broker, log, Hooks{
		EnsureRunning: func(_ context.Context, agentID string) error {
			if agentID == ag.ID {
				woke = true
			}
			return nil
		},
		RunGate: func(_ context.Context, _, _ string) (bool, string) {
			return gatePass, "gate-result"
		},
	})

	// Monday 09:00
	mon9 := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	r.SetNowFunc(func() time.Time { return mon9 })

	// 1. Cron schedule with gate_cmd + prompt_file + start_if_offline.
	c1, err := st.CreateSchedule(context.Background(), store.Schedule{
		ID: "c6", Name: "Daily Post", Space: "content", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "0 9 * * 1-5", PromptFile: pfile, GateCmd: "check-ready",
		StartIfOffline: true, Enabled: true, ApprovalStatus: "approved",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Gate fails -> skipped, agent NOT woken.
	r.Tick(context.Background())
	got, _ := st.GetSchedule(c1.ID)
	if got.LastStatus != "gate_skipped" || woke {
		t.Fatalf("expected gate_skipped without waking, got status=%q woke=%v", got.LastStatus, woke)
	}

	// Advance 1 minute + gate passes on direct Fire -> wakes & delivers prompt_file content.
	gatePass = true
	got, err = r.Fire(context.Background(), c1.ID)
	if err != nil || got.LastStatus != "fired" || !woke {
		t.Fatalf("expected fired & woke, got status=%q woke=%v err=%v", got.LastStatus, woke, err)
	}

	// 2. Pending approval schedule is NOT fired by Tick.
	cPend, _ := st.CreateSchedule(context.Background(), store.Schedule{
		Name: "Gated Spawn", Space: "content", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "* * * * *", GateCmd: "echo hi",
		Enabled: true, ApprovalStatus: "pending_approval",
	})
	r.Tick(context.Background())
	gotP, _ := st.GetSchedule(cPend.ID)
	if gotP.LastRunAt != 0 {
		t.Fatalf("pending_approval schedule should never fire")
	}

	// 3. One-off "at" schedule fires once and auto-disables.
	cAt, _ := st.CreateSchedule(context.Background(), store.Schedule{
		Name: "One-off", Space: "content", TargetAgentID: ag.ID,
		Kind: "at", AtUnix: mon9.Unix() - 10, Prompt: "Do once",
		Enabled: true, ApprovalStatus: "approved",
	})
	r.Tick(context.Background())
	gotAt, _ := st.GetSchedule(cAt.ID)
	if gotAt.LastStatus != "fired" || gotAt.Enabled {
		t.Fatalf("expected one-off at schedule to fire and auto-disable, got %+v", gotAt)
	}
}
