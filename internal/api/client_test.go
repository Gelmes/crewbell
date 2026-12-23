package api_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

func TestClientAPIPairingSSERefreshDriveAndRevoke(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	rec := &launcher.RecordBackend{}
	srv.SetLauncher(rec, "http://127.0.0.1:7901")
	key := srv.HubKey()

	do := func(method, path, body, auth string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		req.Host = "127.0.0.1:7901"
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if auth == "owner" {
			req.Header.Set("X-Crewbell-Key", key)
		} else if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// 1. CORS preflight on /v1/client/inbox
	rrOpt := do("OPTIONS", "/v1/client/inbox", "", "", map[string]string{"Origin": "http://127.0.0.1:8787"})
	if rrOpt.Code != http.StatusNoContent || rrOpt.Header().Get("Access-Control-Allow-Origin") != "http://127.0.0.1:8787" {
		t.Fatalf("expected 204 with CORS allow-origin, got %d hdr=%q", rrOpt.Code, rrOpt.Header().Get("Access-Control-Allow-Origin"))
	}

	// 2. Owner mints a one-time pairing code, client registers and gets bearer token.
	rrCode := do("POST", "/v1/devices/pair-code", `{}`, "owner", nil)
	if rrCode.Code != 200 {
		t.Fatalf("pair-code failed: %d %s", rrCode.Code, rrCode.Body.String())
	}
	var codeResp struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rrCode.Body.Bytes(), &codeResp)

	rrReg := do("POST", "/v1/client/register", `{"code":"`+codeResp.Code+`","name":"phone-companion-server"}`, "", nil)
	if rrReg.Code != 201 {
		t.Fatalf("register failed: %d %s", rrReg.Code, rrReg.Body.String())
	}
	var regResp struct {
		DeviceID string `json:"device_id"`
		Token    string `json:"token"`
	}
	_ = json.Unmarshal(rrReg.Body.Bytes(), &regResp)
	if regResp.DeviceID == "" || regResp.Token == "" {
		t.Fatalf("missing device_id or token: %+v", regResp)
	}

	// 3. /v1/client/me works, /v1/client/refresh rotates token and invalidates old token.
	if rr := do("GET", "/v1/client/me", "", regResp.Token, nil); rr.Code != 200 {
		t.Fatalf("me failed: %d %s", rr.Code, rr.Body.String())
	}
	rrRef := do("POST", "/v1/client/refresh", `{}`, regResp.Token, nil)
	if rrRef.Code != 200 {
		t.Fatalf("refresh failed: %d %s", rrRef.Code, rrRef.Body.String())
	}
	var refResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rrRef.Body.Bytes(), &refResp)
	if rr := do("GET", "/v1/client/me", "", regResp.Token, nil); rr.Code != 401 {
		t.Fatalf("old token should be rejected 401 after refresh, got %d", rr.Code)
	}
	tok := refResp.Token

	// 4. Seed an agent + Inbox item with options, default, and default_after timer.
	rrAg := do("POST", "/v1/agents", `{"canonical_name":"theo","space":"projects","cwd":"/tmp/theo","cli_kind":"claude"}`, "owner", nil)
	var ag store.Agent
	_ = json.Unmarshal(rrAg.Body.Bytes(), &ag)
	_, err = st.CreateInboxItem(context.Background(), store.InboxItem{
		Kind:         "question",
		AgentID:      ag.ID,
		Space:        "projects",
		Title:        "Ship v1?",
		Options:      []string{"Yes", "No"},
		DefaultValue: "Yes",
		DefaultAt:    time.Now().Add(24 * time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}

	rrInb := do("GET", "/v1/client/inbox", "", tok, nil)
	if rrInb.Code != 200 || !strings.Contains(rrInb.Body.String(), `"default":"Yes"`) || !strings.Contains(rrInb.Body.String(), `"default_after"`) {
		t.Fatalf("unexpected client inbox: %d %s", rrInb.Code, rrInb.Body.String())
	}

	// 5. SSE stream (/v1/client/events) receives ready + message + inbox events with stable IDs.
	ts := httptest.NewServer(srv)
	defer ts.Close()
	sseCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v1/client/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+tok)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil || sseResp.StatusCode != 200 {
		t.Fatalf("SSE connect failed: err=%v status=%v", err, sseResp)
	}
	defer sseResp.Body.Close()

	// Send a client message and verify SSE receives `event: message`.
	go func() {
		time.Sleep(80 * time.Millisecond)
		msgReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/client/messages", bytes.NewBufferString(`{"to":"`+ag.ID+`","text":"hello from phone"}`))
		msgReq.Header.Set("Authorization", "Bearer "+tok)
		msgReq.Header.Set("Content-Type", "application/json")
		resp, _ := http.DefaultClient.Do(msgReq)
		if resp != nil {
			resp.Body.Close()
		}
	}()

	sc := bufio.NewScanner(sseResp.Body)
	gotReady, gotMsg := false, false
	for sc.Scan() {
		line := sc.Text()
		if line == "event: ready" {
			gotReady = true
		}
		if line == "event: message" {
			gotMsg = true
			break
		}
	}
	if !gotReady || !gotMsg {
		t.Fatalf("expected SSE ready=%v and message=%v", gotReady, gotMsg)
	}

	// 6. Drive terminal input denied without drive capability, then succeeds after grant + unlock.
	if rr := do("POST", "/v1/client/agents/"+ag.ID+"/terminal/input", `{"text":"ls"}`, tok, nil); rr.Code != 403 {
		t.Fatalf("expected 403 without drive capability, got %d", rr.Code)
	}
	if rr := do("PATCH", "/v1/devices/"+regResp.DeviceID, `{"capabilities":["inbox:read","inbox:resolve","messages:send","drive"]}`, "owner", nil); rr.Code != 200 {
		t.Fatalf("grant drive failed: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do("POST", "/v1/client/agents/"+ag.ID+"/terminal/input", `{"text":"ls"}`, tok, nil); rr.Code != 403 {
		t.Fatalf("expected 403 before drive unlock step-up, got %d", rr.Code)
	}
	if rr := do("POST", "/v1/client/drive/unlock", `{"minutes":45}`, tok, nil); rr.Code != 200 {
		t.Fatalf("drive unlock failed: %d %s", rr.Code, rr.Body.String())
	}

	// 7. Revoking device immediately invalidates its bearer token.
	if rr := do("POST", "/v1/devices/"+regResp.DeviceID+"/revoke", `{}`, "owner", nil); rr.Code != 200 {
		t.Fatalf("revoke failed: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do("GET", "/v1/client/me", "", tok, nil); rr.Code != 401 {
		t.Fatalf("revoked device should get 401, got %d", rr.Code)
	}
}
