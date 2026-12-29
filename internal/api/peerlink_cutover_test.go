package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestAdoptPeerlinkDryRunAliasesUnmatchedIdempotentAndPreservesFields(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	ownerKey := srv.HubKey()
	ctx := context.Background()

	_, _ = st.CreateAgent(ctx, store.Agent{ID: "a49", CanonicalName: "Alpha-Agent", Space: "cave", Status: "offline"})
	_, _ = st.CreateAgent(ctx, store.Agent{ID: "a47", CanonicalName: "Beta-Agent", Space: "cave", Status: "online"})
	_, _ = st.CreateAgent(ctx, store.Agent{ID: "a14", CanonicalName: "Lead-Agent", Space: "cave", Status: "held"})
	_, _ = st.CreateAgent(ctx, store.Agent{ID: "a69", CanonicalName: "Gamma-Agent", Space: "cave", Status: "offline"})

	// Configure local alias overrides (no personal project names hardcoded in source).
	aliasJSON := `{
		"legacy app": {"prefer_id": "a49", "prefer_name": "Alpha-Agent"},
		"renamed-app": {"prefer_id": "a49", "prefer_name": "Alpha-Agent"},
		"renamed-app-2": {"prefer_id": "a49", "prefer_name": "Alpha-Agent"},
		"poster": {"prefer_id": "a47", "prefer_name": "Beta-Agent"},
		"projects": {"prefer_id": "a14", "prefer_name": "Lead-Agent"},
		"lead": {"prefer_id": "a14", "prefer_name": "Lead-Agent"}
	}`
	if err := st.SetConfig(ctx, "peerlink_who_aliases", aliasJSON); err != nil {
		t.Fatal(err)
	}

	defAt := time.Now().Add(48 * time.Hour).Unix()
	makeMirrored := func(who, plID, title string, opts []string, defVal string, dAt int64) store.InboxItem {
		meta, _ := json.Marshal(map[string]any{
			"via":           "peerlink",
			"peerlink_kind": "question",
			"peerlink_id":   plID,
			"peerlink_who":  who,
		})
		it, err := st.CreateInboxItem(ctx, store.InboxItem{
			Kind:         "question",
			Space:        "cave",
			RefID:        "ref-" + plID,
			Title:        title,
			Body:         "Body for " + plID,
			PayloadJSON:  string(meta),
			Options:      opts,
			DefaultValue: defVal,
			DefaultAt:    dAt,
		})
		if err != nil {
			t.Fatal(err)
		}
		return it
	}

	cAstro := makeMirrored("Legacy App", "m1", "Legacy Q", []string{"Yes", "No"}, "No", defAt)
	cWheel := makeMirrored("renamed-app", "m2", "Renamed Q", []string{"Go"}, "", 0)
	cWheel2 := makeMirrored("Renamed-App-2", "m3", "Renamed2 Q", nil, "", 0)
	cIG := makeMirrored("Poster", "m4", "Poster Q", []string{"Post", "Hold"}, "Hold", defAt)
	cProj := makeMirrored("Projects", "m5", "Proj Q", nil, "", 0)
	cKen := makeMirrored("Lead", "m6", "Lead Q", nil, "", 0)
	cMarie := makeMirrored("Gamma-Agent", "m7", "Gamma Q", []string{"Delete", "Keep"}, "Keep", defAt)
	cUnknown := makeMirrored("Mystery-Agent", "m8", "Unknown Q", nil, "", 0)

	doAdopt := func(dryRun bool) api.AdoptPeerlinkReport {
		body, _ := json.Marshal(map[string]any{"dry_run": dryRun})
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/inbox/adopt-peerlink", bytes.NewReader(body))
		req.Host = "127.0.0.1:7901"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Crewbell-Key", ownerKey)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("adopt-peerlink dryRun=%v failed: %d %s", dryRun, rr.Code, rr.Body.String())
		}
		var rep api.AdoptPeerlinkReport
		if err := json.Unmarshal(rr.Body.Bytes(), &rep); err != nil {
			t.Fatal(err)
		}
		return rep
	}

	// 1. Dry-run reports 7 adopted, 1 unmatched, and does NOT modify DB.
	dry := doAdopt(true)
	if !dry.DryRun || len(dry.Adopted) != 7 || len(dry.Unmatched) != 1 || dry.Unmatched[0].ID != cUnknown.ID {
		t.Fatalf("unexpected dry-run report: %+v", dry)
	}
	stillMirrored, _ := st.GetInboxItem(cAstro.ID)
	if !strings.Contains(stillMirrored.PayloadJSON, `"via":"peerlink"`) {
		t.Fatalf("dry-run modified payload_json: %s", stillMirrored.PayloadJSON)
	}

	// 2. Real adopt updates all 7, preserves IDs/options/defaults/timers, leaves Mystery-Agent untouched.
	live := doAdopt(false)
	if len(live.Adopted) != 7 || len(live.Unmatched) != 1 {
		t.Fatalf("unexpected live report: %+v", live)
	}
	wantMap := map[string]string{
		cAstro.ID:  "a49",
		cWheel.ID:  "a49",
		cWheel2.ID: "a49",
		cIG.ID:     "a47",
		cProj.ID:   "a14",
		cKen.ID:    "a14",
		cMarie.ID:  "a69",
	}
	for id, wantAgent := range wantMap {
		got, err := st.GetInboxItem(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if got.AgentID != wantAgent {
			t.Fatalf("item %s agent_id = %q, want %q", id, got.AgentID, wantAgent)
		}
		if strings.Contains(got.PayloadJSON, `"via":"peerlink"`) {
			t.Fatalf("item %s still has via:peerlink: %s", id, got.PayloadJSON)
		}
	}
	// Verify options, default_value, default_at preserved on cAstro.
	gotAstro, _ := st.GetInboxItem(cAstro.ID)
	if len(gotAstro.Options) != 2 || gotAstro.DefaultValue != "No" || gotAstro.DefaultAt != defAt {
		t.Fatalf("fields not preserved on adopted item: %+v", gotAstro)
	}
	// Verify unmatched card was not guessed/touched.
	gotUnk, _ := st.GetInboxItem(cUnknown.ID)
	if !strings.Contains(gotUnk.PayloadJSON, `"via":"peerlink"`) || gotUnk.AgentID != "" {
		t.Fatalf("unmatched card was modified: %+v", gotUnk)
	}

	// 3. Adopting a second time changes nothing (idempotent).
	again := doAdopt(false)
	if len(again.Adopted) != 0 || len(again.Unmatched) != 1 {
		t.Fatalf("second adopt must be idempotent (0 adopted, 1 unmatched), got %+v", again)
	}
}

