package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/store"
)

func TestMCPInitializeListAndTools(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	a1, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "api", Space: "acme", Cwd: "/projects/acme/api", Status: "online", Summary: "Orders API"})
	_, _ = st.CreateAgent(ctx, store.Agent{CanonicalName: "web", Space: "acme", Cwd: "/projects/acme/web", Status: "online", Summary: "Frontend"})

	srv := New(st)

	// 1. initialize
	out, ok := srv.HandleRequest(ctx, a1.ID, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	if !ok || !strings.Contains(string(out), `"name":"crewbell"`) {
		t.Fatalf("unexpected initialize response: %s", out)
	}

	// 2. tools/list returns canonical tools
	out, _ = srv.HandleRequest(ctx, a1.ID, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	if !strings.Contains(string(out), `"propose_admin"`) || !strings.Contains(string(out), `"send_message"`) {
		t.Fatalf("missing canonical tools: %s", out)
	}

	// 3. list_peers excludes caller and returns same-space peer
	out, _ = srv.HandleRequest(ctx, a1.ID, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_peers","arguments":{}}}`))
	if !strings.Contains(string(out), "web (a2)") || strings.Contains(string(out), "api (a1)") {
		t.Fatalf("unexpected list_peers output: %s", out)
	}

	// 4. propose_admin queues an Inbox item
	out, _ = srv.HandleRequest(ctx, a1.ID, []byte(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"propose_admin","arguments":{"action":"cleanup","summary":"Remove offline workers"}}}`))
	if !strings.Contains(string(out), "p1") {
		t.Fatalf("expected proposal p1, got: %s", out)
	}
	items, _ := st.ListInbox("open")
	if len(items) != 1 || items[0].Kind != "proposal" {
		t.Fatalf("expected 1 open proposal in inbox, got %+v", items)
	}

	// 5. ServeStdio round-trip
	in := bytes.NewBufferString(`{"jsonrpc":"2.0","id":5,"method":"ping"}` + "\n")
	var buf bytes.Buffer
	if err := srv.ServeStdio(ctx, a1.ID, in, &buf); err != nil {
		t.Fatalf("stdio: %v", err)
	}
	var resp map[string]any
	if err := json.Unmarshal(buf.Bytes(), &resp); err != nil || resp["id"].(float64) != 5 {
		t.Fatalf("unexpected stdio response: %s", buf.String())
	}
}
