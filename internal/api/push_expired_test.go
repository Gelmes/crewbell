package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
	"github.com/crewbell/crewbell/internal/webpush"
)

func TestExpiredPushSubscriptionMarksDeviceAndCreatesOneInboxCard(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, err := events.Open(filepath.Join(t.TempDir(), "ev"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	// Mock push endpoint that returns 410 Gone.
	goneSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
	}))
	defer goneSrv.Close()

	srv := New(st, log)
	sender := webpush.NewSender()
	sender.SkipEndpointCheck = true
	srv.SetPushSender(sender)

	ctx := context.Background()
	key, err := webpush.GenerateVAPIDKey("mailto:test@example.invalid")
	if err != nil {
		t.Fatal(err)
	}
	keyJSON, _ := json.Marshal(key)
	_ = st.SetConfig(ctx, "vapid_key_json", string(keyJSON))

	// Generate valid client ECDH keys for webpush encryption.
	subKeys, err := webpush.GenerateVAPIDKey("mailto:sub@example.invalid")
	if err != nil {
		t.Fatal(err)
	}
	subJSON, _ := json.Marshal(map[string]any{
		"endpoint": goneSrv.URL + "/push/sub1",
		"keys": map[string]string{
			"p256dh": subKeys.PublicKey,
			"auth":   "AAAAAAAAAAAAAAAAAAAAAA",
		},
	})

	devTok := "cbdev_" + randomHex(16)
	dev, err := st.CreateDevice(ctx, store.Device{
		Name:         "My Phone",
		TokenHash:    hashClientToken(devTok),
		Capabilities: append([]string(nil), defaultClientCapabilities...),
		PushSubJSON:  string(subJSON),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Trigger push dispatch on a permission Inbox item -> hits 410 Gone!
	_, err = st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "permission", Space: "projects", Title: "Approve deploy", Options: []string{"Approve", "Deny"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Poll briefly for async push goroutine to mark device expired and post the Inbox card.
	deadline := time.Now().Add(3 * time.Second)
	var updatedDev store.Device
	for time.Now().Before(deadline) {
		updatedDev, _ = st.GetDevice(dev.ID)
		if updatedDev.PushExpiredAt > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if updatedDev.HasPushSub || updatedDev.PushExpiredAt == 0 {
		t.Fatalf("expected device push_expired_at > 0 and has_push_sub=false, got %+v", updatedDev)
	}

	// Calling ensurePushExpiredInboxCard again must NOT duplicate the open card.
	srv.ensurePushExpiredInboxCard(ctx, dev.ID, dev.Name)
	openItems, _ := st.ListInbox("open")
	expCards := 0
	for _, it := range openItems {
		if it.RefID == pushExpiredRefID(dev.ID) {
			expCards++
			if !strings.Contains(it.Title, "My Phone") {
				t.Fatalf("expected device name in title, got %q", it.Title)
			}
		}
	}
	if expCards != 1 {
		t.Fatalf("expected exactly 1 open push_expired Inbox card, got %d", expCards)
	}

	// GET /v1/devices exposes push_expired_at.
	reqDevs := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/devices", nil)
	reqDevs.Header.Set("X-Crewbell-Key", srv.HubKey())
	rrDevs := httptest.NewRecorder()
	srv.ServeHTTP(rrDevs, reqDevs)
	if !strings.Contains(rrDevs.Body.String(), `"push_expired_at"`) {
		t.Fatalf("GET /v1/devices must expose push_expired_at, got: %s", rrDevs.Body.String())
	}

	// Re-subscribing clears push_expired_at and automatically resolves the open Inbox card!
	reqSub := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/push/subscribe", bytes.NewReader(subJSON))
	reqSub.Header.Set("Authorization", "Bearer "+devTok)
	reqSub.Header.Set("Content-Type", "application/json")
	rrSub := httptest.NewRecorder()
	srv.ServeHTTP(rrSub, reqSub)
	if rrSub.Code != http.StatusOK {
		t.Fatalf("re-subscribe failed: %d %s", rrSub.Code, rrSub.Body.String())
	}
	afterDev, _ := st.GetDevice(dev.ID)
	if !afterDev.HasPushSub || afterDev.PushExpiredAt != 0 {
		t.Fatalf("re-subscribe must clear push_expired_at and restore has_push_sub, got %+v", afterDev)
	}
	openAfter, _ := st.ListInbox("open")
	for _, it := range openAfter {
		if it.RefID == pushExpiredRefID(dev.ID) {
			t.Fatalf("re-subscribe must resolve open push_expired card, still found %+v", it)
		}
	}

	// Late 410 for an older endpoint must NOT wipe the newer subscription or create an expired card!
	pruned, err := st.MarkDevicePushExpired(ctx, dev.ID, goneSrv.URL+"/push/older-sub")
	if err != nil {
		t.Fatal(err)
	}
	if pruned {
		t.Fatalf("late 410 for an older endpoint must NOT prune the newer subscription")
	}
	stillGood, _ := st.GetDevice(dev.ID)
	if !stillGood.HasPushSub || stillGood.PushExpiredAt != 0 {
		t.Fatalf("newer push subscription must remain intact after late 410, got %+v", stillGood)
	}
}
