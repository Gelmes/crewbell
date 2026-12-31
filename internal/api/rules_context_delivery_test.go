package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/delivery"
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

func TestSessionStartAndStopHookBudgetWith11RulesAnd12kMessages(t *testing.T) {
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

	// Seed 11 long standing rules (~5,000 chars total) + an agent with a long role.
	for i := 1; i <= 11; i++ {
		text := fmt.Sprintf("Standing rule %d: %s RULE_END_%d", i, strings.Repeat("policy guidance ", 24), i)
		if _, err := st.CreateRule(ctx, store.Rule{Space: "*", Text: text, Status: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "worker-budget",
		Space:         "projects",
		Role:          strings.Repeat("Role description detail. ", 30),
		CLIKind:       "claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	sender, err := st.CreateAgent(ctx, store.Agent{CanonicalName: "sender-budget", Space: "projects"})
	if err != nil {
		t.Fatal(err)
	}
	launch, err := srv.identity.MintLaunch(ctx, ag.ID, "launch")
	if err != nil {
		t.Fatal(err)
	}

	// Queue 4 unread messages totaling ~12,000 characters.
	var msgIDs []string
	for i := 1; i <= 4; i++ {
		body := fmt.Sprintf("MESSAGE_%d_HEAD %s MESSAGE_%d_TAIL", i, strings.Repeat("payload ", 375), i)
		m, err := srv.broker.Send(ctx, delivery.Message{
			FromAgentID: sender.ID, FromName: "sender-budget",
			ToKind: "agent", ToRef: ag.ID, Text: body, Wake: true,
		})
		if err != nil {
			t.Fatalf("send msg %d: %v", i, err)
		}
		msgIDs = append(msgIDs, m.ID)
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping hook script execution")
	}
	hookScript := filepath.Join("..", "..", "plugins", "claude-code", "hooks", "crewbell-hook.mjs")
	runHook := func(event string) map[string]any {
		t.Helper()
		cmd := exec.Command(nodePath, hookScript, event)
		cmd.Env = append(os.Environ(),
			"CREWBELL_TOKEN="+launch.Token,
			"CREWBELL_URL="+ts.URL,
			"CREWBELL_PROC_PID=9001",
		)
		cmd.Stdin = strings.NewReader("{}")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("hook %s failed: %v\noutput: %s", event, err, string(out))
		}
		var parsed map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(out), &parsed); err != nil {
			t.Fatalf("hook %s invalid JSON: %v\noutput: %s", event, err, string(out))
		}
		return parsed
	}

	// 1. SessionStartContext emits all 11 rules in its own hook output under 10,000 chars.
	ctxOut := runHook("SessionStartContext")
	hsoCtx, _ := ctxOut["hookSpecificOutput"].(map[string]any)
	ctxText, _ := hsoCtx["additionalContext"].(string)
	if len(ctxText) == 0 || len(ctxText) >= 10000 {
		t.Fatalf("SessionStartContext length must be in (0, 10000), got %d", len(ctxText))
	}
	for i := 1; i <= 11; i++ {
		if !strings.Contains(ctxText, fmt.Sprintf("RULE_END_%d", i)) {
			t.Fatalf("SessionStartContext missing rule %d (len=%d)", i, len(ctxText))
		}
	}

	// 2. SessionStartMessages pulls only what fits in ~9,000 chars and acks ONLY those.
	msgOut := runHook("SessionStartMessages")
	hsoMsg, _ := msgOut["hookSpecificOutput"].(map[string]any)
	msgText, _ := hsoMsg["additionalContext"].(string)
	if len(msgText) == 0 || len(msgText) >= 10000 {
		t.Fatalf("SessionStartMessages length must be in (0, 10000), got %d", len(msgText))
	}
	var deliveredInStart []string
	var deferred []string
	for i, id := range msgIDs {
		head := fmt.Sprintf("MESSAGE_%d_HEAD", i+1)
		tail := fmt.Sprintf("MESSAGE_%d_TAIL", i+1)
		stNow, _ := srv.broker.DeliveryState(ag.ID, id)
		if strings.Contains(msgText, head) && strings.Contains(msgText, tail) {
			deliveredInStart = append(deliveredInStart, id)
			if stNow != "delivered_transport" {
				t.Fatalf("delivered msg %s should be delivered_transport, got %q", id, stNow)
			}
		} else {
			deferred = append(deferred, id)
			if stNow != "queued" {
				t.Fatalf("deferred msg %s must stay queued (not acked!), got %q", id, stNow)
			}
		}
	}
	if len(deliveredInStart) == 0 || len(deferred) == 0 {
		t.Fatalf("expected split delivery across pulls, got deliveredInStart=%v deferred=%v", deliveredInStart, deferred)
	}

	// 3. Stop confirms the SessionStart batch as seen_in_turn and delivers the deferred batch under 10,000 chars.
	stopOut := runHook("Stop")
	if dec, _ := stopOut["decision"].(string); dec != "block" {
		t.Fatalf("expected Stop decision=block for deferred messages, got %+v", stopOut)
	}
	reason, _ := stopOut["reason"].(string)
	if len(reason) == 0 || len(reason) >= 10000 {
		t.Fatalf("Stop reason length must be in (0, 10000), got %d", len(reason))
	}
	for _, id := range deliveredInStart {
		if stNow, _ := srv.broker.DeliveryState(ag.ID, id); stNow != "seen_in_turn" {
			t.Fatalf("SessionStart msg %s should be seen_in_turn after Stop, got %q", id, stNow)
		}
	}
	for _, id := range deferred {
		if !strings.Contains(reason, "cb:"+id) {
			t.Fatalf("expected deferred msg %s in Stop reason", id)
		}
		if stNow, _ := srv.broker.DeliveryState(ag.ID, id); stNow != "delivered_transport" {
			t.Fatalf("Stop msg %s should be delivered_transport, got %q", id, stNow)
		}
	}

	// 4. Final Stop confirms the deferred batch as seen_in_turn and returns {}.
	stopDone := runHook("Stop")
	if len(stopDone) != 0 {
		t.Fatalf("expected empty Stop response after all messages delivered, got %+v", stopDone)
	}
	for _, id := range msgIDs {
		if stNow, _ := srv.broker.DeliveryState(ag.ID, id); stNow != "seen_in_turn" {
			t.Fatalf("all messages should end seen_in_turn, %s is %q", id, stNow)
		}
	}
}