func TestMirrorOffFallbackResolvesLocallyAndDeliversToReleasedAgent(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	ownerKey := srv.HubKey()
	ctx := context.Background()

	// Mirror OFF
	_ = st.SetConfig(ctx, "peerlink_mirror_enabled", "false")
	_ = st.SetConfig(ctx, "peerlink_who_aliases", `{"poster":{"prefer_id":"a47","prefer_name":"Beta-Agent"}}`)
	_, _ = st.CreateAgent(ctx, store.Agent{ID: "a47", CanonicalName: "Beta-Agent", Space: "cave", Status: "sleeping"})

	meta, _ := json.Marshal(map[string]any{
		"via":           "peerlink",
		"peerlink_kind": "question",
		"peerlink_id":   "m999",
		"peerlink_who":  "Poster",
	})
	it, _ := st.CreateInboxItem(ctx, store.InboxItem{
		Kind:        "question",
		Space:       "cave",
		RefID:       "m999",
		Title:       "Publish reel?",
		Body:        "Should I post now?",
		PayloadJSON: string(meta),
		Options:     []string{"Yes", "No"},
	})

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/inbox/"+it.ID+"/resolve", bytes.NewBufferString(`{"resolution":"Yes"}`))
	req.Host = "127.0.0.1:7901"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", ownerKey)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on mirror-off fallback resolve, got %d %s", rr.Code, rr.Body.String())
	}

	// Verify a Crewbell delivery was queued for a47 with the owner's answer.
	var count int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM deliveries WHERE target_agent_id = 'a47'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 delivery queued for released agent a47, got %d", count)
	}
}

