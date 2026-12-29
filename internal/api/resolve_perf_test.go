package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestInboxResolveIdempotencyAndSpeed(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := New(st, log)
	key := srv.HubKey()
	ctx := context.Background()

	ag, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Worker", Space: "projects", Status: "online"})
	it, err := st.CreateInboxItem(ctx, store.InboxItem{
		Kind:    "question",
		AgentID: ag.ID,
		Space:   "projects",
		Title:   "Ship smooth UI?",
		Options: []string{"Approve", "Hold"},
	})
	if err != nil {
		t.Fatalf("create inbox item: %v", err)
	}

	doOwner := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Crewbell-Key", key)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. First resolve succeeds quickly
	start := time.Now()
	rr1 := doOwner("POST", "/v1/inbox/"+it.ID+"/resolve", `{"resolution":"Approve"}`)
	elapsed := time.Since(start)
	if rr1.Code != http.StatusOK {
		t.Fatalf("first resolve failed: %d %s", rr1.Code, rr1.Body.String())
	}
	t.Logf("POST /v1/inbox/{id}/resolve elapsed: %v", elapsed)

	// 2. Rapid duplicate click with SAME resolution returns idempotent 200 OK
	rr2 := doOwner("POST", "/v1/inbox/"+it.ID+"/resolve", `{"resolution":"Approve"}`)
	if rr2.Code != http.StatusOK {
		t.Fatalf("idempotent double-click should return 200, got %d %s", rr2.Code, rr2.Body.String())
	}
	var dupResp map[string]any
	_ = json.Unmarshal(rr2.Body.Bytes(), &dupResp)
	if dupResp["idempotent"] != true {
		t.Fatalf("expected idempotent=true on duplicate resolve, got %+v", dupResp)
	}

	// 3. Conflicting second resolution STILL returns 409 Conflict (first answer wins)
	rr3 := doOwner("POST", "/v1/inbox/"+it.ID+"/resolve", `{"resolution":"Hold"}`)
	if rr3.Code != http.StatusConflict {
		t.Fatalf("conflicting second resolve should return 409, got %d %s", rr3.Code, rr3.Body.String())
	}

	// 4. Client API also returns idempotent 200 for same resolution and 409 for conflicting
	tok := "phone-idem-tok"
	_, _ = st.CreateDevice(ctx, store.Device{
		Name:         "Pixel",
		TokenHash:    hashClientToken(tok),
		Capabilities: []string{"inbox:read", "inbox:resolve"},
	})
	doClient := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/inbox/"+it.ID+"/resolve", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	if rr := doClient(`{"resolution":"Approve"}`); rr.Code != http.StatusOK {
		t.Fatalf("client idempotent resolve failed: %d %s", rr.Code, rr.Body.String())
	}
	if rr := doClient(`{"resolution":"Hold"}`); rr.Code != http.StatusConflict {
		t.Fatalf("client conflicting resolve should return 409, got %d %s", rr.Code, rr.Body.String())
	}

	// 5. /v1/cost returns immediately (non-blocking RAM cache)
	costStart := time.Now()
	rrCost := doOwner("GET", "/v1/cost", "")
	costElapsed := time.Since(costStart)
	if rrCost.Code != http.StatusOK {
		t.Fatalf("GET /v1/cost failed: %d %s", rrCost.Code, rrCost.Body.String())
	}
	if costElapsed > 250*time.Millisecond {
		t.Fatalf("GET /v1/cost should be non-blocking (<250ms), took %v", costElapsed)
	}
	t.Logf("GET /v1/cost elapsed: %v", costElapsed)
}
