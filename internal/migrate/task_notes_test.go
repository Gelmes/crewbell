package migrate

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/crewbell/crewbell/internal/store"
)

func TestImportTaskNotesMatchesIDAndTitleAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed Crewbell with:
	// - t69: matching ID and title, currently has 2 of 4 peerlink notes
	// - t152: same ID as peerlink, DIFFERENT title (must NOT be touched)
	_, err = st.CreateTask(ctx, store.Task{
		ID:        "t69",
		Space:     "cave",
		Status:    "in_progress",
		Title:     "E-013 14-day content loop",
		CreatedAt: 1797880037,
		UpdatedAt: 1797966451,
		Notes: []store.TaskNote{
			{By: "Insta-Graham", Text: "Day 1 live", Ts: 1797880051},
			{By: "Insta-Graham", Text: "Day 2 skipped", Ts: 1797966451},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	orig69, _ := st.GetTask("t69")
	_, err = st.CreateTask(ctx, store.Task{
		ID:     "t152",
		Space:  "projects",
		Status: "open",
		Title:  "Review faa8bee",
		Notes: []store.TaskNote{
			{By: "Peers-Morgan", Text: "Crewbell review note", Ts: 1798580000},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Fake ~/.peerlink directory (read-only input).
	plDir := t.TempDir()
	tasksJSON := `[
		{
			"id": "t69",
			"title": "E-013 14-day content loop",
			"space": "cave",
			"status": "in_progress",
			"jira": [],
			"log": [
				{"by": "Insta-Graham", "text": "Day 1 live", "ts": 1797880051.4},
				{"by": "Insta-Graham", "text": "Day 2 skipped", "ts": 1797966451.9},
				{"by": "Insta-Graham", "text": "Day 3 live", "ts": 1798052851.2},
				{"by": "Insta-Graham", "text": "Day 4 live", "ts": 1798139251.7}
			]
		},
		{
			"id": "t152",
			"title": "Gemma-Thumbs thumbnail batch",
			"space": "cave",
			"status": "done",
			"log": [
				{"by": "Gemma-Thumbs", "text": "Peerlink note that must NOT leak into Crewbell t152", "ts": 1798500000}
			]
		},
		{
			"id": "t153",
			"title": "Peerlink-only task not in Crewbell",
			"space": "cave",
			"status": "open",
			"jira": "PROJ-99",
			"log": [
				{"by": "Ken Johnson", "text": "Should not create t153", "ts": 1798510000}
			]
		}
	]`
	tasksPath := filepath.Join(plDir, "tasks.json")
	if err := os.WriteFile(tasksPath, []byte(tasksJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(tasksPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run reports exact diff and writes nothing.
	dryRep, err := ImportTaskNotes(ctx, plDir, st, true)
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if !dryRep.DryRun || dryRep.TasksUpdated != 1 || dryRep.NotesAdded != 2 || dryRep.SkippedMissing != 1 || len(dryRep.SkippedTitleMismatch) != 1 {
		t.Fatalf("unexpected dry-run report: %+v", dryRep)
	}
	if dryRep.SkippedTitleMismatch[0].ID != "t152" {
		t.Fatalf("expected t152 in title mismatch list: %+v", dryRep.SkippedTitleMismatch)
	}
	if got, _ := st.GetTask("t69"); len(got.Notes) != 2 {
		t.Fatalf("dry-run must not modify DB; t69 has %d notes", len(got.Notes))
	}

	// 2. Live run backfills the 2 missing notes onto t69, leaves t152 untouched, does not create t153.
	rep1, err := ImportTaskNotes(ctx, plDir, st, false)
	if err != nil {
		t.Fatalf("live import failed: %v", err)
	}
	if rep1.TasksUpdated != 1 || rep1.NotesAdded != 2 || rep1.SkippedMissing != 1 || len(rep1.SkippedTitleMismatch) != 1 {
		t.Fatalf("unexpected live report: %+v", rep1)
	}
	got69, err := st.GetTask("t69")
	if err != nil || len(got69.Notes) != 4 {
		t.Fatalf("expected t69 to have 4 notes, got (%d, %v)", len(got69.Notes), err)
	}
	if got69.UpdatedAt != orig69.UpdatedAt {
		t.Fatalf("import must preserve task updated_at: got %d, want %d", got69.UpdatedAt, orig69.UpdatedAt)
	}
	if got69.Notes[2].Text != "Day 3 live" || got69.Notes[3].Text != "Day 4 live" {
		t.Fatalf("unexpected merged notes order: %+v", got69.Notes)
	}
	got152, err := st.GetTask("t152")
	if err != nil || len(got152.Notes) != 1 || got152.Notes[0].Text != "Crewbell review note" {
		t.Fatalf("t152 must NOT be modified on title mismatch: %+v", got152.Notes)
	}
	if _, err := st.GetTask("t153"); err != store.ErrNotFound {
		t.Fatalf("t153 should not be created, got err=%v", err)
	}

	// 3. Running a second time changes nothing at all.
	rep2, err := ImportTaskNotes(ctx, plDir, st, false)
	if err != nil {
		t.Fatalf("second run failed: %v", err)
	}
	if rep2.TasksUpdated != 0 || rep2.NotesAdded != 0 || rep2.Unchanged != 1 {
		t.Fatalf("second run must change nothing, got: %+v", rep2)
	}
	got69After, _ := st.GetTask("t69")
	if len(got69After.Notes) != 4 || got69After.UpdatedAt != got69.UpdatedAt {
		t.Fatalf("second run altered t69: before=%+v after=%+v", got69, got69After)
	}

	// 4. ~/.peerlink was read-only (no files added, tasks.json untouched).
	entries, _ := os.ReadDir(plDir)
	afterInfo, _ := os.Stat(tasksPath)
	if len(entries) != 1 || !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatalf("source peerlink dir was unexpectedly modified")
	}
}
