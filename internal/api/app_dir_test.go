package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestServePhoneAppOnProxiedTSNetAndKeepOwnerUILocal(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := NewWithKey(st, log, "app-secret")

	appDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(appDir, "index.html"), []byte("<html><body>Phone PWA</body></html>"), 0o644)
	_ = os.WriteFile(filepath.Join(appDir, "sw.js"), []byte("self.addEventListener('push', ()=>{});"), 0o644)
	_ = os.MkdirAll(filepath.Join(appDir, "vendor"), 0o755)
	_ = os.WriteFile(filepath.Join(appDir, "vendor", "lib.js"), []byte("console.log('vendor');"), 0o644)
	_ = st.SetConfig(context.Background(), "app_dir", appDir)

	proxied := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://hub.tail0000.ts.net:7902"+path, nil)
		req.Host = "hub.tail0000.ts.net:7902"
		req.Header.Set("X-Forwarded-For", "100.64.0.5")
		req.Header.Set("Tailscale-User-Login", "owner@example.com")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Root serves phone app index.html with no-cache.
	if rec := proxied("/"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Phone PWA") || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("GET / proxied: code=%d cc=%q body=%q", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
	}
	// 2. sw.js served with no-cache.
	if rec := proxied("/sw.js"); rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("GET /sw.js proxied: code=%d cc=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	// 3. Other assets short-cached.
	if rec := proxied("/vendor/lib.js"); rec.Code != 200 || !strings.Contains(rec.Header().Get("Cache-Control"), "max-age=300") {
		t.Fatalf("GET /vendor/lib.js proxied: code=%d cc=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	// 4. Proxied /api/* and owner /v1/inbox stay 403.
	if rec := proxied("/api/status"); rec.Code != 403 {
		t.Fatalf("expected 403 on proxied /api/status, got %d", rec.Code)
	}
	if rec := proxied("/v1/inbox"); rec.Code != 403 {
		t.Fatalf("expected 403 on proxied /v1/inbox, got %d", rec.Code)
	}
	// 5. Spoofed localhost Host with proxy headers stays 403 even with app_dir set.
	spoof := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/", nil)
	spoof.Host = "127.0.0.1:7901"
	spoof.Header.Set("X-Forwarded-For", "100.64.0.5")
	recSpoof := httptest.NewRecorder()
	srv.ServeHTTP(recSpoof, spoof)
	if recSpoof.Code != 403 {
		t.Fatalf("expected 403 on spoofed localhost Host with XFF, got %d", recSpoof.Code)
	}
	// 6. Localhost (no proxy headers) still serves the owner Web UI.
	local := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/", nil)
	local.Host = "127.0.0.1:7901"
	recLocal := httptest.NewRecorder()
	srv.ServeHTTP(recLocal, local)
	if recLocal.Code != 200 || !strings.Contains(recLocal.Body.String(), "Crewbell") {
		t.Fatalf("expected owner Web UI on localhost /, got %d", recLocal.Code)
	}
}
