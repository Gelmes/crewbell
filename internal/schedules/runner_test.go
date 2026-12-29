package schedules

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestCronGateDedupCatchUpAndGraceWindow(t *testing.T) {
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

	shouldSkipGate := true
	woke := false
	fireCount := 0
	r := NewRunner(st, broker, log, Hooks{
		EnsureRunning: func(_ context.Context, agentID string) error {
			if agentID == ag.ID {
				woke = true
			}
			return nil
		},
		RunGate: func(_ context.Context, _, _ string) (bool, string) {
			return shouldSkipGate, "gate-result"
		},
	})

	mon9 := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	r.SetNowFunc(func() time.Time { return mon9 })

	// 1. Clean non-zero gate skips without waking.
	c1, _ := st.CreateSchedule(context.Background(), store.Schedule{
		ID: "c6", Name: "Daily Post", Space: "content", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "0 9 * * 1-5", PromptFile: pfile, GateCmd: "check-ready",
		StartIfOffline: true, Enabled: true, ApprovalStatus: "approved",
	})
	r.Tick(context.Background())
	got, _ := st.GetSchedule(c1.ID)
	if got.LastStatus != "gate_skipped" || woke {
		t.Fatalf("expected gate_skipped without waking, got status=%q woke=%v", got.LastStatus, woke)
	}

	// 2. Persisted same-minute dedup across restart (new Runner instance in same minute does NOT re-fire).
	shouldSkipGate = false
	rRestarted := NewRunner(st, broker, log, Hooks{
		EnsureRunning: func(_ context.Context, _ string) error { fireCount++; return nil },
		RunGate:       func(_ context.Context, _, _ string) (bool, string) { return false, "" },
	})
	rRestarted.SetNowFunc(func() time.Time { return mon9 })
	rRestarted.Tick(context.Background())
	if fireCount != 0 {
		t.Fatalf("expected persisted LastRunAt minute dedup to prevent double-fire across restart, got fireCount=%d", fireCount)
	}

	// 3. Cron catch-up within 1h grace window fires once when laptop wakes 15m late.
	cCatch, _ := st.CreateSchedule(context.Background(), store.Schedule{
		Name: "CatchUp", Space: "content", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "0 9 * * 1-5", Prompt: "Catch up",
		Enabled: true, ApprovalStatus: "approved",
		LastRunAt: mon9.Add(-24 * time.Hour).Unix(),
	})
	rRestarted.SetNowFunc(func() time.Time { return mon9.Add(15 * time.Minute) })
	rRestarted.Tick(context.Background())
	gotCatch, _ := st.GetSchedule(cCatch.ID)
	if gotCatch.LastStatus != "fired" {
		t.Fatalf("expected cron catch-up within 1h grace window to fire, got %+v", gotCatch)
	}

	// 4. One-off 'at' schedule beyond 1h grace window is marked missed + Inbox FYI (never fires days late).
	cLate, _ := st.CreateSchedule(context.Background(), store.Schedule{
		Name: "TooLate", Space: "content", TargetAgentID: ag.ID,
		Kind: "at", AtUnix: mon9.Add(-3 * time.Hour).Unix(), Prompt: "Stale post",
		Enabled: true, ApprovalStatus: "approved",
	})
	rRestarted.SetNowFunc(func() time.Time { return mon9 })
	rRestarted.Tick(context.Background())
	gotLate, _ := st.GetSchedule(cLate.ID)
	if gotLate.LastStatus != "missed" || gotLate.Enabled {
		t.Fatalf("expected stale one-off marked missed & disabled, got %+v", gotLate)
	}
	inbox, _ := st.ListInbox("open")
	foundMissed := false
	for _, it := range inbox {
		if it.Kind == "fyi" && it.RefID == cLate.ID {
			foundMissed = true
		}
	}
	if !foundMissed {
		t.Fatalf("expected Inbox FYI for missed schedule %s", cLate.ID)
	}
}

func TestDefaultGateTimeoutAtLeast60s(t *testing.T) {
	if DefaultGateTimeout < 60*time.Second {
		t.Fatalf("DefaultGateTimeout = %v, want >= 60s (peerlink parity for Python gates)", DefaultGateTimeout)
	}
	// Verify clean exit 0 proceeds and clean exit 1 skips with runGateWithTimeout.
	skip0, _ := runGateWithTimeout(context.Background(), "", "exit 0", DefaultGateTimeout)
	if skip0 {
		t.Fatalf("expected exit 0 gate to proceed (skip=false)")
	}
	skip1, _ := runGateWithTimeout(context.Background(), "", "exit 1", DefaultGateTimeout)
	if !skip1 {
		t.Fatalf("expected exit 1 gate to skip (skip=true)")
	}
}

func TestScheduleStartFailureAlertsAndDoesNotReportFired(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	broker := delivery.NewBroker(st, log)

	ag, err := st.CreateAgent(context.Background(), store.Agent{CanonicalName: "Insta-Graham", Space: "projects", CLIKind: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	sc, err := st.CreateSchedule(context.Background(), store.Schedule{
		ID: "c41", Name: "Daily Reel", Space: "projects", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "15 8 * * *", Prompt: "Post reel",
		StartIfOffline: true, Enabled: true, ApprovalStatus: "approved",
	})
	if err != nil {
		t.Fatal(err)
	}

	r := NewRunner(st, broker, log, Hooks{
		EnsureRunning: func(_ context.Context, _ string) error {
			return errors.New("hc run failed: permission denied")
		},
	})
	got, fireErr := r.Fire(context.Background(), sc.ID)
	if fireErr == nil {
		t.Fatalf("expected Fire to return start error")
	}
	if got.LastStatus != "start_failed" {
		t.Fatalf("expected last_status=start_failed (not fired), got %q", got.LastStatus)
	}
	inbox, _ := st.ListInbox("open")
	found := false
	for _, it := range inbox {
		if it.RefID == "start_failed:"+sc.ID && strings.Contains(it.Title, "Insta-Graham") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected Inbox alert naming Insta-Graham for start_failed schedule, got %+v", inbox)
	}
}
