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

func TestAPIHealthAgentsTasksAndMCP(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := New(st, log)
	key := srv.HubKey()

	// Health check + protocol header
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7900/v1/health", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("X-Crewbell-Protocol") != "1" {
		t.Fatalf("unexpected health: code=%d proto=%q body=%s", rec.Code, rec.Header().Get("X-Crewbell-Protocol"), rec.Body.String())
	}

	// Create agent (requires owner hub key + JSON Content-Type)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7900/v1/agents", bytes.NewBufferString(`{"canonical_name":"api","space":"acme","cwd":"/projects/acme/api","cli_kind":"claude"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", key)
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

	// Duplicate name in same space returns 409 Conflict (no -2 suffixing).
	dupReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7900/v1/agents", bytes.NewBufferString(`{"canonical_name":"API","space":"acme"}`))
	dupReq.Header.Set("Content-Type", "application/json")
	dupReq.Header.Set("X-Crewbell-Key", key)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, dupReq)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate name in space, got %d %s", rec.Code, rec.Body.String())
	}

	// Mint launch token and call MCP Streamable HTTP tools/list
	launchReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7900/v1/agents/"+created.ID+"/launches", bytes.NewBufferString(`{"intent":"launch"}`))
	launchReq.Header.Set("Content-Type", "application/json")
	launchReq.Header.Set("X-Crewbell-Key", key)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, launchReq)
	var launch identity.Launch
	_ = json.Unmarshal(rec.Body.Bytes(), &launch)

	mcpReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7900/v1/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Authorization", "Bearer "+launch.Token)
	mcpReq.Header.Set("X-Crewbell-PID", "1010")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, mcpReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"propose_admin"`) {
		t.Fatalf("unexpected /v1/mcp response: %d %s", rec.Code, rec.Body.String())
	}
}
