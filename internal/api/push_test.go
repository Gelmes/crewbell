package api_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
	"github.com/crewbell/crewbell/internal/webpush"
)

func TestWebPushKeyApprovalAlertCloseAndPrune(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	ownerKey := srv.HubKey()

	do := func(method, path, body, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		req.Host = "127.0.0.1:7901"
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if auth == "owner" {
			req.Header.Set("X-Crewbell-Key", ownerKey)
		} else if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// 1. Pair a phone device
	rrCode := do("POST", "/v1/devices/pair-code", `{}`, "owner")
	var codeResp struct{ Code string }
	_ = json.Unmarshal(rrCode.Body.Bytes(), &codeResp)
	rrReg := do("POST", "/v1/client/register", `{"code":"`+codeResp.Code+`","name":"owner-phone"}`, "")
	var regResp struct {
		DeviceID string `json:"device_id"`
		Token    string `json:"token"`
	}
	_ = json.Unmarshal(rrReg.Body.Bytes(), &regResp)

	// 2. Device uploads its VAPID key -> 202 pending approval in Inbox
	vk, err := webpush.GenerateVAPIDKey("mailto:owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	vkBody, _ := json.Marshal(vk)
	rrKey := do("POST", "/v1/client/push/key", string(vkBody), regResp.Token)
	if rrKey.Code != http.StatusAccepted {
		t.Fatalf("expected 202 pending for device VAPID key upload, got %d %s", rrKey.Code, rrKey.Body.String())
	}
	var keyResp struct {
		Status  string `json:"status"`
		InboxID string `json:"inbox_id"`
	}
	_ = json.Unmarshal(rrKey.Body.Bytes(), &keyResp)
	if keyResp.Status != "pending" || keyResp.InboxID == "" {
		t.Fatalf("unexpected pending response: %+v", keyResp)
	}

	// B5: phone must NOT see push_key_approval in /v1/client/inbox and gets 403 resolving it.
	rrCliInbox := do("GET", "/v1/client/inbox", "", regResp.Token)
	if bytes.Contains(rrCliInbox.Body.Bytes(), []byte(keyResp.InboxID)) {
		t.Fatalf("B5: owner-only push_key_approval leaked to /v1/client/inbox: %s", rrCliInbox.Body.String())
	}
	if rrSelfRes := do("POST", "/v1/client/inbox/"+keyResp.InboxID+"/resolve", `{"resolution":"Approve"}`, regResp.Token); rrSelfRes.Code != http.StatusForbidden {
		t.Fatalf("B5: expected 403 when phone resolves push_key_approval, got %d %s", rrSelfRes.Code, rrSelfRes.Body.String())
	}

	// B4: SSRF push endpoint rejected at subscribe time.
	if rrSSRF := do("POST", "/v1/client/push/subscribe", `{"endpoint":"http://127.0.0.1:7920/push","keys":{"p256dh":"x","auth":"y"}}`, regResp.Token); rrSSRF.Code != http.StatusBadRequest {
		t.Fatalf("B4: expected 400 rejecting localhost SSRF push endpoint, got %d %s", rrSSRF.Code, rrSSRF.Body.String())
	}

	// N5: proxied request carrying X-Crewbell-Key must not authenticate as owner on /v1/client/*.
	proxiedOwnerReq := httptest.NewRequest(http.MethodGet, "https://hub.tail0000.ts.net:7902/v1/client/me", nil)
	proxiedOwnerReq.Host = "hub.tail0000.ts.net:7902"
	proxiedOwnerReq.Header.Set("X-Crewbell-Key", ownerKey)
	proxiedOwnerReq.Header.Set("X-Forwarded-For", "100.64.0.5")
	rrProxiedOwner := httptest.NewRecorder()
	srv.ServeHTTP(rrProxiedOwner, proxiedOwnerReq)
	if rrProxiedOwner.Code != http.StatusUnauthorized {
		t.Fatalf("N5: expected 401 for owner key on proxied /v1/client/me, got %d %s", rrProxiedOwner.Code, rrProxiedOwner.Body.String())
	}

	// Owner approves the pending key in Inbox -> active key matches vk.PublicKey
	rrApp := do("POST", "/v1/inbox/"+keyResp.InboxID+"/resolve", `{"resolution":"Approve"}`, "owner")
	if rrApp.Code != http.StatusOK {
		t.Fatalf("approve push key failed: %d %s", rrApp.Code, rrApp.Body.String())
	}
	rrGetKey := do("GET", "/v1/client/push/key", "", regResp.Token)
	if rrGetKey.Code != http.StatusOK || !bytes.Contains(rrGetKey.Body.Bytes(), []byte(vk.PublicKey)) {
		t.Fatalf("expected active key %q, got %d %s", vk.PublicKey, rrGetKey.Code, rrGetKey.Body.String())
	}

	// 3. Register a push subscription pointing to a mock push service (enable test-only SkipEndpointCheck)
	testSender := webpush.NewSender()
	testSender.SkipEndpointCheck = true
	srv.SetPushSender(testSender)
	var pushCount atomic.Int32
	var pushStatus atomic.Int32
	pushStatus.Store(http.StatusCreated)
	mockPush := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pushCount.Add(1)
		w.WriteHeader(int(pushStatus.Load()))
	}))
	defer mockPush.Close()

	uaPriv, _ := ecdh.P256().GenerateKey(rand.Reader)
	authSec := make([]byte, 16)
	_, _ = rand.Read(authSec)
	subJSON, _ := json.Marshal(map[string]any{
		"endpoint": mockPush.URL + "/push/dev1",
		"keys": map[string]string{
			"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			"auth":   base64.RawURLEncoding.EncodeToString(authSec),
		},
	})
	if rr := do("POST", "/v1/client/push/subscribe", string(subJSON), regResp.Token); rr.Code != http.StatusOK {
		t.Fatalf("subscribe failed: %d %s", rr.Code, rr.Body.String())
	}

	// 4. Opening an Inbox question triggers an alert push (count -> 1)
	it, err := st.CreateInboxItem(context.Background(), store.InboxItem{
		Kind:    "question",
		Space:   "cave",
		Title:   "Deploy batch 1?",
		Options: []string{"Yes", "Hold"},
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForCount := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if pushCount.Load() >= want {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for push count %d (got %d)", want, pushCount.Load())
	}
	waitForCount(1)

	// 5. Resolving the Inbox item sends a close push (count -> 2)
	if rr := do("POST", "/v1/inbox/"+it.ID+"/resolve", `{"resolution":"Yes"}`, "owner"); rr.Code != http.StatusOK {
		t.Fatalf("resolve failed: %d %s", rr.Code, rr.Body.String())
	}
	waitForCount(2)

	// 6. Push service returning 410 Gone prunes the dead subscription from the device
	// Plain FYI messages to the owner also trigger a normal Web Push alert (and close on dismiss).
	fyiItem, err := st.CreateInboxItem(context.Background(), store.InboxItem{
		Kind:  "fyi",
		Space: "cave",
		Title: "Build finished",
		Body:  "All checks passed.",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForCount(3)
	if _, err := st.ResolveInboxItem(context.Background(), fyiItem.ID, "Dismissed"); err != nil {
		t.Fatal(err)
	}
	waitForCount(4)

	// 4. Simulate 410 Gone from push service -> subscription is automatically pruned.
	pushStatus.Store(http.StatusGone)
	_, _ = st.CreateInboxItem(context.Background(), store.InboxItem{
		Kind:  "permission",
		Space: "cave",
		Title: "Run git status?",
	})
	waitForCount(5)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		dev, _ := st.GetDevice(regResp.DeviceID)
		if !dev.HasPushSub {
			return // pruned!
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected 410 Gone to prune device push subscription")
}
