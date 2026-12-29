package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

func TestPeerlinkInboxMirrorEndToEnd(t *testing.T) {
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

	// Seed one held agent ("Convene") and one moved/online agent ("Tampa Bay").
	_, _ = st.CreateAgent(context.Background(), store.Agent{CanonicalName: "Convene", Space: "cave", Status: "held"})
	_, _ = st.CreateAgent(context.Background(), store.Agent{CanonicalName: "Tampa Bay", Space: "cave", Status: "online"})

	now := float64(time.Now().Unix())
	const mirrorTok = "pl_converse_test_token"

	var (
		plMu          sync.Mutex
		plInboxItems  = []map[string]any{
			{"kind": "question", "id": "m9001", "who": "Convene", "since": now - 60, "title": "Dummy question: deploy staging?", "text": "Dummy question: deploy staging?\n1. Deploy it\n2. Hold"},
			{"kind": "task", "id": "t901", "who": "Lead-Belly", "since": now - 120, "title": "Dummy task for owner", "text": "Dummy task for owner: review draft."},
			{"kind": "question", "id": "m9003", "who": "Tampa Bay", "since": now - 30, "title": "Moved agent question", "text": "Should NOT be mirrored because Tampa Bay is online in Crewbell."},
			{"kind": "approval", "id": "s99", "who": "Ken Johnson", "since": now - 10, "title": "Spawn approval", "text": "Approvals are not mirrored."},
		}
		plMessages = []map[string]any{
			{"id": "m9001", "ts": now - 60, "from_name": "Convene", "from_space": "cave", "text": "Dummy question: deploy staging?\n1. Deploy it\n2. Hold", "options": []string{"Deploy it", "Hold"}, "kind": "question", "needs_answer": true, "state": "open", "default": "Hold", "default_at": now + 86400},
			{"id": "m9002", "ts": now - 45, "from_name": "Chaplin-Files", "from_space": "cave", "text": "Dummy FYI: beta is live.", "options": []string{}, "kind": "info", "needs_answer": false, "state": "unread"},
		}
		plCalls []map[string]any
	)

	mockPeerlink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+mirrorTok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		plMu.Lock()
		defer plMu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/client/inbox":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": plInboxItems, "user": "owner"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/client/messages":
			_ = json.NewEncoder(w).Encode(map[string]any{"messages": plMessages})
		case r.Method == http.MethodPost && r.URL.Path == "/api/client/send":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			plCalls = append(plCalls, map[string]any{"path": r.URL.Path, "body": body})
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "m9901", "to": body["to"]})
		case r.Method == http.MethodPost && r.URL.Path == "/api/client/inbox":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			plCalls = append(plCalls, map[string]any{"path": r.URL.Path, "body": body})
			// Remove answered item from mock peerlink inbox.
			id, _ := body["id"].(string)
			next := plInboxItems[:0]
			for _, it := range plInboxItems {
				if it["id"] != id {
					next = append(next, it)
				}
			}
			plInboxItems = next
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/client/messages/") && strings.HasSuffix(r.URL.Path, "/dismiss"):
			plCalls = append(plCalls, map[string]any{"path": r.URL.Path})
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			mid := parts[len(parts)-2]
			for i := range plMessages {
				if plMessages[i]["id"] == mid {
					plMessages[i]["state"] = "dismissed"
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockPeerlink.Close()

	doOwner := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		req.Host = "127.0.0.1:7901"
		req.Header.Set("X-Crewbell-Key", ownerKey)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// 1. Disabled by default: SyncPeerlinkMirror does nothing.
	if err := srv.SyncPeerlinkMirror(context.Background()); err != nil {
		t.Fatalf("disabled sync failed: %v", err)
	}
	if list, _ := st.ListInbox("open"); len(list) != 0 {
		t.Fatalf("expected 0 items while mirror disabled, got %d", len(list))
	}

	// 2. SSRF guard on PUT /v1/settings rejects non-loopback peerlink_mirror_url.
	if rr := doOwner("PUT", "/v1/settings", `{"peerlink_mirror_url":"https://evil.example.com:7899"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-loopback mirror URL, got %d %s", rr.Code, rr.Body.String())
	}

	// Enable mirror via PUT /v1/settings and verify token is never returned in GET /v1/settings.
	cfgBody, _ := json.Marshal(map[string]any{
		"peerlink_mirror_enabled": true,
		"peerlink_mirror_url":     mockPeerlink.URL,
		"peerlink_mirror_token":   mirrorTok,
	})
	if rr := doOwner("PUT", "/v1/settings", string(cfgBody)); rr.Code != http.StatusOK {
		t.Fatalf("enable mirror failed: %d %s", rr.Code, rr.Body.String())
	} else if strings.Contains(rr.Body.String(), mirrorTok) {
		t.Fatalf("settings response leaked peerlink_mirror_token: %s", rr.Body.String())
	}

	// 3. First sync mirrors Convene question (m9001), Lead-Belly task (t901), and Chaplin-Files FYI (m9002),
	//    skipping moved agent Tampa Bay (m9003) and peerlink approval (s99).
	if err := srv.SyncPeerlinkMirror(context.Background()); err != nil {
		t.Fatalf("sync 1 failed: %v", err)
	}
	rrInb := doOwner("GET", "/v1/inbox?status=open", "")
	if rrInb.Code != http.StatusOK {
		t.Fatalf("list inbox failed: %d", rrInb.Code)
	}
	var inbResp struct {
		Items []struct {
			ID          string   `json:"id"`
			Kind        string   `json:"kind"`
			AgentName   string   `json:"agent_name"`
			ViaPeerlink bool     `json:"via_peerlink"`
			Title       string   `json:"title"`
			Options     []string `json:"options"`
			Default     string   `json:"default_value"`
		} `json:"items"`
	}
	_ = json.Unmarshal(rrInb.Body.Bytes(), &inbResp)
	if len(inbResp.Items) != 3 {
		t.Fatalf("expected 3 mirrored items (question, task, fyi), got %d: %+v", len(inbResp.Items), inbResp.Items)
	}
	byKind := map[string]string{}
	for _, it := range inbResp.Items {
		if !it.ViaPeerlink {
			t.Fatalf("mirrored item %s missing via_peerlink=true", it.ID)
		}
		if it.AgentName == "Tampa Bay" {
			t.Fatalf("moved agent Tampa Bay should not be mirrored")
		}
		byKind[it.Kind] = it.ID
		if it.Kind == "question" && (len(it.Options) != 2 || it.Default != "Hold") {
			t.Fatalf("question missing options/default: %+v", it)
		}
	}

	// Verify linked user messages exist with "(via peerlink)" sender so phone app (crewcore.js) displays them.
	msgs, _ := st.ListRecentMessages("", 20)
	if len(msgs) != 3 || !strings.Contains(msgs[0].FromName, "(via peerlink)") {
		t.Fatalf("expected 3 mirrored user messages with '(via peerlink)', got %+v", msgs)
	}

	// 4. Second sync produces zero duplicates.
	if err := srv.SyncPeerlinkMirror(context.Background()); err != nil {
		t.Fatalf("sync 2 failed: %v", err)
	}
	if list, _ := st.ListInbox("open"); len(list) != 3 {
		t.Fatalf("expected still 3 open items after second sync, got %d", len(list))
	}

	// 5. Asking on a mirrored item forwards via POST /api/client/send and keeps the peerlink question OPEN.
	if rr := doOwner("POST", "/v1/inbox/"+byKind["question"]+"/ask", `{"text":"clarify?"}`); rr.Code != http.StatusCreated {
		t.Fatalf("expected 201 for ask on mirrored item, got %d %s", rr.Code, rr.Body.String())
	}
	if len(plInboxItems) != 4 {
		t.Fatalf("ask must NOT close the question in peerlink; expected 4 items still open, got %d", len(plInboxItems))
	}

	// 5b. The way back: when the peerlink agent replies to the Ask (reply_to: m9901),
	// SyncPeerlinkMirror attaches the reply directly into that card's thread without creating a duplicate FYI card.
	plMu.Lock()
	plMessages = append(plMessages, map[string]any{
		"id": "m9902", "ts": now + 5, "from_name": "Convene", "from_space": "cave",
		"text": "Staging only, zero prod changes.", "reply_to": "m9901",
		"options": []string{}, "kind": "info", "needs_answer": false, "state": "unread",
	})
	plMu.Unlock()
	if err := srv.SyncPeerlinkMirror(context.Background()); err != nil {
		t.Fatalf("sync after peerlink reply failed: %v", err)
	}
	if list, _ := st.ListInbox("open"); len(list) != 3 {
		t.Fatalf("peerlink reply to Ask must attach to thread, not create a 4th FYI card; got %d open", len(list))
	}
	rrInboxCheck := doOwner("GET", "/v1/inbox?status=open", "")
	var inboxAfterReply struct {
		Items []struct {
			ID     string `json:"id"`
			Thread []struct {
				FromName string `json:"from_name"`
				Text     string `json:"text"`
			} `json:"thread"`
		} `json:"items"`
	}
	_ = json.Unmarshal(rrInboxCheck.Body.Bytes(), &inboxAfterReply)
	foundThreadReply := false
	for _, item := range inboxAfterReply.Items {
		if item.ID == byKind["question"] {
			for _, tm := range item.Thread {
				if tm.FromName == "Convene" && tm.Text == "Staging only, zero prod changes." {
					foundThreadReply = true
				}
			}
		}
	}
	if !foundThreadReply {
		t.Fatalf("expected peerlink agent reply in card %s thread; got %+v", byKind["question"], inboxAfterReply.Items)
	}

	// 5c. Mirrored item whose agent has SINCE been released onto Crewbell (like Lead-Belly a34 on i916):
	// Ask must deliver directly to the Crewbell agent and wake it, NOT forward to peerlink.
	lbAg, _ := st.CreateAgent(context.Background(), store.Agent{CanonicalName: "Lead-Belly", Space: "cave", Status: "offline"})
	if rr := doOwner("POST", "/v1/inbox/"+byKind["task"]+"/ask", `{"text":"status on draft?"}`); rr.Code != http.StatusCreated {
		t.Fatalf("ask on migrated agent mirrored item failed: %d %s", rr.Code, rr.Body.String())
	}
	// OnDeliver runs asynchronously in broker.Send; poll briefly for the Crewbell wake launch.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if len(rec.Launched) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(rec.Launched) != 1 || rec.Launched[0].AgentID != lbAg.ID {
		t.Fatalf("expected Ask on migrated Lead-Belly card to wake Crewbell agent %s, got launches=%+v", lbAg.ID, rec.Launched)
	}

	// Answering the dummy question in Crewbell (with an optional note) forwards to peerlink and NEVER wakes the held Crewbell agent.
	if rr := doOwner("POST", "/v1/inbox/"+byKind["question"]+"/resolve", `{"resolution":"Deploy it","note":"staging only"}`); rr.Code != http.StatusOK {
		t.Fatalf("resolve mirrored question failed: %d %s", rr.Code, rr.Body.String())
	}
	if len(rec.Launched) != 1 {
		t.Fatalf("resolving mirrored question for held Convene must never wake a held Crewbell agent; got %d launches", len(rec.Launched))
	}
	// Dismissing the mirrored FYI forwards to /api/client/messages/m9002/dismiss.
	if rr := doOwner("POST", "/v1/inbox/"+byKind["fyi"]+"/resolve", `{"resolution":"Dismiss"}`); rr.Code != http.StatusOK {
		t.Fatalf("dismiss mirrored fyi failed: %d %s", rr.Code, rr.Body.String())
	}

	plMu.Lock()
	gotCalls := len(plCalls)
	plMu.Unlock()
	if gotCalls != 3 {
		t.Fatalf("expected 3 forwarded calls to peerlink (ask send + question reply + fyi dismiss), got %d: %+v", gotCalls, plCalls)
	}

	// 6. First-answer-wins: requires two consecutive misses before closing, so a transient empty poll never mass-closes.
	plMu.Lock()
	plInboxItems = nil
	plMu.Unlock()
	if err := srv.SyncPeerlinkMirror(context.Background()); err != nil {
		t.Fatalf("sync 3 (1st miss) failed: %v", err)
	}
	if list, _ := st.ListInbox("open"); len(list) != 1 {
		t.Fatalf("expected task still open after 1st miss, got %d", len(list))
	}
	if err := srv.SyncPeerlinkMirror(context.Background()); err != nil {
		t.Fatalf("sync 4 (2nd miss) failed: %v", err)
	}
	if list, _ := st.ListInbox("open"); len(list) != 0 {
		t.Fatalf("expected 0 open items after 2nd consecutive miss, got %d", len(list))
	}
	closedTask, _ := st.GetInboxItem(byKind["task"])
	if closedTask.Status != "resolved" || closedTask.Resolution != "resolved in peerlink" {
		t.Fatalf("expected task closed as 'resolved in peerlink', got %+v", closedTask)
	}
}
