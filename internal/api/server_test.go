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

func TestAPIHealthAgentsTasksAndMCP(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := New(st, log)

	// Health check + protocol header
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("X-Crewbell-Protocol") != "1" {
		t.Fatalf("unexpected health: code=%d proto=%q body=%s", rec.Code, rec.Header().Get("X-Crewbell-Protocol"), rec.Body.String())
	}

	// Create agent
	req := httptest.NewRequest(http.MethodPost, "/v1/agents", bytes.NewBufferString(`{"canonical_name":"api","space":"acme","cwd":"/projects/acme/api","cli_kind":"claude"}`))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create agent failed: %d %s", rec.Code, rec.Body.String())
	}
	var created store.Agent
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if created.ID != "a1" {
		t.Fatalf("expected agent a1, got %+v", created)
	}

	// MCP Streamable HTTP tools/list
	mcpReq := httptest.NewRequest(http.MethodPost, "/v1/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mcpReq.Header.Set("X-Crewbell-Agent", created.ID)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, mcpReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"propose_admin"`) {
		t.Fatalf("unexpected /v1/mcp response: %d %s", rec.Code, rec.Body.String())
	}
}
