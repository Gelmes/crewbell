package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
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

func TestMCPToolParityAdditions(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	broker := delivery.NewBroker(st, log)

	ctx := context.Background()
	a1, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "api", Space: "acme", Cwd: "/api", Status: "online"})
	a2, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "web", Space: "acme", Cwd: "/web", Status: "online", Role: "Frontend", Branch: "feat/ui"})

	srv := NewWithServices(st, broker, nil)
	cleared := make(chan string, 1)
	srv.OnClearContext(func(_ context.Context, agentID, notes string) {
		cleared <- agentID + ":" + notes
	})

	// 1. list_peers shows role & branch
	out, _ := srv.HandleRequest(ctx, a1.ID, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_peers","arguments":{}}}`))
	if !strings.Contains(string(out), "role: Frontend") || !strings.Contains(string(out), "branch: feat/ui") {
		t.Fatalf("expected role & branch in list_peers: %s", out)
	}

	// 2. set_goal updates headline
	out, _ = srv.HandleRequest(ctx, a1.ID, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"set_goal","arguments":{"goal":"Finish v2 cutover"}}}`))
	if !strings.Contains(string(out), "Goal updated") {
		t.Fatalf("set_goal failed: %s", out)
	}
	gotA1, _ := st.GetAgent(a1.ID)
	if gotA1.Headline != "Finish v2 cutover" {
		t.Fatalf("expected headline updated, got %q", gotA1.Headline)
	}

	// 3. send_message with files, jira, and space announcement + wake
	out, _ = srv.HandleRequest(ctx, a1.ID, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"send_message","arguments":{"to":"space:acme","kind":"announcement","wake":true,"jira":"PROJ-42","files":["/tmp/spec.md"],"text":"Release freeze at 5pm"}}}`))
	if !strings.Contains(string(out), "Sent (m1)") {
		t.Fatalf("announcement failed: %s", out)
	}
	msgs, _ := st.ListRecentMessages(a1.ID, 5)
	if len(msgs) == 0 || len(msgs[0].Files) != 1 || msgs[0].Files[0] != "/tmp/spec.md" || !strings.Contains(msgs[0].Text, "[Jira PROJ-42]") {
		t.Fatalf("expected persisted files & jira prefix, got %+v", msgs)
	}
	due, _ := broker.PullDue(ctx, a2.ID)
	if len(due) != 1 {
		t.Fatalf("expected announcement delivered to peer a2, got %d", len(due))
	}

	// 4. schedule add with gate_cmd queues owner approval in Inbox
	out, _ = srv.HandleRequest(ctx, a1.ID, []byte(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"schedule","arguments":{"action":"add","name":"Daily","cron_expr":"0 9 * * *","gate_cmd":"check.ps1","prompt":"Post"}}}`))
	if !strings.Contains(string(out), "owner approval") {
		t.Fatalf("expected schedule approval prompt, got: %s", out)
	}

	// 5. clear_context records handoff and triggers immediate restart callback
	out, _ = srv.HandleRequest(ctx, a1.ID, []byte(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"clear_context","arguments":{"notes":"Resume at step 3"}}}`))
	if !strings.Contains(string(out), "restarting fresh") {
		t.Fatalf("clear_context failed: %s", out)
	}
	if got := <-cleared; got != a1.ID+":Resume at step 3" {
		t.Fatalf("unexpected clear_context callback: %q", got)
	}
}
