package schedules

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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
		RunGate: func(_ context.Context, _, _ string) (GateOutcome, string) {
			if shouldSkipGate {
				return GateSkip, "gate-result"
			}
			return GateProceed, "gate-result"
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
		RunGate:       func(_ context.Context, _, _ string) (GateOutcome, string) { return GateProceed, "" },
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
	out0, _ := runGateWithTimeout(context.Background(), "", "exit 0", DefaultGateTimeout)
	if out0 != GateProceed {
		t.Fatalf("expected exit 0 gate to proceed, got %q", out0)
	}
	out1, _ := runGateWithTimeout(context.Background(), "", "exit 1", DefaultGateTimeout)
	if out1 != GateSkip {
		t.Fatalf("expected exit 1 gate to skip, got %q", out1)
	}
	out2, _ := runGateWithTimeout(context.Background(), "", "exit 2", DefaultGateTimeout)
	if out2 != GateError {
		t.Fatalf("expected exit 2 gate to be gate_error (0=run, 1=skip, else=gate_error), got %q", out2)
	}
	if runtime.GOOS == "windows" {
		outMissingPath, txt := runGateWithTimeout(context.Background(), "", `.\nonexistent_venv_xyz\Scripts\python.exe --version`, 15*time.Second)
		if outMissingPath != GateError {
			t.Fatalf("expected missing exe path ('cannot find the path') to be gate_error, got %q (out=%q)", outMissingPath, txt)
		}
	}
}

func TestWindowsGateCmdLinePreservesInnerQuotes(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows cmd /S /C quoting test")
	}
	cases := []struct {
		name        string
		cmd         string
		wantOutcome GateOutcome
	}{
		// c29's old cmd /c "..." shape
		{
			name:        "cmd_c_quoted_pass",
			cmd:         `cmd /c "echo gate-pass & exit /b 0"`,
			wantOutcome: GateProceed,
		},
		{
			name:        "cmd_c_quoted_skip",
			cmd:         `cmd /c "echo gate-skip & exit /b 1"`,
			wantOutcome: GateSkip,
		},
		// c42's powershell -Command "..." shape
		{
			name:        "powershell_quoted_pass",
			cmd:         `powershell -NoProfile -Command "if (1 -eq 1) { exit 0 } else { exit 1 }"`,
			wantOutcome: GateProceed,
		},
		{
			name:        "powershell_quoted_skip",
			cmd:         `powershell -NoProfile -Command "if (1 -eq 2) { exit 0 } else { exit 1 }"`,
			wantOutcome: GateSkip,
		},
		// Unquoted stopgap shape (e.g. rewritten c29/c32 gates without outer quotes)
		{
			name:        "unquoted_pass",
			cmd:         `echo ok && exit /b 0`,
			wantOutcome: GateProceed,
		},
		{
			name:        "unquoted_skip",
			cmd:         `echo skip && exit /b 1`,
			wantOutcome: GateSkip,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, out := runGateWithTimeout(context.Background(), "", tc.cmd, 15*time.Second)
			if outcome != tc.wantOutcome {
				t.Fatalf("gate %q: got outcome=%q want %q (out=%q)", tc.cmd, outcome, tc.wantOutcome, out)
			}
		})
	}
}

