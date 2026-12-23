package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEmbeddedWebUIAssets(t *testing.T) {
	h := Handler()
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/", "Crewbell"},
		{"/logo.svg", "<svg"},
		{"/app.css", "--copper"},
		{"/qr.js", "CrewbellQR"},
		{"/devices.js", "CrewbellDevices"},
		{"/app.js", "/v1/inbox"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("GET %s: code=%d missing %q", tc.path, rec.Code, tc.want)
		}
	}
}
