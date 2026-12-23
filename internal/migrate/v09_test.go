package migrate

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/crewbell/crewbell/internal/store"
)

func TestImportV09ReadOnlyPreservesConversationIDsAndCounters(t *testing.T) {
	src := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("config.json", `{"folder_spaces":{"/projects/acme/api":"acme"},"space_leads":{"acme":"a1"}}`)
	write("agents.json", `{
		"a1": {"id":"a1","name":"api","cwd":"/projects/acme/api","sid":"11111111-2222-3333-4444-555555555555","summary":"Orders API"},
		"a2": {"id":"a2","name":"docs","cwd":"/projects/acme/api","sid":"agy-99999999-aaaa-bbbb-cccc-dddddddddddd","summary":"Docs"}
	}`)
	write("tasks.json", `[{"id":"t60","owner_agent":"a1","space":"acme","status":"in_progress","title":"Ship pagination","notes":[{"by":"a1","text":"WIP"}]}]`)
	write("rules.json", `[{"id":"r1","space":"","text":"Keep replies concise","status":"active"}]`)
	write("counters.json", `{"msg":1250,"task":71,"rule":5,"agent":12}`)

	// Dry-run reads without needing a store.
	dry, err := ImportV09(context.Background(), src, nil, true)
	if err != nil || dry.Agents != 2 || dry.ResumableID != 2 || dry.Tasks != 1 || dry.Rules != 1 {
		t.Fatalf("unexpected dry-run report: %+v err=%v", dry, err)
	}

	// Real import into in-memory SQLite.
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	rep, err := ImportV09(context.Background(), src, st, false)
	if err != nil || rep.Agents != 2 {
		t.Fatalf("import failed: %+v err=%v", rep, err)
	}
	a1, err := st.GetAgent("a1")
	if err != nil || a1.LastConversationID != "11111111-2222-3333-4444-555555555555" || a1.CLIKind != "claude" {
		t.Fatalf("a1 not preserved cleanly: %+v err=%v", a1, err)
	}
	a2, err := st.GetAgent("a2")
	if err != nil || a2.LastConversationID != "agy-99999999-aaaa-bbbb-cccc-dddddddddddd" || a2.CLIKind != "agy" {
		t.Fatalf("a2 agy sid not preserved: %+v err=%v", a2, err)
	}
	// Next agent allocated must not collide with imported counter (12 -> a13).
	aNext, err := st.CreateAgent(context.Background(), store.Agent{CanonicalName: "web", Space: "acme"})
	if err != nil || aNext.ID != "a13" {
		t.Fatalf("expected counter preserved (a13), got %+v err=%v", aNext, err)
	}
}

func TestImportV09SchedulesInboxTimersAndIdempotency(t *testing.T) {
	src := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("config.json", `{"folder_spaces":{"/ig":"content"},"space_leads":{"content":"insta-graham"}}`)
	write("agents.json", `{
		"a5": {"id":"a5","name":"insta-graham","cwd":"/ig","sid":"sid-ig-1","role":"IG Poster","summary":"Posts daily"}
	}`)
	write("schedules.json", `[
		{"id":"c6","name":"Daily Post","space":"content","target":"insta-graham","cron":"0 9 * * *","gate":"check.ps1","prompt":"Post today","start_if_offline":true},
		{"id":"c7","name":"Monday Summary","space":"content","target":"insta-graham","cron":"0 10 * * 1","prompt":"Summarize week"}
	]`)
	write("messages.json", `[
		{"id":"m500","ts":1798000000,"from_agent":"a5","to":"user","space":"content","task_id":"t60","text":"Approve reel?","options":["Yes","No"],"default":"Yes","default_at":1798099999,"expects_reply":true,"handled":false,"inbox_done":false}
	]`)
	write("rules.json", `[{"id":"r1","space":"","text":"Never push","status":"active"}]`)
	write("counters.json", `{"schedule":21,"msg":500}`)

	// 1. Dry-run reports schedules & open inbox items without writing.
	dry, err := ImportV09(context.Background(), src, nil, true)
	if err != nil || dry.Schedules != 2 || dry.OpenInboxItems != 1 {
		t.Fatalf("unexpected dry-run: %+v err=%v", dry, err)
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 2. Real import: schedules are paused, gated schedule queues approval, inbox timer preserved, lead mapped to a5.
	rep, err := ImportV09(context.Background(), src, st, false)
	if err != nil || rep.Schedules != 2 || rep.OpenInboxItems != 1 {
		t.Fatalf("import failed: %+v err=%v", rep, err)
	}
	sp, _ := st.GetSpace("content")
	if sp.LeadAgent != "a5" {
		t.Fatalf("expected space lead mapped to a5, got %q", sp.LeadAgent)
	}
	c6, err := st.GetSchedule("c6")
	if err != nil || c6.Enabled || c6.ApprovalStatus != "pending_approval" || c6.TargetAgentID != "a5" {
		t.Fatalf("expected c6 paused & pending_approval targeting a5, got %+v err=%v", c6, err)
	}
	c7, err := st.GetSchedule("c7")
	if err != nil || c7.Enabled || c7.ApprovalStatus != "approved" {
		t.Fatalf("expected c7 paused & approved, got %+v err=%v", c7, err)
	}
	inbox, _ := st.ListInbox("open")
	foundQ, foundSchedApp := false, false
	for _, it := range inbox {
		if it.Kind == "question" && it.DefaultValue == "Yes" && it.DefaultAt == 1798099999 {
			foundQ = true
		}
		if it.Kind == "schedule_approval" && it.RefID == "c6" {
			foundSchedApp = true
		}
	}
	if !foundQ || !foundSchedApp {
		t.Fatalf("expected open question with timer AND c6 schedule approval, got %+v", inbox)
	}

	// 3. Mark a5 online, then re-run import idempotently -> a5 is NOT clobbered and no duplicates created.
	_, _ = st.UpdateAgentFields(context.Background(), "a5", func(a *store.Agent) { a.Status = "online" })
	rep2, err := ImportV09(context.Background(), src, st, false)
	if err != nil || rep2.SkippedOnline != 1 {
		t.Fatalf("expected idempotent re-run to skip online a5, got %+v err=%v", rep2, err)
	}
}
