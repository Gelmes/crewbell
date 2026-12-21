package scenarios

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/identity"
	"github.com/crewbell/crewbell/internal/store"
)

func TestScenarioLaunchFencingSSEAndContinuation(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	hubKey := srv.HubKey()
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 0. Cross-origin POST and unauthenticated POST are refused.
	xoReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/agents", bytes.NewBufferString(`{"canonical_name":"x"}`))
	xoReq.Header.Set("Content-Type", "application/json")
	xoReq.Header.Set("Origin", "https://evil.example")
	xoReq.Header.Set("X-Crewbell-Key", hubKey)
	if resp, err := http.DefaultClient.Do(xoReq); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-origin POST, got err=%v resp=%v", err, resp)
	}
	if code := postStatus(t, ts.URL+"/v1/messages", `{"to_kind":"user","to_ref":"user","text":"unauth"}`, "", "", 0); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated send_message, got %d", code)
	}

	// 1. Create two agents: api and web (owner auth).
	var apiAgent, webAgent store.Agent
	postJSON(t, ts.URL+"/v1/agents", `{"canonical_name":"api","space":"acme","cwd":"/projects/acme/api"}`, hubKey, "", 0, &apiAgent)
	postJSON(t, ts.URL+"/v1/agents", `{"canonical_name":"web","space":"acme","cwd":"/projects/acme/web"}`, hubKey, "", 0, &webAgent)

	// 2. Mint launch gen 1 for both (owner auth).
	var apiG1, webG1 identity.Launch
	postJSON(t, ts.URL+"/v1/agents/"+apiAgent.ID+"/launches", `{"intent":"launch"}`, hubKey, "", 0, &apiG1)
	postJSON(t, ts.URL+"/v1/agents/"+webAgent.ID+"/launches", `{"intent":"launch"}`, hubKey, "", 0, &webG1)

	// 3. Connect web gen 1 to SSE push stream (binds pid 2001).
	streamReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/stream", nil)
	streamReq.Header.Set("Authorization", "Bearer "+webG1.Token)
	streamReq.Header.Set("X-Crewbell-PID", "2001")
	streamResp, err := http.DefaultClient.Do(streamReq)
	if err != nil || streamResp.StatusCode != http.StatusOK {
		t.Fatalf("open stream failed: err=%v status=%v", err, streamResp)
	}
	defer streamResp.Body.Close()
	sc := bufio.NewScanner(streamResp.Body)
	readLine := func() string {
		for sc.Scan() {
			if l := sc.Text(); strings.HasPrefix(l, "event:") {
				return l
			}
		}
		return ""
	}
	if ev := readLine(); ev != "event: ready" {
		t.Fatalf("expected event: ready, got %q", ev)
	}

	// 4. Child process (pid 9999) trying to reuse webG1.Token is refused 409!
	if code := postStatus(t, ts.URL+"/v1/deliveries/pull", `{}`, "", webG1.Token, 9999); code != http.StatusConflict {
		t.Fatalf("expected 409 for child-process token reuse, got %d", code)
	}

	// 5. api sends a message to web -> pushed live on web's SSE stream!
	var sent map[string]any
	postJSON(t, ts.URL+"/v1/messages", `{"to_kind":"agent","to_ref":"`+webAgent.ID+`","text":"Orders endpoint live","expects_reply":true,"wake":true}`, "", apiG1.Token, 1001, &sent)
	if ev := readLine(); ev != "event: message" {
		t.Fatalf("expected event: message on SSE stream, got %q", ev)
	}

	// 6. Runtime background continuation (authenticated by web's current token) immediately fences web's old foreground stream!
	var webG2 identity.Launch
	postJSON(t, ts.URL+"/v1/agents/"+webAgent.ID+"/continue", `{"intent":"continue","pid":3002,"proc_start":555}`, "", webG1.Token, 2001, &webG2)
	if webG2.Generation != 2 {
		t.Fatalf("expected gen 2, got %+v", webG2)
	}
	if ev := readLine(); ev != "event: fenced" {
		t.Fatalf("expected event: fenced on superseded foreground stream, got %q", ev)
	}

	// 7. Fenced old process (webG1, pid 2001) keeps calling pull, send, and mcp -> gets 409 every time without touching state!
	for _, tc := range []struct{ path, body string }{
		{"/v1/deliveries/pull", `{}`},
		{"/v1/messages", `{"to_kind":"agent","to_ref":"` + apiAgent.ID + `","text":"ghost msg"}`},
		{"/v1/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`},
	} {
		if code := postStatus(t, ts.URL+tc.path, tc.body, "", webG1.Token, 2001); code != http.StatusConflict {
			t.Fatalf("fenced old process calling %s: expected 409, got %d", tc.path, code)
		}
	}

	// 8. New gen 2 acks the message (agent-keyed!) and verifies 0 due messages remain.
	mid := sent["id"].(string)
	postJSON(t, ts.URL+"/v1/deliveries/ack", `{"ids":["`+mid+`"],"stage":"seen_in_turn"}`, "", webG2.Token, 3002, nil)
	var pulled struct {
		Messages []any `json:"messages"`
	}
	postJSON(t, ts.URL+"/v1/deliveries/pull", `{}`, "", webG2.Token, 3002, &pulled)
	if len(pulled.Messages) != 0 {
		t.Fatalf("expected 0 due messages after seen_in_turn ack, got %d", len(pulled.Messages))
	}
}

func postStatus(t *testing.T, url, body, hubKey, token string, pid int) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if hubKey != "" {
		req.Header.Set("X-Crewbell-Key", hubKey)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if pid > 0 {
		req.Header.Set("X-Crewbell-PID", itoa(pid))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func postJSON(t *testing.T, url, body, hubKey, token string, pid int, out any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if hubKey != "" {
		req.Header.Set("X-Crewbell-Key", hubKey)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if pid > 0 {
		req.Header.Set("X-Crewbell-PID", itoa(pid))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("POST %s returned %d", url, resp.StatusCode)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("decode %s: %v", url, err)
		}
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
