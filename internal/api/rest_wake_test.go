package api_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

func TestRESTSendMessageWakesSleepingAgentByDefault(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	rec := &launcher.RecordBackend{}
	srv.SetLauncher(rec, "http://127.0.0.1:7901")
	ownerKey := srv.HubKey()

	ag, err := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Gemma-Thumbs",
		Space:         "cave",
		CLIKind:       "agy",
		RunStyle:      "workday",
		Status:        "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}

	do := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/messages", bytes.NewBufferString(body))
		req.Host = "127.0.0.1:7901"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Crewbell-Key", ownerKey)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// Explicit wake=false does NOT wake the sleeping agent.
	if rr := do(`{"to_kind":"agent","to_ref":"` + ag.ID + `","text":"quiet note","wake":false}`); rr.Code != http.StatusCreated {
		t.Fatalf("send wake=false failed: %d %s", rr.Code, rr.Body.String())
	}
	time.Sleep(50 * time.Millisecond)
	if len(rec.Launched) != 0 {
		t.Fatalf("expected 0 launches when wake=false, got %d", len(rec.Launched))
	}

	// Omitting wake defaults to wake=true (matching MCP send_message) and wakes the sleeping agent.
	if rr := do(`{"to_kind":"agent","to_ref":"` + ag.ID + `","text":"please make a thumbnail"}`); rr.Code != http.StatusCreated {
		t.Fatalf("send default-wake failed: %d %s", rr.Code, rr.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(rec.Launched) >= 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected REST POST /v1/messages without wake field to wake sleeping agent, got 0 launches")
}
