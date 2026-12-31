package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestTurnContextCompactRulesOnUnchangedAndFullOnChangeOrCompaction(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, err := events.Open(filepath.Join(t.TempDir(), "ev"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	srv := New(st, log)
	ctx := context.Background()

	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Delta-Worker", Space: "projects", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "online",
	})
	if err != nil {
		t.Fatal(err)
	}
	peer, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Peer-Beta", Space: "projects", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}
	launch, err := srv.identity.MintLaunch(ctx, ag.ID, "launch")
	if err != nil {
		t.Fatal(err)
	}

	for i := 1; i <= 11; i++ {
		_, err := st.CreateRule(ctx, store.Rule{
			Space: "*", Status: "active", ProposedBy: "owner",
			Text: fmt.Sprintf("Standing rule %d full text %s TAIL_%d", i, strings.Repeat("important guidance ", 14), i),
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	agentGet := func(path string) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901"+path, nil)
		req.Header.Set("Authorization", "Bearer "+launch.Token)
		req.Header.Set("X-Crewbell-PID", "7777")
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s", path, rr.Code, rr.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out
	}

	// 1. SessionStart (context-pack) delivers ALL 11 rules in full.
	pack := agentGet("/v1/agents/context-pack")
	cp, _ := pack["context_pack"].(string)
	if !strings.Contains(cp, "TAIL_1") || !strings.Contains(cp, "TAIL_11") {
		t.Fatalf("SessionStart context-pack must contain all 11 rules in full, got len=%d", len(cp))
	}

	// 2. Immediate turn-context with zero changes returns unchanged=true (0 tokens).
	tc1 := agentGet("/v1/agents/turn-context")
	if unchanged, _ := tc1["unchanged"].(bool); !unchanged || tc1["turn_context"] != "" {
		t.Fatalf("expected unchanged empty turn-context right after SessionStart, got %+v", tc1)
	}

	// 3. Peer status changes while rules stay unchanged -> turn-context sends 1 short rules-unchanged line + updated peer!
	_, _ = st.UpdateAgentFields(ctx, peer.ID, func(a *store.Agent) { a.Status = "online" })
	tc2 := agentGet("/v1/agents/turn-context")
	tc2Str, _ := tc2["turn_context"].(string)
	if !strings.Contains(tc2Str, "Standing rules: unchanged since session start (11 active") {
		t.Fatalf("expected compact 1-line rules reminder when only peers changed, got:\n%s", tc2Str)
	}
	if strings.Contains(tc2Str, "TAIL_11") {
		t.Fatalf("must not re-send full rule bodies when rules are unchanged, got:\n%s", tc2Str)
	}
	if !strings.Contains(tc2Str, "Peer-Beta") {
		t.Fatalf("expected updated peer in compact turn-context, got:\n%s", tc2Str)
	}

	// 4. Adding a new rule triggers full delivery of ALL 12 active rules on the next turn!
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/rules", bytes.NewBufferString(`{"space":"*","text":"Brand new rule 12 TAIL_12","status":"active"}`))
	req.Header.Set("X-Crewbell-Key", srv.HubKey())
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create rule 12 failed: %d", rr.Code)
	}
	tc3 := agentGet("/v1/agents/turn-context")
	tc3Str, _ := tc3["turn_context"].(string)
	if !strings.Contains(tc3Str, "TAIL_1") || !strings.Contains(tc3Str, "TAIL_11") || !strings.Contains(tc3Str, "TAIL_12") {
		t.Fatalf("expected all 12 rules in full after rule change, got:\n%s", tc3Str)
	}

	// 5. Compaction/resume (SessionStart context-pack) delivers all 12 rules in full again!
	pack2 := agentGet("/v1/agents/context-pack")
	cp2, _ := pack2["context_pack"].(string)
	if !strings.Contains(cp2, "TAIL_1") || !strings.Contains(cp2, "TAIL_12") {
		t.Fatalf("expected all 12 rules in full on compaction/resume SessionStart, got len=%d", len(cp2))
	}
}
