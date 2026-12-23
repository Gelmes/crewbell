package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/identity"
	"github.com/crewbell/crewbell/internal/store"
)

func TestSecurityHostOriginContentTypeAndSessionCookie(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := NewWithKey(st, log, "test-hub-secret")

	// 1. Non-localhost Host rejected (DNS rebinding protection).
	req := httptest.NewRequest(http.MethodGet, "http://evil.example:7900/v1/health", nil)
	req.Host = "evil.example:7900"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bad Host, got %d", rec.Code)
	}

	// 2. Cross-origin Origin rejected.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7900/v1/inbox", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin, got %d", rec.Code)
	}

	// 3. POST without Content-Type: application/json rejected (415).
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7900/v1/agents", bytes.NewBufferString(`{"canonical_name":"api"}`))
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("X-Crewbell-Key", "test-hub-secret")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain POST, got %d", rec.Code)
	}

	// 4. Unauthenticated owner & agent routes rejected (401).
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/inbox"},
		{http.MethodPost, "/v1/agents"},
		{http.MethodPost, "/v1/agents/a1/launches"},
		{http.MethodPost, "/v1/agents/a1/continue"},
		{http.MethodPost, "/v1/agents/a1/retire"},
		{http.MethodPost, "/v1/messages"},
		{http.MethodPost, "/v1/mcp"},
	} {
		r := httptest.NewRequest(tc.method, "http://127.0.0.1:7900"+tc.path, bytes.NewBufferString(`{"text":"hi"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth: expected 401, got %d (%s)", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// 5. One-time login link -> HttpOnly SameSite=Strict cookie -> unlocks /v1/inbox; replay rejected.
	linkReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7900/v1/auth/link", bytes.NewBufferString(`{}`))
	linkReq.Header.Set("Content-Type", "application/json")
	linkReq.Header.Set("X-Crewbell-Key", "test-hub-secret")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, linkReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("mint link failed: %d %s", rec.Code, rec.Body.String())
	}
	var linkResp struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &linkResp)

	redeem := httptest.NewRecorder()
	srv.ServeHTTP(redeem, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7900"+linkResp.Path, nil))
	if redeem.Code != http.StatusFound || len(redeem.Result().Cookies()) == 0 {
		t.Fatalf("redeem link failed: %d", redeem.Code)
	}
	cookie := redeem.Result().Cookies()[0]
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie must be HttpOnly + SameSite=Strict: %+v", cookie)
	}

	// Replay of same one-time link fails.
	replay := httptest.NewRecorder()
	srv.ServeHTTP(replay, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7900"+linkResp.Path, nil))
	if replay.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on login link replay, got %d", replay.Code)
	}

	// Cookie grants access to /v1/inbox.
	inboxReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7900/v1/inbox", nil)
	inboxReq.AddCookie(cookie)
	inboxRec := httptest.NewRecorder()
	srv.ServeHTTP(inboxRec, inboxReq)
	if inboxRec.Code != http.StatusOK {
		t.Fatalf("expected 200 with session cookie, got %d", inboxRec.Code)
	}

	// 6. Agent token with pid=0 rejected (400), and agent A cannot retire unrelated agent B (403).
	a1, _ := st.CreateAgent(req.Context(), store.Agent{CanonicalName: "api", Space: "acme"})
	a2, _ := st.CreateAgent(req.Context(), store.Agent{CanonicalName: "web", Space: "acme"})
	l1, _ := srv.identity.MintLaunch(req.Context(), a1.ID, "launch")

	noPidReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7900/v1/deliveries/pull", bytes.NewBufferString(`{}`))
	noPidReq.Header.Set("Content-Type", "application/json")
	noPidReq.Header.Set("Authorization", "Bearer "+l1.Token)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, noPidReq)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when X-Crewbell-PID omitted/0, got %d (%s)", w.Code, w.Body.String())
	}

	retireOther := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7900/v1/agents/"+a2.ID+"/retire", bytes.NewBufferString(`{}`))
	retireOther.Header.Set("Content-Type", "application/json")
	retireOther.Header.Set("Authorization", "Bearer "+l1.Token)
	retireOther.Header.Set("X-Crewbell-PID", "1234")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, retireOther)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 retiring unrelated agent, got %d (%s)", w.Code, w.Body.String())
	}
	_ = identity.ErrPIDRequired
}

func TestOwnerSessionSurvivesHubRestart(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")

	// Hub instance 1: mint login link and redeem session cookie.
	srv1 := NewWithKey(st, log, "restart-secret")
	linkReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/auth/link", bytes.NewBufferString(`{}`))
	linkReq.Header.Set("Content-Type", "application/json")
	linkReq.Header.Set("X-Crewbell-Key", "restart-secret")
	rec := httptest.NewRecorder()
	srv1.ServeHTTP(rec, linkReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("mint link failed: %d %s", rec.Code, rec.Body.String())
	}
	var linkResp struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &linkResp)

	redeem := httptest.NewRecorder()
	srv1.ServeHTTP(redeem, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901"+linkResp.Path, nil))
	if redeem.Code != http.StatusFound || len(redeem.Result().Cookies()) == 0 {
		t.Fatalf("redeem failed: %d", redeem.Code)
	}
	cookie := redeem.Result().Cookies()[0]
	if cookie.MaxAge <= 0 {
		t.Fatalf("expected persistent MaxAge on owner session cookie, got %d", cookie.MaxAge)
	}

	// Hub instance 2 (fresh in-memory AuthGuard sharing the same SQLite store): cookie must still work.
	srv2 := NewWithKey(st, log, "restart-secret")
	inboxReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/inbox", nil)
	inboxReq.AddCookie(cookie)
	inboxRec := httptest.NewRecorder()
	srv2.ServeHTTP(inboxRec, inboxReq)
	if inboxRec.Code != http.StatusOK {
		t.Fatalf("expected 200 after hub restart with persisted session cookie, got %d (%s)", inboxRec.Code, inboxRec.Body.String())
	}
}

func TestTailscaleProxyHostAllowedOnClientRoutesOnly(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := NewWithKey(st, log, "proxy-secret")

	// Tailscale Serve Host header allowed on /v1/health and /v1/client/*
	for _, tc := range []struct {
		method   string
		path     string
		wantCode int
	}{
		{http.MethodGet, "/v1/health", http.StatusOK},
		{http.MethodGet, "/v1/client/me", http.StatusUnauthorized}, // passes Host check, hits bearer auth
		{http.MethodGet, "/v1/inbox", http.StatusForbidden},        // owner route stays localhost-only
	} {
		req := httptest.NewRequest(tc.method, "https://hub.tail0000.ts.net:7902"+tc.path, nil)
		req.Host = "hub.tail0000.ts.net:7902"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != tc.wantCode {
			t.Fatalf("%s %s with ts.net Host: expected %d, got %d (%s)", tc.method, tc.path, tc.wantCode, rec.Code, rec.Body.String())
		}
	}

	// Untrusted external Host still rejected on /v1/client/*
	req := httptest.NewRequest(http.MethodGet, "https://evil.example:7902/v1/client/me", nil)
	req.Host = "evil.example:7902"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for evil.example on /v1/client/me, got %d", rec.Code)
	}

	// Proxied requests carrying X-Forwarded-For or Tailscale-User-* headers must be refused on owner routes
	// even if the client spoofs Host: 127.0.0.1:7901.
	for _, hdr := range [][2]string{
		{"X-Forwarded-For", "100.64.0.5"},
		{"Tailscale-User-Login", "owner@example.com"},
		{"Tailscale-User-Name", "owner"},
	} {
		for _, path := range []string{"/v1/inbox", "/"} {
			r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901"+path, nil)
			r.Host = "127.0.0.1:7901"
			r.Header.Set("X-Crewbell-Key", "proxy-secret")
			r.Header.Set(hdr[0], hdr[1])
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r)
			if w.Code != http.StatusForbidden {
				t.Fatalf("expected 403 on %s with spoofed localhost Host + %s, got %d (%s)", path, hdr[0], w.Code, w.Body.String())
			}
		}
	}

	// Proxied /v1/health and /v1/client/* remain allowed when carrying Tailscale proxy headers.
	rClient := httptest.NewRequest(http.MethodGet, "https://hub.tail0000.ts.net:7902/v1/health", nil)
	rClient.Host = "hub.tail0000.ts.net:7902"
	rClient.Header.Set("X-Forwarded-For", "100.64.0.5")
	rClient.Header.Set("Tailscale-User-Login", "owner@example.com")
	wClient := httptest.NewRecorder()
	srv.ServeHTTP(wClient, rClient)
	if wClient.Code != http.StatusOK {
		t.Fatalf("expected 200 on proxied /v1/health, got %d (%s)", wClient.Code, wClient.Body.String())
	}

	// Config-driven CORS origin on /v1/client/* (preflight + SSE headers)
	_ = st.SetConfig(rClient.Context(), "client_origins", "https://example.github.io")
	pre := httptest.NewRequest(http.MethodOptions, "https://hub.tail0000.ts.net:7902/v1/client/events", nil)
	pre.Host = "hub.tail0000.ts.net:7902"
	pre.Header.Set("Origin", "https://example.github.io")
	wPre := httptest.NewRecorder()
	srv.ServeHTTP(wPre, pre)
	if wPre.Code != http.StatusNoContent ||
		wPre.Header().Get("Access-Control-Allow-Origin") != "https://example.github.io" ||
		!strings.Contains(wPre.Header().Get("Access-Control-Allow-Headers"), "Last-Event-ID") {
		t.Fatalf("expected 204 CORS preflight with Last-Event-ID, got %d hdr=%v", wPre.Code, wPre.Header())
	}

	badOrig := httptest.NewRequest(http.MethodOptions, "https://hub.tail0000.ts.net:7902/v1/client/events", nil)
	badOrig.Host = "hub.tail0000.ts.net:7902"
	badOrig.Header.Set("Origin", "https://untrusted.example")
	wBad := httptest.NewRecorder()
	srv.ServeHTTP(wBad, badOrig)
	if wBad.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unconfigured CORS origin, got %d", wBad.Code)
	}
}
