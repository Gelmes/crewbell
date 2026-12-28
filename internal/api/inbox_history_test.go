package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/embed"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

type stubSemanticEmbedder struct{}

func (stubSemanticEmbedder) Name() string { return "stub-semantic" }
func (stubSemanticEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	low := strings.ToLower(text)
	// Map deployment/hosting concepts to axis 0 and logging/retention to axis 1.
	v := []float32{0.01, 0.01, 0.01}
	if strings.Contains(low, "railway") || strings.Contains(low, "deploy") || strings.Contains(low, "production") || strings.Contains(low, "hosting") {
		v[0] = 1.0
	}
	if strings.Contains(low, "archive") || strings.Contains(low, "log") || strings.Contains(low, "retention") {
		v[1] = 1.0
	}
	return embed.Normalize(v), nil
}

func TestInboxHistoryFTS5AndSearchDecisions(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetEmbedder(stubSemanticEmbedder{})
	ownerKey := srv.HubKey()
	ctx := context.Background()

	ag1, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Convene", Space: "cave", Status: "online"})
	ag2, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Folio-Frame", Space: "ops", Status: "online"})
	tk, _ := st.CreateTask(ctx, store.Task{Space: "cave", Title: "Deploy metrics endpoint", OwnerAgentID: ag1.ID})
	mv, _ := st.CreateMirroredUserMessage(ctx, store.MessageView{
		FromAgentID: ag1.ID, FromName: "Convene", Kind: "message", TaskID: tk.ID,
		Text: "Deploy Vitalgather metrics to Railway?", ExpectsReply: true,
	}, "", 0)

	// 1. Answered question linked to task tk.
	q1, err := st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "question", AgentID: ag1.ID, Space: "cave", RefID: mv.ID,
		Title: "Deploy Vitalgather metrics to Railway?", Body: "Ready to push Railway config.",
		Options: []string{"Deploy it", "Hold"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolveInboxItem(ctx, q1.ID, "Deploy it"); err != nil {
		t.Fatal(err)
	}

	// 2. Open FYI (counts in open tab & open count).
	if _, err := st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "fyi", AgentID: ag2.ID, Space: "ops",
		Title: "Beta site live", Body: "Deployed preview build.",
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Expired default item (resolved at >= default_at with default_value).
	old := time.Now().Unix() - 2*store.MinDefaultDelaySeconds
	qExp, err := st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "question", AgentID: ag2.ID, Space: "ops",
		Title: "Auto-archive logs?", Body: "Rotate after 30 days.",
		DefaultValue: "Keep", DefaultAt: old + store.MinDefaultDelaySeconds, CreatedAt: old,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolveInboxItem(ctx, qExp.ID, "Keep"); err != nil {
		t.Fatal(err)
	}

	do := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901"+path, nil)
		req.Host = "127.0.0.1:7901"
		req.Header.Set("X-Crewbell-Key", ownerKey)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// Search Decisions tab with FTS5 keyword "Railway" (and punctuation-safe query).
	rr := do("/v1/inbox/search?tab=decisions&q=Railway%20metrics%3F")
	if rr.Code != http.StatusOK {
		t.Fatalf("search failed: %d %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Counts store.InboxCounts `json:"counts"`
		Items  []struct {
			ID         string `json:"id"`
			Resolution string `json:"resolution"`
			AgentName  string `json:"agent_name"`
			TaskID     string `json:"task_id"`
			Snippet    string `json:"snippet"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Counts.Open != 1 || resp.Counts.Decisions != 2 || resp.Counts.Expired != 1 || resp.Counts.All != 3 {
		t.Fatalf("unexpected tab counts: %+v", resp.Counts)
	}
	if len(resp.Items) != 1 || resp.Items[0].ID != q1.ID || resp.Items[0].Resolution != "Deploy it" ||
		resp.Items[0].AgentName != "Convene" || resp.Items[0].TaskID != tk.ID || !strings.Contains(resp.Items[0].Snippet, "[[") {
		t.Fatalf("unexpected search hit: %+v", resp.Items)
	}

	// Filter by space=ops on expired tab.
	rrExp := do("/v1/inbox/search?tab=expired&space=ops")
	if rrExp.Code != http.StatusOK || !strings.Contains(rrExp.Body.String(), qExp.ID) {
		t.Fatalf("expected expired item %s in ops, got %d %s", qExp.ID, rrExp.Code, rrExp.Body.String())
	}

	// Verify MCP search_decisions tool returns past decision.
	lReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/"+ag1.ID+"/launches", bytes.NewBufferString(`{"intent":"test"}`))
	lReq.Host = "127.0.0.1:7901"
	lReq.Header.Set("Content-Type", "application/json")
	lReq.Header.Set("X-Crewbell-Key", ownerKey)
	lRR := httptest.NewRecorder()
	srv.ServeHTTP(lRR, lReq)
	var launch struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(lRR.Body.Bytes(), &launch)
	if launch.Token == "" {
		t.Fatalf("mint launch failed: %d %s", lRR.Code, lRR.Body.String())
	}
	mcpBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_decisions","arguments":{"query":"Deploy","space":"cave"}}}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/mcp", bytes.NewBufferString(mcpBody))
	req.Host = "127.0.0.1:7901"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+launch.Token)
	req.Header.Set("X-Crewbell-PID", "12345")
	rrMCP := httptest.NewRecorder()
	srv.ServeHTTP(rrMCP, req)
	if rrMCP.Code != http.StatusOK || !strings.Contains(rrMCP.Body.String(), "Deploy it") {
		t.Fatalf("MCP search_decisions failed: %d %s", rrMCP.Code, rrMCP.Body.String())
	}

	// Verify semantic/hybrid search finds "Deploy Vitalgather metrics to Railway?" via conceptual query "hosting production"
	// even with zero exact keyword overlap in FTS5.
	rrSem := do("/v1/inbox/search?tab=decisions&q=hosting%20production")
	if rrSem.Code != http.StatusOK {
		t.Fatalf("semantic search failed: %d %s", rrSem.Code, rrSem.Body.String())
	}
	var semResp struct {
		Mode       string `json:"mode"`
		EmbedModel string `json:"embed_model"`
		Items      []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	_ = json.Unmarshal(rrSem.Body.Bytes(), &semResp)
	if semResp.Mode != "hybrid" || semResp.EmbedModel != "stub-semantic" || len(semResp.Items) == 0 || semResp.Items[0].ID != q1.ID {
		t.Fatalf("expected hybrid semantic hit %s for 'hosting production', got %+v", q1.ID, semResp)
	}
}