func TestGateCommandNotFoundMarksGateErrorAlertsAndDoesNotFire(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	broker := delivery.NewBroker(st, log)

	ag, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Insta-Graham", Space: "cave", CLIKind: "claude"})

	// One-time schedule with a missing gate command must mark gate_error, disable itself,
	// send NO message to the agent, and create a plain-worded owner Inbox alert.
	sc, err := st.CreateSchedule(ctx, store.Schedule{
		ID: "c99", Name: "Reel Cutoff", Space: "cave", TargetAgentID: ag.ID,
		Kind: "at", AtUnix: time.Now().Unix() - 10, Prompt: "Post reel now",
		GateCmd: "definitely_nonexistent_crewbell_gate_cmd_xyz",
		Enabled: true, ApprovalStatus: "approved",
	})
	if err != nil {
		t.Fatal(err)
	}

	r := NewRunner(st, broker, log, Hooks{})
	got, err := r.Fire(ctx, sc.ID)
	if err != nil {
		t.Fatalf("Fire returned unexpected err: %v", err)
	}
	if got.LastStatus != "gate_error" || got.Enabled {
		t.Fatalf("expected one-time schedule marked gate_error and disabled, got status=%q enabled=%v", got.LastStatus, got.Enabled)
	}
	due, _ := broker.PullDue(ctx, ag.ID)
	if len(due) != 0 {
		t.Fatalf("broken gate must NEVER fire the scheduled prompt; got %d deliveries", len(due))
	}
	inbox, _ := st.ListInbox("open")
	found := false
	for _, it := range inbox {
		if it.RefID == "gate_error:"+sc.ID {
			found = true
			if !strings.Contains(it.Body, "did NOT run") || !strings.Contains(it.Body, "What to do:") {
				t.Fatalf("inbox alert must say run did NOT happen and what to do; got: %s", it.Body)
			}
		}
	}
	if !found {
		t.Fatalf("expected owner Inbox FYI for gate_error:%s, got %+v", sc.ID, inbox)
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

func TestCronCatchUpMinuteComparisonPreventsDoubleFire(t *testing.T) {
	ctx := context.Background()

	t.Run("restart with later second offset does not re-fire already-run minute", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open("")
		broker := delivery.NewBroker(st, log)
		ag, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Levee-Loop", Space: "projects"})

		// c1 ran at 16:10:41.
		ranAt := time.Date(2026, 12, 29, 16, 10, 41, 0, time.UTC)
		sc, _ := st.CreateSchedule(ctx, store.Schedule{
			ID: "c1", Name: "Hourly", Space: "projects", TargetAgentID: ag.ID,
			Kind: "cron", CronExpr: "10 * * * *", Prompt: "Check",
			Enabled: true, ApprovalStatus: "approved", LastRunAt: ranAt.Unix(),
		})

		// New Runner (simulating hub restart at 16:15:48) ticks at 16:16:48 (7s later offset).
		r := NewRunner(st, broker, log, Hooks{})
		r.SetNowFunc(func() time.Time { return time.Date(2026, 12, 29, 16, 16, 48, 0, time.UTC) })
		r.Tick(ctx)

		got, _ := st.GetSchedule(sc.ID)
		if got.LastRunAt != ranAt.Unix() {
			t.Fatalf("c1 re-fired across restart with different second offset: LastRunAt=%d want %d", got.LastRunAt, ranAt.Unix())
		}
	})

	t.Run("ticker drift of 1 second does not re-fire already-run minute", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open("")
		broker := delivery.NewBroker(st, log)
		ag, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Levee-Loop", Space: "projects"})

		ranAt := time.Date(2026, 12, 29, 16, 10, 5, 0, time.UTC)
		sc, _ := st.CreateSchedule(ctx, store.Schedule{
			ID: "c1", Name: "Hourly", Space: "projects", TargetAgentID: ag.ID,
			Kind: "cron", CronExpr: "10 * * * *", Prompt: "Check",
			Enabled: true, ApprovalStatus: "approved", LastRunAt: ranAt.Unix(),
		})

		r := NewRunner(st, broker, log, Hooks{})
		r.SetNowFunc(func() time.Time { return time.Date(2026, 12, 29, 16, 11, 6, 0, time.UTC) })
		r.Tick(ctx)

		got, _ := st.GetSchedule(sc.ID)
		if got.LastRunAt != ranAt.Unix() {
			t.Fatalf("c1 re-fired due to 1s ticker drift: LastRunAt=%d want %d", got.LastRunAt, ranAt.Unix())
		}
	})

	t.Run("genuinely missed slot still runs once and does not repeat", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open("")
		broker := delivery.NewBroker(st, log)
		ag, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Levee-Loop", Space: "projects"})

		// Last ran at 15:10:41; missed 16:10 while hub was down; hub ticks at 16:16:48.
		prevRun := time.Date(2026, 12, 29, 15, 10, 41, 0, time.UTC)
		sc, _ := st.CreateSchedule(ctx, store.Schedule{
			ID: "c1", Name: "Hourly", Space: "projects", TargetAgentID: ag.ID,
			Kind: "cron", CronExpr: "10 * * * *", Prompt: "Check",
			Enabled: true, ApprovalStatus: "approved", LastRunAt: prevRun.Unix(),
		})

		r := NewRunner(st, broker, log, Hooks{})
		tick1 := time.Date(2026, 12, 29, 16, 16, 48, 0, time.UTC)
		r.SetNowFunc(func() time.Time { return tick1 })
		r.Tick(ctx)

		got1, _ := st.GetSchedule(sc.ID)
		if got1.LastRunAt != tick1.Unix() || got1.LastStatus != "fired" {
			t.Fatalf("expected genuinely missed 16:10 slot to fire once, got %+v", got1)
		}

		// Next tick at 16:17:55 (even on a fresh Runner) must NOT re-fire.
		r2 := NewRunner(st, broker, log, Hooks{})
		r2.SetNowFunc(func() time.Time { return time.Date(2026, 12, 29, 16, 17, 55, 0, time.UTC) })
		r2.Tick(ctx)
		got2, _ := st.GetSchedule(sc.ID)
		if got2.LastRunAt != tick1.Unix() {
			t.Fatalf("missed slot re-fired on subsequent tick: LastRunAt=%d want %d", got2.LastRunAt, tick1.Unix())
		}
	})
}

