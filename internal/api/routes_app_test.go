package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestServePhoneAppUsesContentETagNoLastModifiedAndUpdatesWithOlderMtime(t *testing.T) {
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

	appDir := t.TempDir()
	swPath := filepath.Join(appDir, "sw.js")
	v1 := []byte("const CACHE = 'v1';\n")
	if err := os.WriteFile(swPath, v1, 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := os.Chtimes(swPath, now, now); err != nil {
		t.Fatal(err)
	}

	if err := st.SetConfig(context.Background(), "app_dir", appDir); err != nil {
		t.Fatal(err)
	}
	srv := New(st, log)

	getSW := func(ifNoneMatch, ifModSince string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://hub.example.ts.net/sw.js", nil)
		req.Header.Set("X-Forwarded-For", "100.64.0.1")
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		if ifModSince != "" {
			req.Header.Set("If-Modified-Since", ifModSince)
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// 1. Initial fetch: 200 OK, ETag set, Cache-Control no-cache, NO Last-Modified.
	rr1 := getSW("", "")
	if rr1.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr1.Code, rr1.Body.String())
	}
	etag1 := rr1.Header().Get("ETag")
	if etag1 == "" {
		t.Fatalf("expected content ETag header")
	}
	if lm := rr1.Header().Get("Last-Modified"); lm != "" {
		t.Fatalf("Last-Modified must be omitted, got %q", lm)
	}
	if cc := rr1.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("expected Cache-Control=no-cache for sw.js, got %q", cc)
	}

	// 2. Unchanged content with matching If-None-Match -> 304 Not Modified.
	rr2 := getSW(etag1, "")
	if rr2.Code != http.StatusNotModified {
		t.Fatalf("expected 304 on matching ETag, got %d", rr2.Code)
	}

	// 3. Replace sw.js with NEW content and an OLDER mtime (48h earlier, e.g. restored backup).
	v2 := []byte("const CACHE = 'v2-restored';\n")
	if err := os.WriteFile(swPath, v2, 0o644); err != nil {
		t.Fatal(err)
	}
	older := now.Add(-48 * time.Hour)
	if err := os.Chtimes(swPath, older, older); err != nil {
		t.Fatal(err)
	}

	// Browser sends old ETag + newer If-Modified-Since -> MUST still return 200 with new body & new ETag!
	rr3 := getSW(etag1, now.Format(http.TimeFormat))
	if rr3.Code != http.StatusOK {
		t.Fatalf("expected 200 for changed content with older mtime, got %d", rr3.Code)
	}
	if rr3.Body.String() != string(v2) {
		t.Fatalf("expected updated sw.js body %q, got %q", string(v2), rr3.Body.String())
	}
	etag2 := rr3.Header().Get("ETag")
	if etag2 == "" || etag2 == etag1 {
		t.Fatalf("expected new ETag distinct from %q, got %q", etag1, etag2)
	}
	if lm := rr3.Header().Get("Last-Modified"); lm != "" {
		t.Fatalf("Last-Modified must still be omitted, got %q", lm)
	}
}
