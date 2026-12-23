package api_test

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

func TestOnDemandLifecycleCapAndTerminalSecurity(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	rec := &launcher.RecordBackend{}
	srv.SetLauncher(rec, "http://127.0.0.1:7900")
	key := srv.HubKey()

	do := func(method, path, body, authHeader string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7900"+path, bytes.NewBufferString(body))
		req.Host = "127.0.0.1:7900"
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if authHeader == "owner" {
			req.Header.Set("X-Crewbell-Key", key)
		} else if authHeader != "" {
			req.Header.Set("Authorization", "Bearer "+authHeader)
			req.Header.Set("X-Crewbell-PID", "12345")
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// 1. Settings: set max_live_agents=1 and day_end_cutoff=03:30.
	if rr := do("PUT", "/v1/settings", `{"day_end_cutoff":"03:30","max_live_agents":1}`, "owner"); rr.Code != 200 {
		t.Fatalf("put settings failed: %d %s", rr.Code, rr.Body.String())
	}

	// 2. Create two workday agents.
	rr1 := do("POST", "/v1/agents", `{"canonical_name":"a-one","space":"demo","cwd":"/tmp/a1","cli_kind":"agy"}`, "owner")
	rr2 := do("POST", "/v1/agents", `{"canonical_name":"a-two","space":"demo","cwd":"/tmp/a2","cli_kind":"agy"}`, "owner")
	var a1, a2 store.Agent
	_ = json.Unmarshal(rr1.Body.Bytes(), &a1)
	_ = json.Unmarshal(rr2.Body.Bytes(), &a2)

	// 3. Reject idle_timeout_hours=1 (must be 0 or >= 2).
	if rr := do("PATCH", "/v1/agents/"+a1.ID, `{"idle_timeout_hours":1}`, "owner"); rr.Code != 400 {
		t.Fatalf("expected 400 for idle_timeout_hours=1, got %d", rr.Code)
	}
	if rr := do("PATCH", "/v1/agents/"+a1.ID, `{"idle_timeout_hours":3}`, "owner"); rr.Code != 200 {
		t.Fatalf("expected 200 for idle_timeout_hours=3, got %d", rr.Code)
	}

	// 4. Start a1 (fits cap 1/1).
	if rr := do("POST", "/v1/agents/"+a1.ID+"/start", `{}`, "owner"); rr.Code != 200 {
		t.Fatalf("start a1 failed: %d %s", rr.Code, rr.Body.String())
	}
	// Owner override on a2 bypasses cap=1 with warning.
	rrStart2 := do("POST", "/v1/agents/"+a2.ID+"/start", `{}`, "owner")
	if rrStart2.Code != 200 || !bytes.Contains(rrStart2.Body.Bytes(), []byte("exceeded max_live_agents")) {
		t.Fatalf("expected owner override warning on a2, got %d %s", rrStart2.Code, rrStart2.Body.String())
	}

	// 5. Terminal input MUST reject agent launch tokens (401 owner auth required).
	tok := rec.Launched[0].Token
	if rr := do("POST", "/v1/agents/"+a1.ID+"/terminal/input", `{"text":"hi"}`, tok); rr.Code != 401 {
		t.Fatalf("expected 401 when agent token calls terminal/input, got %d", rr.Code)
	}

	// 6. Sleep a1 with agent handoff -> status sleeping & context pack contains handoff.
	if rr := do("POST", "/v1/agents/"+a1.ID+"/sleep", `{"reason":"day_end","handoff":"Finished auth refactor."}`, "owner"); rr.Code != 200 {
		t.Fatalf("sleep a1 failed: %d %s", rr.Code, rr.Body.String())
	}
	rrPack := do("GET", "/v1/agents/"+a1.ID+"/context-pack", "", "owner")
	if rrPack.Code != 200 || !bytes.Contains(rrPack.Body.Bytes(), []byte("Finished auth refactor.")) {
		t.Fatalf("expected handoff in context pack, got %d %s", rrPack.Code, rrPack.Body.String())
	}

	// 7. Cost endpoint returns live/sleeping counts and settings.
	rrCost := do("GET", "/v1/cost", "", "owner")
	if rrCost.Code != 200 || !bytes.Contains(rrCost.Body.Bytes(), []byte(`"sleeping_agents":1`)) {
		t.Fatalf("unexpected cost response: %d %s", rrCost.Code, rrCost.Body.String())
	}

	// 8. Permission mode: default is "ask", owner-only PATCH validates & propagates to launcher.
	if a1.PermissionMode != "ask" {
		t.Fatalf("expected default permission_mode=ask, got %q", a1.PermissionMode)
	}
	if rr := do("PATCH", "/v1/agents/"+a1.ID, `{"permission_mode":"full_auto"}`, tok); rr.Code != 401 {
		t.Fatalf("expected 401 when agent token tries to change permission_mode, got %d", rr.Code)
	}
	if rr := do("PATCH", "/v1/agents/"+a1.ID, `{"permission_mode":"yolo"}`, "owner"); rr.Code != 400 {
		t.Fatalf("expected 400 for invalid permission_mode, got %d", rr.Code)
	}
	if rr := do("PATCH", "/v1/agents/"+a1.ID, `{"permission_mode":"full_auto"}`, "owner"); rr.Code != 200 {
		t.Fatalf("expected 200 setting full_auto, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := do("POST", "/v1/agents/"+a1.ID+"/start", `{}`, "owner"); rr.Code != 200 {
		t.Fatalf("re-start a1 in full_auto failed: %d %s", rr.Code, rr.Body.String())
	}
	lastSpec := rec.Launched[len(rec.Launched)-1]
	if lastSpec.PermissionMode != "full_auto" {
		t.Fatalf("expected launcher Spec.PermissionMode=full_auto, got %q", lastSpec.PermissionMode)
	}

	// 9. Always-on per-session / delta-only per-turn context injection.
	if rr := do("POST", "/v1/rules", `{"space":"demo","text":"Never push to remote repos","status":"active"}`, "owner"); rr.Code != 201 {
		t.Fatalf("create rule failed: %d %s", rr.Code, rr.Body.String())
	}
	tokLatest := lastSpec.Token
	// First turn-context returns rules & peers.
	rrTurn := do("GET", "/v1/agents/turn-context", "", tokLatest)
	if rrTurn.Code != 200 || !bytes.Contains(rrTurn.Body.Bytes(), []byte("Never push to remote repos")) || !bytes.Contains(rrTurn.Body.Bytes(), []byte("a-two")) {
		t.Fatalf("expected rules and peer roster in turn-context, got %d %s", rrTurn.Code, rrTurn.Body.String())
	}
	// Second turn-context with no changes returns empty string (unchanged: true) to save tokens.
	rrSame := do("GET", "/v1/agents/turn-context", "", tokLatest)
	if rrSame.Code != 200 || !bytes.Contains(rrSame.Body.Bytes(), []byte(`"unchanged":true`)) || !bytes.Contains(rrSame.Body.Bytes(), []byte(`"turn_context":""`)) {
		t.Fatalf("expected unchanged empty turn-context on repeat turn, got %d %s", rrSame.Code, rrSame.Body.String())
	}
	// Adding a new rule triggers a delta on the next turn-context!
	if rr := do("POST", "/v1/rules", `{"space":"demo","text":"Keep commits local","status":"active"}`, "owner"); rr.Code != 201 {
		t.Fatalf("create rule 2 failed: %d", rr.Code)
	}
	rrDelta := do("GET", "/v1/agents/turn-context", "", tokLatest)
	if rrDelta.Code != 200 || !bytes.Contains(rrDelta.Body.Bytes(), []byte("Keep commits local")) {
		t.Fatalf("expected updated delta turn-context after new rule, got %d %s", rrDelta.Code, rrDelta.Body.String())
	}
	// SessionStart (/v1/agents/context-pack) on resumed/compacted session still returns full compact block.
	_ = do("GET", "/v1/agents/context-pack", "", tokLatest)
	rrResumed := do("GET", "/v1/agents/context-pack", "", tokLatest)
	if rrResumed.Code != 200 || !bytes.Contains(rrResumed.Body.Bytes(), []byte("Never push to remote repos")) {
		t.Fatalf("expected resumed context-pack to still include active rules, got %d %s", rrResumed.Code, rrResumed.Body.String())
	}
}
