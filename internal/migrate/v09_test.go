package migrate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/store"
)

func TestImportV09RealPeerlink09170Shapes(t *testing.T) {
	src := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Real peerlink 0.9.170 file shapes (sanitized fixture).
	write("config.json", `{
		"folder_spaces": {"/proj/ig": "content", "/proj/api": "projects"},
		"agent_spaces": {"a5": "content"},
		"space_leads": {"content": "insta-graham"},
		"sessions": {
			"sid-ig-1": {"nickname": "insta-graham", "role": "IG Poster"},
			"agy-9999": {"nickname": "builder", "role": "Builder"}
		}
	}`)
	write("agents.json", `{
		"agents": [
			{"id":"a4","name":"insta-graham","cwd":"/proj/ig","sid":"sid-ig-OLD","summary":"Stale","seen":1797000000.0,"active":1797000000.0},
			{"id":"a5","name":"insta-graham","cwd":"/proj/ig","sid":"sid-ig-1","summary":"Posts daily","seen":1798000000.5,"active":1798000000.5},
			{"id":"a12","name":"builder","cwd":"/proj/api","sid":"agy-9999","summary":"Builds","seen":1798000010.2,"active":1798000010.2}
		],
		"sessions": {},
		"seq": 54,
		"succeeded_by": {}
	}`)
	write("tasks.json", `[
		{
			"id":"t95","title":"Ship reel","owner":"insta-graham","space":"content","status":"in_progress",
			"requester":{"id":"a1","name":"lead"},"jira":"IG-42",
			"log":[{"ts":1798000010,"by":"a5","text":"Drafted script"}]
		}
	]`)
	write("rules.json", `[
		{"id":"r5","space":"","text":"Never push","status":"active","requester":{"id":"a1","name":"lead"}}
	]`)
	write("schedules.json", `[
		{"id":"c6","folder":"/proj/ig","agent":"insta-graham","cron":"0 9 * * *","gate":"powershell -NoProfile -Command \"exit 0\"","prompt":"Post today","start":true,"status":"active","runs":14,"last_run":1797990000},
		{"id":"c3","folder":"/proj/ig","agent":"insta-graham","at":1796869800.0,"prompt":"Old one-off","status":"done","runs":1,"last_run":1796869804.1},
		{"id":"c28","folder":"/proj/ig","agent":"insta-graham","cron":"0 10 * * 1","prompt":"Monday summary","status":"active"}
	]`)
	// Append-only messages.jsonl with patch lines & reply_to: m1638 answered via reply_to, m1639 patched handled, m1640 stays open with default timer.
	write("messages.jsonl", strings.Join([]string{
		`{"id":"m1638","ts":1797999900,"from":"a5","to":"user","from_space":"content","text":"Replied question?","expects_reply":true}`,
		`{"id":"m1638r","ts":1797999950,"from":"user","to":"a5","reply_to":"m1638","text":"Yes"}`,
		`{"id":"m1639","ts":1798000000,"from":"a5","to":"user","from_space":"content","text":"Old question?","expects_reply":true}`,
		`{"id":"m1639","handled":true,"inbox_done":true}`,
		`{"id":"m1640","ts":1798000100,"from":"a5","to":"user","from_space":"content","task_id":"t95","text":"Approve reel?","options":["Yes","No"],"expects_reply":true}`,
		`{"id":"m1640","default":"Yes","default_at":1798099999}`,
	}, "\n")+"\n")

	// 1. Dry-run matches exact source counts & derives counters above max IDs.
	dry, err := ImportV09(context.Background(), src, nil, true)
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if dry.Agents != 3 || dry.ResumableID != 2 || len(dry.RetiredDuplicates) != 1 || dry.Tasks != 1 || dry.Rules != 1 || dry.Schedules != 3 || dry.SchedulesActive != 2 || dry.SchedulesDone != 1 || dry.OpenInboxItems != 1 {
		t.Fatalf("unexpected dry-run counts: %+v", dry)
	}
	if dry.Counters["agent"] != 54 || dry.Counters["task"] != 95 || dry.Counters["rule"] != 5 || dry.Counters["schedule"] != 28 || dry.Counters["msg"] != 1640 {
		t.Fatalf("unexpected derived counters: %+v", dry.Counters)
	}

	// 2. Real import into SQLite.
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	rep, err := ImportV09(context.Background(), src, st, false)
	if err != nil {
		t.Fatalf("import failed: %v", err)
	}
	a5, _ := st.GetAgent("a5")
	if a5.Status != "held" || a5.Role != "IG Poster" || a5.LastConversationID != "sid-ig-1" || a5.CLIKind != "claude" {
		t.Fatalf("a5 should be imported held with newer SID & role: %+v", a5)
	}
	a4, _ := st.GetAgent("a4")
	if a4.RetiredAt == 0 || a4.Status != "retired" || a4.LastConversationID != "" {
		t.Fatalf("stale duplicate a4 should be imported retired & non-resumable: %+v", a4)
	}
	a12, _ := st.GetAgent("a12")
	if a12.CLIKind != "agy" || a12.Role != "Builder" {
		t.Fatalf("a12 agy/role mismatch: %+v", a12)
	}
	tk, _ := st.GetTask("t95")
	if tk.OwnerAgentID != "a5" || len(tk.Notes) != 1 || tk.Notes[0].Text != "Drafted script" || !strings.Contains(tk.Title, "IG-42") {
		t.Fatalf("task log/owner/jira not preserved: %+v", tk)
	}
	// Done one-off schedule c3 MUST stay done and never queue approval.
	c3, _ := st.GetSchedule("c3")
	if c3.Enabled || c3.LastStatus != "done" || c3.LastRunAt == 0 || c3.ApprovalStatus != "done" {
		t.Fatalf("done one-off c3 would re-fire if unpaused: %+v", c3)
	}
	// Active gated+start schedule c6 imported paused with folder, start, gate, last_run, and pending_approval.
	c6, _ := st.GetSchedule("c6")
	if c6.Enabled || c6.Cwd != "/proj/ig" || !c6.StartIfOffline || c6.ApprovalStatus != "pending_approval" || c6.LastRunAt != 1797990000 {
		t.Fatalf("active schedule c6 mismatch: %+v", c6)
	}
	// Only m1640 (not patched-closed m1639) is open in Inbox, with its timer intact.
	// Imported schedules must NOT flood the Inbox with schedule_approval items.
	inbox, _ := st.ListInbox("open")
	foundQ, foundScheduleApproval := false, false
	for _, it := range inbox {
		if it.Kind == "question" {
			if it.RefID == "m1639" {
				t.Fatalf("patched-closed m1639 should not be imported as open inbox item")
			}
			if it.RefID == "m1640" && it.DefaultValue == "Yes" && it.DefaultAt == 1798099999 {
				foundQ = true
			}
		}
		if it.Kind == "schedule_approval" {
			foundScheduleApproval = true
		}
	}
	if !foundQ || foundScheduleApproval {
		t.Fatalf("expected open m1640 with timer and zero auto-created schedule_approval items, got %+v", inbox)
	}
	// Next created task must be t96 (no collision with t1..t95).
	nextT, _ := st.CreateTask(context.Background(), store.Task{Title: "New task", Space: "content"})
	if nextT.ID != "t96" {
		t.Fatalf("expected next task t96, got %s", nextT.ID)
	}
	// Idempotent re-run skips online agents.
	_, _ = st.UpdateAgentFields(context.Background(), "a5", func(a *store.Agent) { a.Status = "online" })
	rep2, err := ImportV09(context.Background(), src, st, false)
	if err != nil || rep2.SkippedOnline != 1 || rep.Agents != 3 {
		t.Fatalf("unexpected idempotent re-run: %+v err=%v", rep2, err)
	}
}

