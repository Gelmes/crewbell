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
		"to": "user", "text": "Archive old logs?", "expects_reply": true, "default": "Keep logs", "default_after": "1d12h",
	})
	if isErrOK {
		t.Fatalf("expected 1d12h default_after to succeed, got %q", txtOK)
	}
	openItems, _ := st.ListInbox("open")
	var newCard store.InboxItem
	for _, it := range openItems {
		if it.ID != oldOverdue.ID {
			newCard = it
		}
	}
	if newCard.ID == "" || newCard.DefaultValue != "Keep logs" || newCard.DefaultAt < time.Now().Unix()+35*3600 {
		t.Fatalf("expected new open Inbox item with ~36h default_at, got %+v", openItems)
	}
	// Non-question cards with due defaults (spawn, workflow_gate, permission) must NEVER be swept!
	nowTs := time.Now().Unix()
	var nonQuestionIDs []string
	for _, kind := range []string{"spawn", "workflow_gate", "permission"} {
		nq, cErr := st.CreateInboxItem(ctx, store.InboxItem{
			Kind: kind, AgentID: workerA.ID, Space: "projects", Title: "Non-question " + kind,
			DefaultValue: "Approve", DefaultAt: nowTs + 48*3600, CreatedAt: nowTs + 1,
		})
		if cErr != nil {
			t.Fatal(cErr)
		}
		if _, uErr := st.DB().Exec(`UPDATE inbox_items SET default_at = ? WHERE id = ?`, nowTs-10, nq.ID); uErr != nil {
			t.Fatal(uErr)
		}
		nonQuestionIDs = append(nonQuestionIDs, nq.ID)
	}
	// Backdate default_at of the NEW question card to the past and run SweepExpiredDefaults -> resolves ONLY the new question!
	itemID := newCard.ID
	_, err = st.DB().Exec(`UPDATE inbox_items SET default_at = ? WHERE id = ?`, nowTs-10, itemID)
	if err != nil {
		t.Fatal(err)
	}
	if n := srv.SweepExpiredDefaults(ctx); n != 1 {
		t.Fatalf("expected SweepExpiredDefaults to apply 1 default (the new question only), got %d", n)
	}
	for _, nqID := range nonQuestionIDs {
		it, _ := st.GetInboxItem(nqID)
		if it.Status != "open" {
			t.Fatalf("non-question card %s (%s) must NEVER auto-apply on timeout, got status=%q res=%q", nqID, it.Kind, it.Status, it.Resolution)
		}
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
	if len(dueA) != 1 || !strings.Contains(dueA[0].Text, "No answer in time, so your default applies: Keep logs") || strings.Contains(dueA[0].Text, "Owner answered") {
		t.Fatalf("expected agent to receive timeout default message (not Owner answered), got %+v", dueA)
	}

	// --- 2. rule add: scope clarity, global -> '*', phone read-only (options: [] + 403), PC Approve & Reject, startup backfill ---
	devTok := "cbdev_" + randomHex(16)
	_, _ = st.CreateDevice(ctx, store.Device{
		Name: "Phone", TokenHash: hashClientToken(devTok),
		Capabilities: append([]string(nil), defaultClientCapabilities...),
	})
	// Pre-existing pending rule (no card yet) + removed pending rule (must NOT get a card).
	prePending, err := st.CreateRule(ctx, store.Rule{Space: "projects", Text: "Pre-existing pending rule.", ProposedBy: workerA.ID, Status: "pending"})
	if err != nil {
		t.Fatal(err)
	}
	preRemoved, err := st.CreateRule(ctx, store.Rule{Space: "projects", Text: "Removed pending rule.", ProposedBy: workerA.ID, Status: "pending"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.RemoveRule(ctx, preRemoved.ID, "owner")
	if n := srv.SyncPendingRuleCards(ctx); n != 1 {
		t.Fatalf("SyncPendingRuleCards on first start expected 1 card (for %s), got %d", prePending.ID, n)
	}
	if n := srv.SyncPendingRuleCards(ctx); n != 0 {
		t.Fatalf("SyncPendingRuleCards on restart must create 0 duplicate cards, got %d", n)
	}

	// Propose a space-scoped rule (defaulting to workerA's space) and a global rule ("global" -> "*").
	ruleTxt, isRuleErr := callMCPToolForTest(t, srv, launchA.Token, "rule", map[string]any{
		"action": "add", "text": "Always run tests before building.",
	})
	if isRuleErr || !strings.Contains(ruleTxt, "space projects") {
		t.Fatalf("space-scoped rule add failed or missing scope in reply: err=%v txt=%q", isRuleErr, ruleTxt)
	}
	globalTxt, isGlobalErr := callMCPToolForTest(t, srv, launchA.Token, "rule", map[string]any{
		"action": "add", "space": "global", "text": "Everyone must write concise handoffs.",
	})
	if isGlobalErr || !strings.Contains(globalTxt, "all spaces") {
		t.Fatalf("global rule add failed or missing scope in reply: err=%v txt=%q", isGlobalErr, globalTxt)
	}

	openRules, _ := st.ListInbox("open")
	var spaceCard, globalCard, preCard store.InboxItem
	for _, it := range openRules {
		if it.Kind != "rule_proposal" {
			continue
		}
		switch it.RefID {
		case prePending.ID:
			preCard = it
		default:
			if strings.Contains(it.Body, "Always run tests") {
				spaceCard = it
			} else if strings.Contains(it.Body, "concise handoffs") {
				globalCard = it
			}
		}
	}
	if spaceCard.ID == "" || !strings.Contains(spaceCard.Title, "space projects") {
		t.Fatalf("space rule card missing or lacks scope in title: %+v", spaceCard)
	}
	if globalCard.ID == "" || !strings.Contains(globalCard.Title, "all spaces") || globalCard.Space != "*" {
		t.Fatalf("global rule card missing or wrong space: %+v", globalCard)
	}

	// Phone sees rule_proposal with full text and options: [], and gets 403 trying to resolve it!
	reqPhoneInbox := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/inbox", nil)
	reqPhoneInbox.Header.Set("Authorization", "Bearer "+devTok)
	rrPhoneInbox := httptest.NewRecorder()
	srv.ServeHTTP(rrPhoneInbox, reqPhoneInbox)
	if rrPhoneInbox.Code != http.StatusOK {
		t.Fatalf("phone inbox failed: %d %s", rrPhoneInbox.Code, rrPhoneInbox.Body.String())
	}
	var phoneInboxResp struct {
		Items []map[string]any `json:"items"`
	}
	_ = json.Unmarshal(rrPhoneInbox.Body.Bytes(), &phoneInboxResp)
	foundPhoneRule := false
	for _, it := range phoneInboxResp.Items {
		if it["id"] == globalCard.ID {
			foundPhoneRule = true
			if it["body"] != "Everyone must write concise handoffs." {
				t.Fatalf("phone rule_proposal must include full text, got %+v", it["body"])
			}
			opts, _ := it["options"].([]any)
			if len(opts) != 0 {
				t.Fatalf("phone rule_proposal must have options: [], got %+v", opts)
			}
		}
	}
	if !foundPhoneRule {
		t.Fatalf("phone did not see rule_proposal %s in /v1/client/inbox", globalCard.ID)
	}
	reqPhoneRes := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/inbox/"+globalCard.ID+"/resolve", bytes.NewBufferString(`{"resolution":"Approve"}`))
	reqPhoneRes.Header.Set("Authorization", "Bearer "+devTok)
	reqPhoneRes.Header.Set("Content-Type", "application/json")
	rrPhoneRes := httptest.NewRecorder()
	srv.ServeHTTP(rrPhoneRes, reqPhoneRes)
	if rrPhoneRes.Code != http.StatusForbidden {
		t.Fatalf("phone must get 403 resolving rule_proposal, got %d %s", rrPhoneRes.Code, rrPhoneRes.Body.String())
	}

	// Owner on PC approves globalCard -> rule becomes active and reaches agents in ANY space!
	reqPCApp := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/inbox/"+globalCard.ID+"/resolve", bytes.NewBufferString(`{"resolution":"Approve"}`))
	reqPCApp.Header.Set("X-Crewbell-Key", srv.HubKey())
	reqPCApp.Header.Set("Content-Type", "application/json")
	rrPCApp := httptest.NewRecorder()
	srv.ServeHTTP(rrPCApp, reqPCApp)
	if rrPCApp.Code != http.StatusOK {
		t.Fatalf("owner PC approve of rule_proposal failed: %d %s", rrPCApp.Code, rrPCApp.Body.String())
	}
	otherSpaceRules, _ := st.ListRules("completely-other-space", true)
	foundGlobal := false
	for _, r := range otherSpaceRules {
		if r.ID == globalCard.RefID && r.Status == "active" {
			foundGlobal = true
		}
	}
	if !foundGlobal {
		t.Fatalf("approved global rule %s must reach agents in other spaces, got active=%+v", globalCard.RefID, otherSpaceRules)
	}

	// Owner on PC rejects preCard -> rule is soft-removed (not waiting approval) and gets NO card on restart!
	reqPCRej := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/inbox/"+preCard.ID+"/resolve", bytes.NewBufferString(`{"resolution":"Reject"}`))
	reqPCRej.Header.Set("X-Crewbell-Key", srv.HubKey())
	reqPCRej.Header.Set("Content-Type", "application/json")
	rrPCRej := httptest.NewRecorder()
	srv.ServeHTTP(rrPCRej, reqPCRej)
	if rrPCRej.Code != http.StatusOK {
		t.Fatalf("owner PC reject of rule_proposal failed: %d %s", rrPCRej.Code, rrPCRej.Body.String())
	}
	rejRule, _ := st.GetRule(prePending.ID)
	if rejRule.RemovedAt == 0 {
		t.Fatalf("rejected rule %s must be removed (RemovedAt > 0), got %+v", prePending.ID, rejRule)
	}
	if n := srv.SyncPendingRuleCards(ctx); n != 0 {
		t.Fatalf("rejected rule must NOT get a new card on restart, got %d", n)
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
