package store

import (
	"context"
	"testing"
	"time"
)

func TestStoreAgentsSharedFolderAndCanonicalNames(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	if err := s.UpsertSpace(ctx, Space{Name: "acme", Description: "Core team"}); err != nil {
		t.Fatalf("upsert space: %v", err)
	}
	// Two agents intentionally sharing one folder keep their own IDs and canonical names.
	a1, err := s.CreateAgent(ctx, Agent{CanonicalName: "acme-lead", Space: "acme", Cwd: "/projects/acme", CLIKind: "claude"})
	if err != nil {
		t.Fatalf("create a1: %v", err)
	}
	a2, err := s.CreateAgent(ctx, Agent{CanonicalName: "docs", Space: "acme", Cwd: "/projects/acme", CLIKind: "agy"})
	if err != nil {
		t.Fatalf("create a2: %v", err)
	}
	if a1.ID != "a1" || a2.ID != "a2" {
		t.Fatalf("expected monotonic a1/a2, got %s/%s", a1.ID, a2.ID)
	}
	list, err := s.ListAgents("acme")
	if err != nil || len(list) != 2 {
		t.Fatalf("expected 2 agents in acme, got %d (err=%v)", len(list), err)
	}
	// Colliding canonical_name (case-insensitive) in the same space is refused with ErrNameTaken.
	if _, err := s.CreateAgent(ctx, Agent{CanonicalName: "DOCS", Space: "acme"}); err != ErrNameTaken {
		t.Fatalf("expected ErrNameTaken on duplicate name in space, got %v", err)
	}
}

func TestStoreTasksAndRules(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	parent, err := s.CreateTask(ctx, Task{OwnerAgentID: "a1", Space: "acme", Title: "Ship pagination"})
	if err != nil || parent.ID != "t1" {
		t.Fatalf("create parent task: %+v err=%v", parent, err)
	}
	updated, err := s.UpdateTaskStatus(ctx, parent.ID, "in_progress", &TaskNote{By: "a1", Text: "API ready"})
	if err != nil || updated.Status != "in_progress" || len(updated.Notes) != 1 {
		t.Fatalf("update task failed: %+v err=%v", updated, err)
	}

	r, err := s.CreateRule(ctx, Rule{Space: "", Text: "Keep replies concise", Status: "active"})
	if err != nil || r.ID != "r1" {
		t.Fatalf("create rule: %+v err=%v", r, err)
	}
	rules, err := s.ListRules("acme", true)
	if err != nil || len(rules) != 1 {
		t.Fatalf("list rules: %d err=%v", len(rules), err)
	}
}

func TestStoreInboxSafetyPolicyEnforces24hMinimum(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	now := time.Now().Unix()

	// 30-minute default must be rejected by the Inbox-safety policy.
	_, err = s.CreateInboxItem(ctx, InboxItem{
		Kind:         "question",
		AgentID:      "a2",
		Space:        "acme",
		Title:        "Deploy now?",
		Options:      []string{"Yes", "No"},
		DefaultValue: "Yes",
		CreatedAt:    now,
		DefaultAt:    now + 30*60,
	})
	if err == nil {
		t.Fatalf("expected 30m default to be rejected by inbox-safety policy")
	}

	// Omitted DefaultAt automatically defaults to >= 24h.
	okItem, err := s.CreateInboxItem(ctx, InboxItem{
		Kind:         "question",
		AgentID:      "a2",
		Space:        "acme",
		Title:        "Deploy now?",
		Options:      []string{"Yes", "No"},
		DefaultValue: "Yes",
		CreatedAt:    now,
	})
	if err != nil {
		t.Fatalf("expected valid inbox item, got err=%v", err)
	}
	if okItem.DefaultAt-okItem.CreatedAt < MinDefaultDelaySeconds {
		t.Fatalf("expected default delay >= 24h, got %ds", okItem.DefaultAt-okItem.CreatedAt)
	}

	resolved, err := s.ResolveInboxItem(ctx, okItem.ID, "Yes")
	if err != nil || resolved.Status != "resolved" || resolved.Resolution != "Yes" {
		t.Fatalf("resolve failed: %+v err=%v", resolved, err)
	}
}

func TestMigrationTxIsAtomicOnFailure(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	var beforeVer int
	_ = s.db.QueryRow(`PRAGMA user_version`).Scan(&beforeVer)

	// A migration whose first ALTER succeeds and second statement fails must roll back completely
	// (neither the new column nor the bumped user_version may persist).
	badDDL := `
ALTER TABLE schedules ADD COLUMN temp_rollback_col INTEGER NOT NULL DEFAULT 0;
ALTER TABLE nonexistent_table_xyz ADD COLUMN boom INTEGER;
`
	if err := applyMigrationTx(s.db, beforeVer+1, badDDL); err == nil {
		t.Fatalf("expected failing migration to return an error")
	}

	var afterVer int
	_ = s.db.QueryRow(`PRAGMA user_version`).Scan(&afterVer)
	if afterVer != beforeVer {
		t.Fatalf("failed migration must not bump user_version: got %d want %d", afterVer, beforeVer)
	}
	// Re-applying just the first ALTER must succeed (proving it was rolled back cleanly).
	if err := applyMigrationTx(s.db, beforeVer+1, `ALTER TABLE schedules ADD COLUMN temp_rollback_col INTEGER NOT NULL DEFAULT 0;`); err != nil {
		t.Fatalf("first ALTER should have rolled back and be cleanly re-applicable, got: %v", err)
	}
}

func TestStoreDBMinReaderGuard(t *testing.T) {
	dir := t.TempDir()
	dbPath := dir + "/crewbell.db"

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("initial open: %v", err)
	}
	s.Close()

	ver, minR, err := ReadDBSchemaInfo(dbPath)
	if err != nil {
		t.Fatalf("ReadDBSchemaInfo: %v", err)
	}
	if ver != CurrentSchemaVersion || minR != 11 {
		t.Fatalf("expected (ver=%d, minReader=11), got (%d, %d)", CurrentSchemaVersion, ver, minR)
	}

	// 1. Raising db_min_reader_version to 99 must cause Open to refuse with a clear error.
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.SetConfig(context.Background(), MinReaderConfigKey, "99"); err != nil {
		t.Fatal(err)
	}
	s2.Close()

	if _, err := Open(dbPath); err == nil {
		t.Fatalf("expected Open to refuse database with min_reader=99")
	}

	// 2. Setting user_version=99 with min_reader=11 (additive compatible) must succeed.
	sRaw, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	sRaw.Close()
	// Reset min_reader to 11 directly via sqlite and bump user_version=99.
	rawDB, err := Open(dir + "/compat.db")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = rawDB.db.Exec(`PRAGMA user_version = 99`)
	rawDB.Close()
	if compatOpen, err := Open(dir + "/compat.db"); err != nil {
		t.Fatalf("expected additive-compatible v99 DB (min_reader=11) to open cleanly, got: %v", err)
	} else {
		compatOpen.Close()
	}

	// 3. Setting user_version=99 with NO min_reader marker must be refused.
	rawDB2, err := Open(dir + "/unmarked.db")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = rawDB2.db.Exec(`DELETE FROM kv_config WHERE key = ?`, MinReaderConfigKey)
	_, _ = rawDB2.db.Exec(`PRAGMA user_version = 99`)
	rawDB2.Close()
	if _, err := Open(dir + "/unmarked.db"); err == nil {
		t.Fatalf("expected Open to refuse v99 DB with no min_reader compatibility marker")
	}
}
