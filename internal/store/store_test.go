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
