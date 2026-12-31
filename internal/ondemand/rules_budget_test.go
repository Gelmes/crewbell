package ondemand

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/store"
)

func TestBuildContextPackAndTurnContextDeliverAllElevenLongRulesWithLongRole(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	longRole := "Senior staff platform architect responsible for " + strings.Repeat("cross-service reliability, observability, release governance, and multi-agent coordination ", 12) + "END_OF_LONG_ROLE"
	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Rule-Checker", Space: "projects", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "online", Role: longRole,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Peer-One", Space: "projects", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "online",
	})
	_, _ = st.CreateTask(ctx, store.Task{
		OwnerAgentID: ag.ID, Space: "projects", Status: "in_progress", Title: "Verify standing rules delivery",
	})

	// Create 11 long active rules (~350 chars each => ~3900 chars total, well over old 1800/2400 limits).
	ruleTexts := make([]string, 11)
	for i := 0; i < 11; i++ {
		body := fmt.Sprintf("Rule %d detailed standing instruction: %s COMPLETE_MARKER_%d.", i+1, strings.Repeat("always verify every requirement carefully before taking action; ", 4), i+1)
		ruleTexts[i] = body
		if _, err := st.CreateRule(ctx, store.Rule{
			Space: "*", Text: body, Status: "active", ProposedBy: "owner",
		}); err != nil {
			t.Fatalf("create rule %d: %v", i+1, err)
		}
	}

	pack := BuildContextPack(st, ag)
	turn := BuildTurnContext(st, ag)

	for label, out := range map[string]string{"BuildContextPack": pack, "BuildTurnContext": turn} {
		// 1. All 11 rules must be present IN FULL (including their closing markers).
		for i, txt := range ruleTexts {
			if !strings.Contains(out, txt) {
				t.Fatalf("%s missing full text of rule %d (len=%d)", label, i+1, len(out))
			}
		}
		// 2. Long role must be capped to its own budget so it cannot bloat context.
		if strings.Contains(out, "END_OF_LONG_ROLE") {
			t.Fatalf("%s did not cap long role to its own budget", label)
		}
	}

	// 3. Rules come FIRST (before Role/Open Tasks in BuildContextPack, before Open tasks/Peers in BuildTurnContext).
	if strings.Index(pack, "## Active Rules") > strings.Index(pack, "- Role:") {
		t.Fatalf("BuildContextPack must place Active Rules before Role")
	}
	if strings.Index(turn, "Standing rules:") > strings.Index(turn, "Open tasks:") {
		t.Fatalf("BuildTurnContext must place Standing rules before Open tasks")
	}
	if strings.Index(turn, "Standing rules:") > strings.Index(turn, "Peers:") {
		t.Fatalf("BuildTurnContext must place Standing rules before Peers")
	}
}

func TestRulesOverflow6000CharsNeverCutsMidRuleAndStatesOmittedCount(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Overflow-Agent", Space: "projects", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "online",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 20 rules of ~420 chars each => ~8400 chars (> MaxRulesChars 6000).
	for i := 1; i <= 20; i++ {
		txt := fmt.Sprintf("Long rule %d: %s END_%d", i, strings.Repeat("detailed policy clause for agents to follow consistently; ", 6), i)
		if _, err := st.CreateRule(ctx, store.Rule{
			Space: "*", Text: txt, Status: "active", ProposedBy: "owner",
		}); err != nil {
			t.Fatal(err)
		}
	}

	for label, out := range map[string]string{
		"BuildContextPack": BuildContextPack(st, ag),
		"BuildTurnContext": BuildTurnContext(st, ag),
	} {
		if !strings.Contains(out, "more active rule") || !strings.Contains(out, "rule tool") {
			t.Fatalf("%s must explicitly report omitted rules and mention the rule tool, got tail:\n%s", label, out[len(out)-300:])
		}
		// Every rule line that WAS included must end with its intact END_<N> marker (never cut mid-rule!).
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "- r") && strings.Contains(line, "Long rule ") {
				if !strings.Contains(line, "END_") {
					t.Fatalf("%s cut a rule mid-text: %q", label, line)
				}
			}
		}
	}
}