func TestPatchAgentLastConversationIDAndScheduleTargetAgentID(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	ownerKey := srv.HubKey()
	ctx := context.Background()

	agHeld, _ := st.CreateAgent(ctx, store.Agent{ID: "a63", CanonicalName: "Cal-Ender", Space: "cave", Status: "held", LastConversationID: "old-conv"})
	agOnline, _ := st.CreateAgent(ctx, store.Agent{ID: "a47", CanonicalName: "Insta-Graham", Space: "cave", Status: "online"})
	agStuck, _ := st.CreateAgent(ctx, store.Agent{ID: "a49", CanonicalName: "Alpha-Agent", Space: "cave", Status: "stuck"})
	sc, _ := st.CreateSchedule(ctx, store.Schedule{
		ID: "c28", Name: "Weekly Sync", Space: "cave", Kind: "cron", CronExpr: "0 9 * * 1",
		Prompt: "stats", Enabled: false, ApprovalStatus: "approved",
	})

	doPatch := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPatch, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		req.Host = "127.0.0.1:7901"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Crewbell-Key", ownerKey)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// Held agent can update last_conversation_id.
	if rr := doPatch("/v1/agents/"+agHeld.ID, `{"last_conversation_id":"ffa001f4-8230-4b3b-91f9-97dfe6d95fbf"}`); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 updating held agent conv, got %d %s", rr.Code, rr.Body.String())
	}
	gotHeld, _ := st.GetAgent(agHeld.ID)
	if gotHeld.LastConversationID != "ffa001f4-8230-4b3b-91f9-97dfe6d95fbf" {
		t.Fatalf("unexpected conv id: %q", gotHeld.LastConversationID)
	}

	// Online and stuck agents MUST refuse last_conversation_id change (409).
	if rr := doPatch("/v1/agents/"+agOnline.ID, `{"last_conversation_id":"new-conv-1"}`); rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 for online agent conv update, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := doPatch("/v1/agents/"+agStuck.ID, `{"last_conversation_id":"new-conv-2"}`); rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 for stuck agent conv update, got %d %s", rr.Code, rr.Body.String())
	}

	// PATCH /v1/schedules/{id} sets target_agent_id and auto-fills target_name.
	if rr := doPatch("/v1/schedules/"+sc.ID, `{"target_agent_id":"a49"}`); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 updating schedule target_agent_id, got %d %s", rr.Code, rr.Body.String())
	}
	gotSc, _ := st.GetSchedule(sc.ID)
	if gotSc.TargetAgentID != "a49" || gotSc.TargetName != "Alpha-Agent" {
		t.Fatalf("unexpected schedule target: id=%q name=%q", gotSc.TargetAgentID, gotSc.TargetName)
	}
}

func TestPeerlinkRetiredGuardsDoNotBlockReleaseAskOrScheduleEnable(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	ownerKey := srv.HubKey()
	ctx := context.Background()

	// Point read-only peerlink guards at temp files showing active peerlink state.
	plDir := t.TempDir()
	runFile := filepath.Join(plDir, "running.json")
	_ = os.WriteFile(runFile, []byte(`{"agents":[{"agent":"a56","name":"Monty-Metrics"}]}`), 0o600)
	_ = os.WriteFile(filepath.Join(plDir, "schedules.json"), []byte(`[{"id":"c1","status":"active"}]`), 0o600)
	t.Setenv("CREWBELL_PEERLINK_RUNNING_JSON", runFile)
	t.Setenv("CREWBELL_PEERLINK_DIR", plDir)

	ag, _ := st.CreateAgent(ctx, store.Agent{ID: "a56", CanonicalName: "Monty-Metrics", Space: "cave", Status: "held"})
	sc, _ := st.CreateSchedule(ctx, store.Schedule{
		ID: "c1", Name: "Pacer", Space: "cave", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "10 7-23/3 * * *", Prompt: "run", Enabled: false, ApprovalStatus: "approved",
	})

	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		req.Host = "127.0.0.1:7901"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Crewbell-Key", ownerKey)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// While mirror is enabled (or :7899 answers), guards MUST block.
	_ = st.SetConfig(ctx, "peerlink_mirror_enabled", "true")
	srv.SetPeerlinkProbeForTest(func() bool { return true })
	if rr := do("POST", "/v1/agents/"+ag.ID+"/release", `{}`); rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 release while peerlink active, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := do("PATCH", "/v1/schedules/"+sc.ID, `{"enabled":true}`); rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 schedule enable while peerlink active, got %d %s", rr.Code, rr.Body.String())
	}

	// When peerlink_mirror_enabled is false AND :7899 does not answer -> peerlink is retired, guards do NOT block!
	_ = st.SetConfig(ctx, "peerlink_mirror_enabled", "false")
	srv.SetPeerlinkProbeForTest(func() bool { return false })
	if rr := do("POST", "/v1/agents/"+ag.ID+"/release", `{}`); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 release when peerlink retired, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := do("PATCH", "/v1/schedules/"+sc.ID, `{"enabled":true}`); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 schedule enable when peerlink retired, got %d %s", rr.Code, rr.Body.String())
	}

	// Ask on a card for this now-offline agent should NOT say held_in_peerlink=true.
	it, _ := st.CreateInboxItem(ctx, store.InboxItem{Kind: "question", AgentID: ag.ID, Space: "cave", Title: "Q", Body: "B"})
	rrAsk := do("POST", "/v1/inbox/"+it.ID+"/ask", `{"text":"quick question"}`)
	if rrAsk.Code != http.StatusCreated {
		t.Fatalf("expected 201 on Ask, got %d %s", rrAsk.Code, rrAsk.Body.String())
	}
	var askResp map[string]any
	_ = json.Unmarshal(rrAsk.Body.Bytes(), &askResp)
	if askResp["held_in_peerlink"] == true {
		t.Fatalf("expected held_in_peerlink=false when peerlink is retired, got %+v", askResp)
	}
}
