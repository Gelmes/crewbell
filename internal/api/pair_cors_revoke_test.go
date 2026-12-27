package api_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestPairCORSAndRevokeActorLogging(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.SetConfig(context.Background(), "pair_base_url", "https://hub.tail0000.ts.net:7902")
	_ = st.SetConfig(context.Background(), "client_origins", "https://hub.tail0000.ts.net:7902")

	logDir := t.TempDir()
	log, err := events.Open(logDir)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	srv := api.New(st, log)
	ownerKey := srv.HubKey()

	doProxied := func(method, path, origin, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		req.Host = "hub.tail0000.ts.net:7902"
		req.Header.Set("X-Forwarded-For", "100.64.0.2")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// 1. Same-tailnet origin passes CORS preflight on /v1/client/register and /v1/pair.
	for _, p := range []string{"/v1/client/register", "/v1/pair"} {
		rr := doProxied("OPTIONS", p, "https://laptop.tail0000.ts.net", "")
		if rr.Code != http.StatusNoContent {
			t.Fatalf("OPTIONS %s same-tailnet expected 204, got %d %s", p, rr.Code, rr.Body.String())
		}
		if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "https://laptop.tail0000.ts.net" {
			t.Fatalf("OPTIONS %s missing ACAO header: %q", p, got)
		}
	}

	// 2. Different tailnet, HTTP scheme, and external origins remain refused (403).
	for _, bad := range []string{
		"https://evil.other-tailnet.ts.net",
		"http://laptop.tail0000.ts.net",
		"https://evil.example.com",
	} {
		rr := doProxied("OPTIONS", "/v1/client/register", bad, "")
		if rr.Code != http.StatusForbidden {
			t.Fatalf("origin %s expected 403, got %d", bad, rr.Code)
		}
	}

	// 3. Address-only /v1/pair and empty-code /v1/client/register return a clear 400 guidance message.
	if rr := doProxied("POST", "/v1/pair", "capacitor://localhost", `{}`); rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "use a pair link from Devices › Pair a phone") {
		t.Fatalf("POST /v1/pair expected 400 guidance, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := doProxied("POST", "/v1/client/register", "capacitor://localhost", `{"name":"phone"}`); rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "use a pair link from Devices › Pair a phone") {
		t.Fatalf("empty-code register expected 400 guidance, got %d %s", rr.Code, rr.Body.String())
	}

	// 4. Device revoke logs actor, auth method, device name, remote, and UA.
	dev, err := st.CreateDevice(context.Background(), store.Device{
		Name: "pc-phone-test", TokenHash: "hash-test-1", Capabilities: []string{"inbox:read"},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "http://127.0.0.1:7901/v1/devices/"+dev.ID+"/revoke", bytes.NewBufferString(`{}`))
	req.Host = "127.0.0.1:7901"
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", ownerKey)
	req.Header.Set("X-Crewbell-Actor", "cli-test")
	req.Header.Set("User-Agent", "crewbell-test-ua")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("revoke failed: %d %s", rr.Code, rr.Body.String())
	}
	_ = log.Close()
	rawLog, err := os.ReadFile(filepath.Join(logDir, "events.log"))
	if err != nil {
		t.Fatal(err)
	}
	line := string(rawLog)
	for _, want := range []string{"device.revoke", "device=" + dev.ID, "name=pc-phone-test", "auth=hub_key", "actor_claim=cli-test", "remote=127.0.0.1:54321", "ua=crewbell-test-ua"} {
		if !strings.Contains(line, want) {
			t.Fatalf("events.log missing %q in:\n%s", want, line)
		}
	}

	// 5. client_origins_tailnet=false disables automatic same-tailnet CORS widening.
	_ = st.SetConfig(context.Background(), "client_origins_tailnet", "false")
	if rr := doProxied("OPTIONS", "/v1/client/register", "https://laptop.tail0000.ts.net", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when client_origins_tailnet=false, got %d", rr.Code)
	}
	// Exact configured origin still works.
	if rr := doProxied("OPTIONS", "/v1/client/register", "https://hub.tail0000.ts.net:7902", ""); rr.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for exact client_origins match, got %d", rr.Code)
	}
}
