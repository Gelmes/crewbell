package ondemand

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestWorkdayKeyAndLaunchMode(t *testing.T) {
	loc := time.FixedZone("PST", -8*3600)
	// 01:00 AM on Dec 23 with 03:30 cutoff belongs to workday 2026-12-22.
	t1am := time.Date(2026, 12, 23, 1, 0, 0, 0, loc)
	if got := WorkdayKey(t1am, "03:30"); got != "2026-12-22" {
		t.Fatalf("expected 2026-12-22 at 01:00, got %s", got)
	}
	// 03:30 AM on Dec 23 rolls over to 2026-12-23.
	t330 := time.Date(2026, 12, 23, 3, 30, 0, 0, loc)
	if got := WorkdayKey(t330, "03:30"); got != "2026-12-23" {
		t.Fatalf("expected 2026-12-23 at 03:30, got %s", got)
	}

	a := store.Agent{
		ID: "a1", CanonicalName: "api", LastConversationID: "sess-1",
		LastSessionDay: "2026-12-22", ContextTokens: 50000, ContextLimitTokens: 120000,
	}
	// Same workday at 01:00 -> resume; mid-day sleep does not need agent-written handoff.
	if mode := ChooseLaunchMode(a, t1am, "03:30", false); mode != "resume" {
		t.Fatalf("expected resume at 01:00 same workday, got %s", mode)
	}
	if NeedsAgentHandoff(a, "owner_sleep", t1am, "03:30") {
		t.Fatalf("mid-day resume sleep should not require agent-written handoff")
	}
	// After 03:30 cutoff -> fresh + needs agent handoff.
	if mode := ChooseLaunchMode(a, t330, "03:30", false); mode != "fresh" {
		t.Fatalf("expected fresh after cutoff, got %s", mode)
	}
	if !NeedsAgentHandoff(a, "day_end", t330, "03:30") {
		t.Fatalf("day_end sleep must request agent-written handoff")
	}
	// Oversized context -> fresh even on same workday.
	a.ContextTokens = 130000
	if mode := ChooseLaunchMode(a, t1am, "03:30", false); mode != "fresh" {
		t.Fatalf("expected fresh when context >= limit, got %s", mode)
	}
	if !NeedsAgentHandoff(a, "owner_sleep", t1am, "03:30") {
		t.Fatalf("oversized context sleep must request agent-written handoff")
	}
}

func TestParseClaudeTranscriptUsage(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "session.jsonl")
	data := strings.Join([]string{
		`{"type":"user","message":{"role":"user","content":"hi"}}`,
		`{"type":"assistant","message":{"role":"assistant","usage":{"input_tokens":1000,"cache_read_input_tokens":4000,"cache_creation_input_tokens":500,"output_tokens":200}}}`,
		`{"type":"assistant","message":{"role":"assistant","usage":{"input_tokens":1200,"cache_read_input_tokens":9000,"cache_creation_input_tokens":300,"output_tokens":450}}}`,
	}, "\n")
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	ctxTok, totIn, totOut, ok := ParseClaudeTranscriptUsage(p)
	if !ok || ctxTok != 10500 || totIn != 16000 || totOut != 650 {
		t.Fatalf("unexpected usage: ctx=%d in=%d out=%d ok=%v", ctxTok, totIn, totOut, ok)
	}
}

type fakeActions struct {
	busy    map[string]bool
	slept   []string
	woken   []string
}

func (f *fakeActions) IsAgentBusy(_ context.Context, id string) bool { return f.busy[id] }
func (f *fakeActions) SleepAgent(_ context.Context, id, _ string) error {
	f.slept = append(f.slept, id)
	return nil
}
func (f *fakeActions) WakeAgent(_ context.Context, id string) error {
	f.woken = append(f.woken, id)
	return nil
}

func TestSchedulerNeverKillsBusyAndRespectsAlwaysOn(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	log, _ := events.Open("")

	aIdle, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "idle-wd", Space: "s", RunStyle: "workday", Status: "online", LastSessionDay: "2026-12-22"})
	aBusy, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "busy-wd", Space: "s", RunStyle: "workday", Status: "online", LastSessionDay: "2026-12-22"})
	_, _ = st.CreateAgent(ctx, store.Agent{CanonicalName: "lead", Space: "s", RunStyle: "always-on", Status: "online", LastSessionDay: "2026-12-22"})

	fa := &fakeActions{busy: map[string]bool{aBusy.ID: true}}
	sc := NewScheduler(st, log, fa)
	loc := time.FixedZone("PST", -8*3600)
	sc.nowFn = func() time.Time { return time.Date(2026, 12, 23, 3, 35, 0, 0, loc) }

	sc.Tick(ctx)
	if len(fa.slept) != 1 || fa.slept[0] != aIdle.ID {
		t.Fatalf("expected only idle workday agent %s to sleep, got %v", aIdle.ID, fa.slept)
	}
	// Once busy agent finishes its turn, next tick sleeps it cleanly.
	fa.busy[aBusy.ID] = false
	sc.Tick(ctx)
	if len(fa.slept) != 3 && !strings.Contains(strings.Join(fa.slept, ","), aBusy.ID) {
		t.Fatalf("expected busy agent %s to sleep on next tick once idle, got %v", aBusy.ID, fa.slept)
	}
}
