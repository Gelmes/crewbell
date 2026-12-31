package api

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
	"github.com/crewbell/crewbell/internal/webpush"
)

func TestHubIDPersistenceUniquenessAndPushPayloads(t *testing.T) {
	ctx := context.Background()

	// 1. Hub ID persists across restarts on the same DB file, and two new homes get different IDs.
	db1Path := filepath.Join(t.TempDir(), "hub1.db")
	st1a, err := store.Open(db1Path)
	if err != nil {
		t.Fatal(err)
	}
	log1a, _ := events.Open(filepath.Join(t.TempDir(), "ev1a"))
	srv1a := New(st1a, log1a)
	id1a := srv1a.hubID()
	if len(id1a) < 16 {
		t.Fatalf("expected hub_id >= 16 hex chars, got %q", id1a)
	}
	if _, err := hex.DecodeString(id1a); err != nil {
		t.Fatalf("expected valid hex hub_id, got %q: %v", id1a, err)
	}
	_ = log1a.Close()
	_ = st1a.Close()

	// Reopen same DB -> hub_id must be identical.
	st1b, err := store.Open(db1Path)
	if err != nil {
		t.Fatal(err)
	}
	defer st1b.Close()
	log1b, _ := events.Open(filepath.Join(t.TempDir(), "ev1b"))
	defer log1b.Close()
	srv1b := New(st1b, log1b)
	id1b := srv1b.hubID()
	if id1b != id1a {
		t.Fatalf("hub_id changed across restart: before=%q after=%q", id1a, id1b)
	}

	// Second independent hub -> different hub_id.
	db2Path := filepath.Join(t.TempDir(), "hub2.db")
	st2, err := store.Open(db2Path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	log2, _ := events.Open(filepath.Join(t.TempDir(), "ev2"))
	defer log2.Close()
	srv2 := New(st2, log2)
	id2 := srv2.hubID()
	if len(id2) < 16 || id2 == id1b {
		t.Fatalf("expected distinct >=16-char hub_id for second hub, got id1=%q id2=%q", id1b, id2)
	}

	// 2. POST /v1/client/register and GET /v1/client/me both return hub_id.
	registerAndCheckMe := func(srv *Server, wantHubID string) string {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/register", bytes.NewBufferString(`{"name":"Phone"}`))
		req.Header.Set("X-Crewbell-Key", srv.HubKey())
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusCreated {
			t.Fatalf("register failed: %d %s", rr.Code, rr.Body.String())
		}
		var regResp struct {
			Token string `json:"token"`
			HubID string `json:"hub_id"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &regResp)
		if regResp.HubID != wantHubID {
			t.Fatalf("register hub_id=%q, want %q", regResp.HubID, wantHubID)
		}

		meReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/me", nil)
		meReq.Header.Set("Authorization", "Bearer "+regResp.Token)
		meRR := httptest.NewRecorder()
		srv.ServeHTTP(meRR, meReq)
		if meRR.Code != http.StatusOK {
			t.Fatalf("me failed: %d %s", meRR.Code, meRR.Body.String())
		}
		var meResp struct {
			HubID string `json:"hub_id"`
		}
		_ = json.Unmarshal(meRR.Body.Bytes(), &meResp)
		if meResp.HubID != wantHubID {
			t.Fatalf("me hub_id=%q, want %q", meResp.HubID, wantHubID)
		}
		return regResp.Token
	}

	tok1 := registerAndCheckMe(srv1b, id1b)
	tok2 := registerAndCheckMe(srv2, id2)

	// 3. Open and close Web Push payloads & Topics include hub_id and differ between two hubs with the same item ID (i1).
	type capturedPush struct {
		Topic string
		Body  []byte
	}
	captureHubPush := func(srv *Server, st *store.Store, devTok string) []capturedPush {
		var mu sync.Mutex
		var got []capturedPush
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(r.Body)
			mu.Lock()
			got = append(got, capturedPush{Topic: r.Header.Get("Topic"), Body: buf.Bytes()})
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		}))
		defer ts.Close()

		// Generate VAPID key and attach a test push sender that allows localhost endpoint.
		key, err := webpush.GenerateVAPIDKey("mailto:test@example.invalid")
		if err != nil {
			t.Fatal(err)
		}
		rawKey, _ := json.Marshal(key)
		_ = st.SetConfig(ctx, "vapid_key_json", string(rawKey))
		sender := webpush.NewSender()
		sender.SkipEndpointCheck = true
		srv.pushSender = sender

		// Register subscription for the device.
		uaPriv, _ := ecdh.P256().GenerateKey(rand.Reader)
		authBytes := make([]byte, 16)
		_, _ = rand.Read(authBytes)
		subPayload, _ := json.Marshal(map[string]any{
			"endpoint": ts.URL + "/push",
			"keys": map[string]string{
				"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
				"auth":   base64.RawURLEncoding.EncodeToString(authBytes),
			},
		})
		subReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/push/subscribe", bytes.NewReader(subPayload))
		subReq.Header.Set("Authorization", "Bearer "+devTok)
		subReq.Header.Set("Content-Type", "application/json")
		subRR := httptest.NewRecorder()
		srv.ServeHTTP(subRR, subReq)
		if subRR.Code != http.StatusOK {
			t.Fatalf("push subscribe failed: %d %s", subRR.Code, subRR.Body.String())
		}

		// Create item i1 (open push) and resolve it (close push).
		it, err := st.CreateInboxItem(ctx, store.InboxItem{
			Kind: "question", AgentID: "a1", Space: "work", Title: "Ship?", Body: "Ready?", Options: []string{"Yes", "No"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if it.ID != "i1" {
			t.Fatalf("expected first item id i1, got %q", it.ID)
		}
		// Wait for open push
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := len(got)
			mu.Unlock()
			if n >= 1 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if _, err := st.ResolveInboxItem(ctx, it.ID, "Yes"); err != nil {
			t.Fatal(err)
		}
		deadline = time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := len(got)
			mu.Unlock()
			if n >= 2 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(got) < 2 {
			t.Fatalf("expected 2 pushes (open + close), got %d", len(got))
		}
		return got
	}

	p1 := captureHubPush(srv1b, st1b, tok1)
	p2 := captureHubPush(srv2, st2, tok2)

	wantTopic1 := id1b[:12] + "-i1"
	wantTopic2 := id2[:12] + "-i1"
	if p1[0].Topic != wantTopic1 || p1[1].Topic != wantTopic1 {
		t.Fatalf("hub1 open/close topics = (%q, %q), want %q", p1[0].Topic, p1[1].Topic, wantTopic1)
	}
	if p2[0].Topic != wantTopic2 || p2[1].Topic != wantTopic2 {
		t.Fatalf("hub2 open/close topics = (%q, %q), want %q", p2[0].Topic, p2[1].Topic, wantTopic2)
	}
	if p1[0].Topic == p2[0].Topic {
		t.Fatalf("two hubs with same item i1 must have distinct Topics, both got %q", p1[0].Topic)
	}
	if len(wantTopic1) > 32 || len(wantTopic2) > 32 {
		t.Fatalf("Topic exceeded 32 chars: %q / %q", wantTopic1, wantTopic2)
	}
	// Verify open & close payloads include "hub" while keeping "id" and "tag" unchanged, and differ between hubs.
	openItem := store.InboxItem{ID: "i1", Kind: "question", Status: "open", Title: "Ship?", Body: "Ready?"}
	closeItem := store.InboxItem{ID: "i1", Kind: "question", Status: "resolved"}
	op1, oo1, _, ok1 := srv1b.buildInboxPushPayload(openItem)
	cp1, co1, _, cok1 := srv1b.buildInboxPushPayload(closeItem)
	op2, oo2, _, ok2 := srv2.buildInboxPushPayload(openItem)
	cp2, co2, _, cok2 := srv2.buildInboxPushPayload(closeItem)
	if !ok1 || !cok1 || !ok2 || !cok2 {
		t.Fatalf("expected valid open/close payloads for both hubs")
	}
	if op1["hub"] != id1b || cp1["hub"] != id1b || op1["id"] != "i1" || op1["tag"] != "i1" || cp1["tag"] != "i1" {
		t.Fatalf("unexpected hub1 open/close payloads: open=%+v close=%+v", op1, cp1)
	}
	if op2["hub"] != id2 || cp2["hub"] != id2 || op2["id"] != "i1" || op2["tag"] != "i1" || cp2["tag"] != "i1" {
		t.Fatalf("unexpected hub2 open/close payloads: open=%+v close=%+v", op2, cp2)
	}
	if op1["hub"] == op2["hub"] || cp1["hub"] == cp2["hub"] || oo1.Topic == oo2.Topic || co1.Topic == co2.Topic {
		t.Fatalf("expected distinct hub and Topic between hub1 and hub2")
	}

	// Verify long item IDs are capped at 32 chars.
	if longT := pushTopicForItem(id1b, strings.Repeat("9", 30)); len(longT) != 32 {
		t.Fatalf("expected pushTopicForItem capped at 32 chars, got len=%d (%q)", len(longT), longT)
	}
}
