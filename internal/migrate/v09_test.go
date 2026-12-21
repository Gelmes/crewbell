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
