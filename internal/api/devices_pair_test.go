package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestResolvePairURLDefaultsToLoopbackAndSupportsOverrides(t *testing.T) {
	// Default uses r.Host (loopback) and does not advertise unbound LAN/Tailscale IPs.
	u, isLoop, cands := resolvePairURL("127.0.0.1:7901", "", "", "ABCD1234")
	if u != "http://127.0.0.1:7901/pair?code=ABCD1234" || !isLoop {
		t.Fatalf("expected loopback default pair_url, got %q isLoop=%v", u, isLoop)
	}
	if len(cands) != 0 {
		t.Fatalf("expected no unbound reachable_hosts by default, got: %v", cands)
	}

	// Explicit override with port preserved (Tailscale Serve).
	u, isLoop, _ = resolvePairURL("127.0.0.1:7901", "https://hub.tail0000.ts.net:7902", "", "ABCD1234")
	if u != "https://hub.tail0000.ts.net:7902/pair?code=ABCD1234" || isLoop {
		t.Fatalf("expected Tailscale Serve override, got %q isLoop=%v", u, isLoop)
	}

	// Explicit HTTPS without port keeps default 443 (does not append :7901).
	u, isLoop, cands = resolvePairURL("127.0.0.1:7901", "", "https://hub.example.ts.net", "ABCD1234")
	if u != "https://hub.example.ts.net/pair?code=ABCD1234" || isLoop {
		t.Fatalf("expected configured https base without :7901, got %q isLoop=%v", u, isLoop)
	}
	if len(cands) != 1 || cands[0] != "https://hub.example.ts.net" {
		t.Fatalf("expected configured base in candidates, got: %v", cands)
	}
}

func TestMintPairCodeBlocksDriveAndSupportsHostOverride(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := NewWithKey(st, log, "secret-key")

	// Requesting drive capability while WebAuthn is a stub must be rejected.
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/devices/pair-code",
		bytes.NewBufferString(`{"capabilities":["inbox:read","drive"]}`))
	req.Host = "127.0.0.1:7901"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", "secret-key")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "WebAuthn") {
		t.Fatalf("expected 400 blocking drive capability, got %d %s", rec.Code, rec.Body.String())
	}

	// Valid request with explicit Tailscale host override.
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/devices/pair-code",
		bytes.NewBufferString(`{"host":"100.77.88.99"}`))
	req2.Host = "127.0.0.1:7901"
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Crewbell-Key", "secret-key")
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("pair-code failed: %d %s", rec2.Code, rec2.Body.String())
	}
	var resp struct {
		Code         string   `json:"code"`
		PairURL      string   `json:"pair_url"`
		Capabilities []string `json:"capabilities"`
		IsLoopback   bool     `json:"is_loopback"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp)
	if resp.PairURL != "http://100.77.88.99:7901/pair?code="+resp.Code || resp.IsLoopback {
		t.Fatalf("unexpected pair response: %+v", resp)
	}
	for _, c := range resp.Capabilities {
		if c == "drive" || c == "full_owner" {
			t.Fatalf("pair code must never include %q: %v", c, resp.Capabilities)
		}
	}
}
