package store

import (
	"context"
	"testing"
)

func TestExplicitIDRaisesCounterInSameTx(t *testing.T) {
	ctx := context.Background()

	t.Run("rule", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		if _, err := st.CreateRule(ctx, Rule{ID: "r1", Space: "projects", Text: "First rule", Status: "active"}); err != nil {
			t.Fatalf("explicit r1: %v", err)
		}
		if _, err := st.CreateRule(ctx, Rule{ID: "r6", Space: "projects", Text: "Sixth rule", Status: "active"}); err != nil {
			t.Fatalf("explicit r6: %v", err)
		}
		// Lower explicit ID must not move the counter backwards.
		if _, err := st.CreateRule(ctx, Rule{ID: "r3", Space: "projects", Text: "Third rule", Status: "active"}); err != nil {
			t.Fatalf("explicit r3: %v", err)
		}
		auto, err := st.CreateRule(ctx, Rule{Space: "projects", Text: "Auto rule", Status: "active"})
		if err != nil {
			t.Fatalf("auto rule after explicit r6 failed: %v", err)
		}
		if auto.ID != "r7" {
			t.Fatalf("expected auto rule id r7, got %q", auto.ID)
		}
	})

	t.Run("agent", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		if _, err := st.CreateAgent(ctx, Agent{ID: "a1", CanonicalName: "Alpha", Space: "projects"}); err != nil {
			t.Fatalf("explicit a1: %v", err)
		}
		if _, err := st.CreateAgent(ctx, Agent{ID: "a14", CanonicalName: "Ken", Space: "projects"}); err != nil {
			t.Fatalf("explicit a14: %v", err)
		}
		// Failed insert (duplicate name in same space) must roll back counter bump too.
		if _, err := st.CreateAgent(ctx, Agent{ID: "a99", CanonicalName: "Ken", Space: "projects"}); err != ErrNameTaken {
			t.Fatalf("expected ErrNameTaken for duplicate name, got %v", err)
		}
		auto, err := st.CreateAgent(ctx, Agent{CanonicalName: "NextAgent", Space: "projects"})
		if err != nil {
			t.Fatalf("auto agent after explicit a14 failed: %v", err)
		}
		if auto.ID != "a15" {
			t.Fatalf("expected auto agent id a15 (and rolled-back a99 not bumped), got %q", auto.ID)
		}
	})

	t.Run("schedule", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		if _, err := st.CreateSchedule(ctx, Schedule{ID: "c1", Name: "First", Space: "projects", Kind: "cron", CronExpr: "0 9 * * *"}); err != nil {
			t.Fatalf("explicit c1: %v", err)
		}
		if _, err := st.CreateSchedule(ctx, Schedule{ID: "c41", Name: "Forty-first", Space: "projects", Kind: "cron", CronExpr: "0 10 * * *"}); err != nil {
			t.Fatalf("explicit c41: %v", err)
		}
		auto, err := st.CreateSchedule(ctx, Schedule{Name: "Auto", Space: "projects", Kind: "cron", CronExpr: "0 11 * * *"})
		if err != nil {
			t.Fatalf("auto schedule after explicit c41 failed: %v", err)
		}
		if auto.ID != "c42" {
			t.Fatalf("expected auto schedule id c42, got %q", auto.ID)
		}
	})

	t.Run("task", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		if _, err := st.CreateTask(ctx, Task{ID: "t155", Space: "projects", Title: "Explicit task"}); err != nil {
			t.Fatalf("explicit t155: %v", err)
		}
		auto, err := st.CreateTask(ctx, Task{Space: "projects", Title: "Auto task"})
		if err != nil {
			t.Fatalf("auto task after explicit t155 failed: %v", err)
		}
		if auto.ID != "t156" {
			t.Fatalf("expected auto task id t156, got %q", auto.ID)
		}
	})
}