func TestImportSafeOnlyTouchesHeldAgentsAndSkipsMirroredInbox(t *testing.T) {
	src := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("config.json", `{"sessions":{},"agent_spaces":{"a3":"cave","a63":"cave"}}`)
	write("agents.json", `{
		"a3":  {"id":"a3","name":"Levee Loop","cwd":"/proj","sid":"old-levee-sid"},
		"a63": {"id":"a63","name":"Cal-Ender","cwd":"/cal","sid":"new-cal-sid"}
	}`)
	write("messages.jsonl", `{"id":"m2001","from":"a63","to":"user","text":"Open PL question","expects_reply":true,"ts":1798000000}`+"\n")

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	// Pre-existing sleeping (non-held) agent a3 with a newer Crewbell conv ID, plus held agent a63.
	_, _ = st.CreateAgent(ctx, store.Agent{ID: "a3", CanonicalName: "Levee Loop", Space: "cave", Status: "sleeping", LastConversationID: "crewbell-live-sid"})
	_, _ = st.CreateAgent(ctx, store.Agent{ID: "a63", CanonicalName: "Cal-Ender", Space: "cave", Status: "held", LastConversationID: "stale-cal-sid"})
	// Pre-existing mirrored peerlink card in Inbox.
	_, _ = st.CreateInboxItem(ctx, store.InboxItem{
		Kind:        "question",
		AgentID:     "a63",
		Space:       "cave",
		Title:       "Mirrored Q",
		PayloadJSON: `{"via":"peerlink","peerlink_kind":"question","peerlink_id":"m2001","peerlink_who":"Cal-Ender"}`,
	})

	rep, err := ImportV09(ctx, src, st, false)
	if err != nil {
		t.Fatalf("ImportV09 failed: %v", err)
	}

	// Non-held sleeping agent a3 MUST NOT be overwritten!
	gotA3, _ := st.GetAgent("a3")
	if gotA3.LastConversationID != "crewbell-live-sid" {
		t.Fatalf("non-held agent a3 was overwritten: got conv=%q", gotA3.LastConversationID)
	}
	// Held agent a63 SHOULD be updated.
	gotA63, _ := st.GetAgent("a63")
	if gotA63.LastConversationID != "new-cal-sid" {
		t.Fatalf("held agent a63 was not updated: got conv=%q", gotA63.LastConversationID)
	}
	// Mirrored cards exist -> Inbox import MUST be skipped (no duplicate open Inbox items).
	if rep.SkippedInboxMirrored != 1 {
		t.Fatalf("expected SkippedInboxMirrored=1, got %+v", rep)
	}
	inbox, _ := st.ListInbox("open")
	if len(inbox) != 1 {
		t.Fatalf("expected 1 open inbox item (no duplicate imported), got %d: %+v", len(inbox), inbox)
	}
}