func TestCronMissedBeyondGraceLeavesCardAndNeverRunGetsBoundedCatchUp(t *testing.T) {
	ctx := context.Background()

	t.Run("cron missed by more than grace window leaves a Missed card and stays enabled", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open("")
		broker := delivery.NewBroker(st, log)
		ag, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Insta-Graham", Space: "cave"})

		// Daily 08:00 cron; last ran yesterday 08:00; hub wakes at 09:30 (90m late > 1h grace).
		yesterday := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
		sc, _ := st.CreateSchedule(ctx, store.Schedule{
			ID: "c28", Name: "Morning Check", Space: "cave", TargetAgentID: ag.ID,
			Kind: "cron", CronExpr: "0 8 * * *", Prompt: "Check",
			Enabled: true, ApprovalStatus: "approved",
			CreatedAt: yesterday.Unix(), EnabledAt: yesterday.Unix(), LastRunAt: yesterday.Unix(),
		})

		now := time.Date(2026, 12, 29, 9, 30, 0, 0, time.UTC)
		r := NewRunner(st, broker, log, Hooks{})
		r.SetNowFunc(func() time.Time { return now })
		r.Tick(ctx)

		got, _ := st.GetSchedule(sc.ID)
		if got.LastStatus != "missed" || !got.Enabled {
			t.Fatalf("expected cron marked missed while staying enabled, got status=%q enabled=%v", got.LastStatus, got.Enabled)
		}
		inbox, _ := st.ListInbox("open")
		found := 0
		for _, it := range inbox {
			if it.Kind == "fyi" && it.RefID == sc.ID && strings.Contains(it.Title, "Missed") {
				found++
			}
		}
		if found != 1 {
			t.Fatalf("expected 1 Missed Inbox card for %s, got %d (%+v)", sc.ID, found, inbox)
		}

		// Subsequent tick 5m later must NOT create a duplicate Missed card.
		r.SetNowFunc(func() time.Time { return now.Add(5 * time.Minute) })
		r.Tick(ctx)
		inbox2, _ := st.ListInbox("open")
		if len(inbox2) != len(inbox) {
			t.Fatalf("subsequent tick created duplicate Missed card: before=%d after=%d", len(inbox), len(inbox2))
		}
	})

	t.Run("never-run cron catches up slot after creation/enable, but ignores slots before creation or switch-on", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open("")
		broker := delivery.NewBroker(st, log)
		ag, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Insta-Graham", Space: "cave"})

		// 1. Created & enabled at 08:00, cron at 08:15, never ran, hub comes up at 08:30 -> MUST catch up!
		created0800 := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
		scCatch, _ := st.CreateSchedule(ctx, store.Schedule{
			ID: "c32", Name: "FirstRunCatchUp", Space: "cave", TargetAgentID: ag.ID,
			Kind: "cron", CronExpr: "15 8 * * *", Prompt: "Run",
			Enabled: true, ApprovalStatus: "approved",
			CreatedAt: created0800.Unix(), EnabledAt: created0800.Unix(),
		})

		// 2. Created at 08:20 (AFTER the 08:15 slot), ticked at 08:30 -> must NOT fire for 08:15!
		created0820 := time.Date(2026, 12, 29, 8, 20, 0, 0, time.UTC)
		scAfterCreate, _ := st.CreateSchedule(ctx, store.Schedule{
			ID: "c33", Name: "CreatedAfterSlot", Space: "cave", TargetAgentID: ag.ID,
			Kind: "cron", CronExpr: "15 8 * * *", Prompt: "Run",
			Enabled: true, ApprovalStatus: "approved",
			CreatedAt: created0820.Unix(), EnabledAt: created0820.Unix(),
		})

		// 3. Created at 08:00 paused, switched on at 08:25 (AFTER 08:15 slot), ticked at 08:30 -> must NOT fire for 08:15!
		enabled0825 := time.Date(2026, 12, 29, 8, 25, 0, 0, time.UTC)
		scSwitchedOn, _ := st.CreateSchedule(ctx, store.Schedule{
			ID: "c34", Name: "SwitchedOnAfterSlot", Space: "cave", TargetAgentID: ag.ID,
			Kind: "cron", CronExpr: "15 8 * * *", Prompt: "Run",
			Enabled: true, ApprovalStatus: "approved",
			CreatedAt: created0800.Unix(), EnabledAt: enabled0825.Unix(),
		})

		r := NewRunner(st, broker, log, Hooks{})
		r.SetNowFunc(func() time.Time { return time.Date(2026, 12, 29, 8, 30, 0, 0, time.UTC) })
		r.Tick(ctx)

		gotCatch, _ := st.GetSchedule(scCatch.ID)
		if gotCatch.LastStatus != "fired" {
			t.Fatalf("never-run cron created before 08:15 should catch up, got %+v", gotCatch)
		}
		gotAfter, _ := st.GetSchedule(scAfterCreate.ID)
		if gotAfter.LastRunAt != 0 {
			t.Fatalf("cron created at 08:20 must NOT fire for 08:15 slot, got %+v", gotAfter)
		}
		gotSwitched, _ := st.GetSchedule(scSwitchedOn.ID)
		if gotSwitched.LastRunAt != 0 {
			t.Fatalf("cron switched on at 08:25 must NOT fire for 08:15 slot, got %+v", gotSwitched)
		}
	})
}
