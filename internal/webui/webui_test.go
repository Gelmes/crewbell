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

func TestInboxCardActionLabels(t *testing.T) {
	h := Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: code=%d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`title="Ask a follow-up (keeps this card open)" aria-label="Ask (keeps this card open)">Ask</button>`,
		`title="Send as your answer (closes this card)" aria-label="Send and close (closes this card)">Send &amp; Close</button>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/app.js missing expected button markup %q", want)
		}
	}
	for _, old := range []string{
		"Ask (keeps open)",
		"Send as my answer (closes)",
	} {
		if strings.Contains(body, old) {
			t.Fatalf("/app.js still contains old button label %q", old)
		}
	}
}
