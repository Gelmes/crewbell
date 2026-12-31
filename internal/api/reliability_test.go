package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func callMCPToolForTest(t *testing.T, srv *Server, token, tool string, args map[string]any) (string, bool) {
	t.Helper()
	reqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      tool,
			"arguments": args,
		},
	})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/mcp", bytes.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Crewbell-PID", "100")
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("MCP %s failed: %d %s", tool, rr.Code, rr.Body.String())
	}
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	txt := ""
	if len(resp.Result.Content) > 0 {
		txt = resp.Result.Content[0].Text
	}
	return txt, resp.Result.IsError
}

func TestReliabilityDefaultAfterRuleProposalCardAndScheduleOwnership(t *testing.T) {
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

	lead, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Lead", Space: "projects", CLIKind: "claude", Status: "online"})
	workerA, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Worker-A", Space: "projects", CLIKind: "claude", Status: "online"})
	workerB, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Worker-B", Space: "projects", CLIKind: "claude", Status: "online"})
	_ = st.UpsertSpace(ctx, store.Space{Name: "projects", LeadAgent: lead.ID})

	launchLead, _ := srv.identity.MintLaunch(ctx, lead.ID, "launch")
	launchA, _ := srv.identity.MintLaunch(ctx, workerA.ID, "launch")
	launchB, _ := srv.identity.MintLaunch(ctx, workerB.ID, "launch")

	// --- 1. default_after: pre-existing overdue question MUST NOT fire; new questions after enablement DO fire ---
	oldOverdue, err := st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "question", AgentID: workerA.ID, Space: "projects", Title: "Old pre-upgrade question",
		DefaultValue: "Old default", DefaultAt: time.Now().Unix() - 12*3600, CreatedAt: time.Now().Unix() - 48*3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	// First sweep initializes defaults_enabled_at = now; pre-existing overdue item must stay open!
	if n := srv.SweepExpiredDefaults(ctx); n != 0 {
		t.Fatalf("pre-existing overdue question must NOT fire on first start, got %d applied", n)
	}
	stillOld, _ := st.GetInboxItem(oldOverdue.ID)
	if stillOld.Status != "open" {
		t.Fatalf("pre-existing overdue question must stay open, got %q", stillOld.Status)
	}

	txtShort, isErrShort := callMCPToolForTest(t, srv, launchA.Token, "send_message", map[string]any{
		"to": "user", "text": "Deploy?", "expects_reply": true, "default": "Skip", "default_after": "2h",
	})
	if !isErrShort || !strings.Contains(txtShort, "24h") {
		t.Fatalf("default_after < 24h must be refused, got err=%v txt=%q", isErrShort, txtShort)
	}
	txtOK, isErrOK := callMCPToolForTest(t, srv, launchA.Token, "send_message", map[string]any{
		"to": "user", "text": "Archive old logs?", "expects_reply": true, "default": "Keep logs", "default_after": "2d",
	})
	if isErrOK {
		t.Fatalf("expected 2d default_after to succeed, got %q", txtOK)
	}
	openItems, _ := st.ListInbox("open")
	var newCard store.InboxItem
	for _, it := range openItems {
		if it.ID != oldOverdue.ID {
			newCard = it
		}
	}
	if newCard.ID == "" || newCard.DefaultValue != "Keep logs" || newCard.DefaultAt < time.Now().Unix()+47*3600 {
		t.Fatalf("expected new open Inbox item with ~48h default_at, got %+v", openItems)
	}
	// Backdate default_at of the NEW card to the past and run SweepExpiredDefaults -> resolves ONLY the new card!
	itemID := newCard.ID
	_, err = st.DB().Exec(`UPDATE inbox_items SET default_at = ? WHERE id = ?`, time.Now().Unix()-10, itemID)
	if err != nil {
		t.Fatal(err)
	}
	if n := srv.SweepExpiredDefaults(ctx); n != 1 {
		t.Fatalf("expected SweepExpiredDefaults to apply 1 default (the new one only), got %d", n)
	}
	stillOldAfter, _ := st.GetInboxItem(oldOverdue.ID)
	if stillOldAfter.Status != "open" {
		t.Fatalf("pre-existing overdue question must STILL stay open after later sweeps, got %q", stillOldAfter.Status)
	}
	gotItem, _ := st.GetInboxItem(itemID)
	if gotItem.Status != "resolved" || !strings.Contains(gotItem.Resolution, "Keep logs") {
		t.Fatalf("expected card resolved with default value, got %+v", gotItem)
	}
	dueA, _ := srv.broker.PullDue(ctx, workerA.ID)
	if len(dueA) != 1 || !strings.Contains(dueA[0].Text, "Keep logs") {
		t.Fatalf("expected agent to receive default answer message, got %+v", dueA)
	}

	// --- 2. rule add creates a rule_proposal Inbox card; approving from phone activates the rule ---
	devTok := "cbdev_" + randomHex(16)
	_, _ = st.CreateDevice(ctx, store.Device{
		Name: "Phone", TokenHash: hashClientToken(devTok),
		Capabilities: append([]string(nil), defaultClientCapabilities...),
	})
	ruleTxt, isRuleErr := callMCPToolForTest(t, srv, launchA.Token, "rule", map[string]any{
		"action": "add", "text": "Always run tests before building.",
	})
	if isRuleErr {
		t.Fatalf("rule add failed: %q", ruleTxt)
	}
	openRules, _ := st.ListInbox("open")
	var ruleCard store.InboxItem
	for _, it := range openRules {
		if it.Kind == "rule_proposal" {
			ruleCard = it
		}
	}
	if ruleCard.ID == "" || ruleCard.RefID == "" {
		t.Fatalf("rule add MUST create a rule_proposal Inbox card, got open=%+v", openRules)
	}
	reqApp := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/inbox/"+ruleCard.ID+"/resolve", bytes.NewBufferString(`{"resolution":"Approve"}`))
	reqApp.Header.Set("Authorization", "Bearer "+devTok)
	reqApp.Header.Set("Content-Type", "application/json")
	rrApp := httptest.NewRecorder()
	srv.ServeHTTP(rrApp, reqApp)
	if rrApp.Code != http.StatusOK {
		t.Fatalf("approving rule_proposal from phone failed: %d %s", rrApp.Code, rrApp.Body.String())
	}
	activeRules, _ := st.ListRules("projects", true)
	foundRule := false
	for _, r := range activeRules {
		if r.ID == ruleCard.RefID && r.Status == "active" {
			foundRule = true
		}
	}
	if !foundRule {
		t.Fatalf("approving rule_proposal card must activate rule %s, active=%+v", ruleCard.RefID, activeRules)
	}

	// --- 3. schedule pause/resume/delete ownership check ---
	sc, err := st.CreateSchedule(ctx, store.Schedule{
		Name: "Worker-A morning", Space: "projects", TargetAgentID: workerA.ID,
		Kind: "cron", CronExpr: "0 9 * * *", Prompt: "check", Enabled: true, ApprovalStatus: "approved", CreatedBy: workerA.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Worker-B (not target, not creator, not space lead) MUST be refused!
	for _, act := range []string{"pause", "resume", "delete"} {
		msg, isErr := callMCPToolForTest(t, srv, launchB.Token, "schedule", map[string]any{"action": act, "id": sc.ID})
		if !isErr || !strings.Contains(msg, "permission denied") {
			t.Fatalf("unrelated agent must not %s another agent's schedule, got err=%v msg=%q", act, isErr, msg)
		}
	}
	// Target agent (Worker-A) can pause!
	if msg, isErr := callMCPToolForTest(t, srv, launchA.Token, "schedule", map[string]any{"action": "pause", "id": sc.ID}); isErr {
		t.Fatalf("target agent should be allowed to pause its schedule, got %q", msg)
	}
	// Space lead (Lead) can resume and delete!
	if msg, isErr := callMCPToolForTest(t, srv, launchLead.Token, "schedule", map[string]any{"action": "resume", "id": sc.ID}); isErr {
		t.Fatalf("space lead should be allowed to resume schedule, got %q", msg)
	}
	if msg, isErr := callMCPToolForTest(t, srv, launchLead.Token, "schedule", map[string]any{"action": "delete", "id": sc.ID}); isErr {
		t.Fatalf("space lead should be allowed to delete schedule, got %q", msg)
	}
}
