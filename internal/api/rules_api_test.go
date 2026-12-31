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

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestRulesEditPauseRemoveRestoreHistoryAndAgentDelivery(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, err := events.Open(filepath.Join(t.TempDir(), "events"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	srv := New(st, log)
	ownerKey := srv.HubKey()
	ctx := context.Background()

	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Rules-Worker", Space: "work", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "online",
	})
	if err != nil {
		t.Fatal(err)
	}
	launch, err := srv.identity.MintLaunch(ctx, ag.ID, "launch")
	if err != nil {
		t.Fatal(err)
	}

	ownerDo := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		req.Header.Set("X-Crewbell-Key", ownerKey)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}
	agentDo := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+launch.Token)
		req.Header.Set("X-Crewbell-PID", "4242")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// 1. Owner creates a rule with title and topic.
	rrCreate := ownerDo(http.MethodPost, "/v1/rules", `{"title":"Keep replies short","topic":"Inbox","space":"*","text":"Start every message with a one-line summary.","status":"active"}`)
	if rrCreate.Code != http.StatusCreated {
		t.Fatalf("create rule failed: %d %s", rrCreate.Code, rrCreate.Body.String())
	}
	var created store.Rule
	if err := json.Unmarshal(rrCreate.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID != "r1" || created.Title != "Keep replies short" || created.Topic != "Inbox" || created.Status != "active" {
		t.Fatalf("unexpected created rule: %+v", created)
	}

	// 2. Agents MUST NOT be able to edit, remove, or restore rules (owner-only actions).
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPatch, "/v1/rules/r1", `{"text":"hacked"}`},
		{http.MethodDelete, "/v1/rules/r1", ""},
		{http.MethodPost, "/v1/rules/r1/restore", `{}`},
	} {
		rr := agentDo(tc.method, tc.path, tc.body)
		if rr.Code != http.StatusUnauthorized && rr.Code != http.StatusForbidden {
			t.Fatalf("agent %s %s must be refused, got %d %s", tc.method, tc.path, rr.Code, rr.Body.String())
		}
	}

	// 3. Initial turn-context delivers r1's original text.
	rrTurn1 := agentDo(http.MethodGet, "/v1/agents/turn-context", "")
	if rrTurn1.Code != http.StatusOK || !strings.Contains(rrTurn1.Body.String(), "Start every message with a one-line summary.") {
		t.Fatalf("expected original r1 in turn-context, got %d %s", rrTurn1.Code, rrTurn1.Body.String())
	}

	// 4. Owner edits r1 in place -> ID stays r1, new text reaches agent on next turn-context, old text kept in history.
	rrEdit := ownerDo(http.MethodPatch, "/v1/rules/r1", `{"text":"Start every message with a crisp two-word headline."}`)
	if rrEdit.Code != http.StatusOK {
		t.Fatalf("edit rule failed: %d %s", rrEdit.Code, rrEdit.Body.String())
	}
	rrTurn2 := agentDo(http.MethodGet, "/v1/agents/turn-context", "")
	if rrTurn2.Code != http.StatusOK || !strings.Contains(rrTurn2.Body.String(), "crisp two-word headline") {
		t.Fatalf("expected edited r1 in next turn-context, got %d %s", rrTurn2.Code, rrTurn2.Body.String())
	}
	rrHist := ownerDo(http.MethodGet, "/v1/rules/r1/history", "")
	if rrHist.Code != http.StatusOK || !strings.Contains(rrHist.Body.String(), "Start every message with a one-line summary.") {
		t.Fatalf("expected previous rule text in history, got %d %s", rrHist.Code, rrHist.Body.String())
	}

	// 5. No-op PATCH must NOT add a history entry.
	histBefore := ownerDo(http.MethodGet, "/v1/rules/r1/history", "")
	var hb struct {
		History []store.RuleHistoryEntry `json:"history"`
	}
	_ = json.Unmarshal(histBefore.Body.Bytes(), &hb)
	rrNoop := ownerDo(http.MethodPatch, "/v1/rules/r1", `{"title":"Keep replies short","text":"Start every message with a crisp two-word headline."}`)
	if rrNoop.Code != http.StatusOK {
		t.Fatalf("no-op patch failed: %d %s", rrNoop.Code, rrNoop.Body.String())
	}
	histAfter := ownerDo(http.MethodGet, "/v1/rules/r1/history", "")
	var ha struct {
		History []store.RuleHistoryEntry `json:"history"`
	}
	_ = json.Unmarshal(histAfter.Body.Bytes(), &ha)
	if len(ha.History) != len(hb.History) {
		t.Fatalf("no-op PATCH must not add history entry: before=%d after=%d", len(hb.History), len(ha.History))
	}

	// 6. Owner pauses r1 (status=off) -> removed_count stays 0, and Restore on a non-removed paused rule is a no-op!
	rrPause := ownerDo(http.MethodPatch, "/v1/rules/r1", `{"status":"off"}`)
	if rrPause.Code != http.StatusOK {
		t.Fatalf("pause rule failed: %d %s", rrPause.Code, rrPause.Body.String())
	}
	rrRestorePaused := ownerDo(http.MethodPost, "/v1/rules/r1/restore", `{}`)
	if rrRestorePaused.Code != http.StatusOK {
		t.Fatalf("restore on paused rule failed: %d %s", rrRestorePaused.Code, rrRestorePaused.Body.String())
	}
	var stillPaused store.Rule
	_ = json.Unmarshal(rrRestorePaused.Body.Bytes(), &stillPaused)
	if stillPaused.Status != "off" {
		t.Fatalf("restore on a non-removed paused rule must be a no-op (stay off), got status=%q", stillPaused.Status)
	}
	rrList1 := ownerDo(http.MethodGet, "/v1/rules", "")
	var list1 struct {
		Rules        []store.Rule `json:"rules"`
		RemovedCount int          `json:"removed_count"`
	}
	_ = json.Unmarshal(rrList1.Body.Bytes(), &list1)
	if len(list1.Rules) != 1 || list1.RemovedCount != 0 {
		t.Fatalf("expected 1 rule and removed_count=0 after pause, got %+v", list1)
	}

	// 7. Owner removes r1 -> soft-removed, removed_count=1, and PATCH on a removed rule MUST be refused (409)!
	rrDel := ownerDo(http.MethodDelete, "/v1/rules/r1", "")
	if rrDel.Code != http.StatusOK {
		t.Fatalf("remove rule failed: %d %s", rrDel.Code, rrDel.Body.String())
	}
	rrPatchRemoved := ownerDo(http.MethodPatch, "/v1/rules/r1", `{"status":"active","text":"should fail"}`)
	if rrPatchRemoved.Code != http.StatusConflict {
		t.Fatalf("PATCH on a removed rule must return 409 Conflict, got %d %s", rrPatchRemoved.Code, rrPatchRemoved.Body.String())
	}
	rrList2 := ownerDo(http.MethodGet, "/v1/rules", "")
	var list2 struct {
		Rules        []store.Rule `json:"rules"`
		RemovedCount int          `json:"removed_count"`
	}
	_ = json.Unmarshal(rrList2.Body.Bytes(), &list2)
	if len(list2.Rules) != 0 || list2.RemovedCount != 1 {
		t.Fatalf("expected 0 active rules and removed_count=1 after remove, got %+v", list2)
	}

	// 8. Owner restores r1 -> ID stays r1, removed_count=0 again.
	rrRestore := ownerDo(http.MethodPost, "/v1/rules/r1/restore", `{}`)
	if rrRestore.Code != http.StatusOK {
		t.Fatalf("restore rule failed: %d %s", rrRestore.Code, rrRestore.Body.String())
	}
	rrList3 := ownerDo(http.MethodGet, "/v1/rules", "")
	var list3 struct {
		Rules        []store.Rule `json:"rules"`
		RemovedCount int          `json:"removed_count"`
	}
	_ = json.Unmarshal(rrList3.Body.Bytes(), &list3)
	if len(list3.Rules) != 1 || list3.Rules[0].ID != "r1" || list3.RemovedCount != 0 {
		t.Fatalf("expected restored r1 and removed_count=0, got %+v", list3)
	}
}
