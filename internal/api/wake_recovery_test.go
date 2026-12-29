package api_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
	"github.com/crewbell/crewbell/internal/webpush"
)

type fakeControllerBackend struct {
	mu           sync.Mutex
	launched     []launcher.Spec
	ready        bool
	state        string
	screen       string
	sentTexts    []string
	keysCalled   int
	sendAttempts int
}

func (f *fakeControllerBackend) Name() string    { return "fake-herdr" }
func (f *fakeControllerBackend) Available() bool { return true }

func (f *fakeControllerBackend) Launch(_ context.Context, sp launcher.Spec) (launcher.Handle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.launched = append(f.launched, sp)
	return launcher.Handle{Backend: "fake-herdr", TerminalRef: "t4m"}, nil
}

func (f *fakeControllerBackend) Send(ctx context.Context, terminalRef, text string) error {
	f.mu.Lock()
	f.sendAttempts++
	ready := f.ready
	f.mu.Unlock()
	if !ready {
		<-ctx.Done()
		return fmt.Errorf("terminal %s not ready before timeout: %w", terminalRef, ctx.Err())
	}
	f.mu.Lock()
	f.sentTexts = append(f.sentTexts, text)
	f.mu.Unlock()
	return nil
}

func (f *fakeControllerBackend) Read(_ context.Context, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.screen, nil
}

func (f *fakeControllerBackend) Keys(_ context.Context, _ string, _ ...string) error {
	f.mu.Lock()
	f.keysCalled++
	f.mu.Unlock()
	return nil
}

func (f *fakeControllerBackend) Stop(_ context.Context, _ string) error { return nil }

func (f *fakeControllerBackend) Inspect(_ context.Context, _ string) (launcher.TerminalInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.state
	if st == "" {
		st = "live"
	}
	status := "starting"
	if f.ready {
		status = "idle"
	}
	return launcher.TerminalInfo{State: st, Status: status, PID: 1234}, nil
}

func (f *fakeControllerBackend) setReady(v bool) {
	f.mu.Lock()
	f.ready = v
	f.mu.Unlock()
}

func (f *fakeControllerBackend) sentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sentTexts)
}

func makeFakePushSub(endpoint string) string {
	priv, _ := ecdh.P256().GenerateKey(rand.Reader)
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	b, _ := json.Marshal(map[string]any{
		"endpoint": endpoint,
		"keys": map[string]string{
			"p256dh": base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
			"auth":   base64.RawURLEncoding.EncodeToString(auth),
		},
	})
	return string(b)
}

func TestStuckStartAlertsInboxAndPushAndDeliversOnce(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(40*time.Millisecond, 15*time.Millisecond)
	ownerKey := srv.HubKey()

	// Configure a mock Web Push receiver and a paired phone with inbox:read.
	var pushCount atomic.Int32
	pushSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pushCount.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSrv.Close()
	testSender := webpush.NewSender()
	testSender.SkipEndpointCheck = true
	srv.SetPushSender(testSender)
	vk, err := webpush.GenerateVAPIDKey("mailto:test@crewbell.local")
	if err != nil {
		t.Fatal(err)
	}
	vkRaw, _ := json.Marshal(vk)
	if err := st.SetConfig(context.Background(), "vapid_key_json", string(vkRaw)); err != nil {
		t.Fatal(err)
	}
	_, err = st.CreateDevice(context.Background(), store.Device{
		ID:           "dev_phone",
		Name:         "Owner Phone",
		TokenHash:    "hash1",
		Capabilities: []string{"inbox:read"},
		PushSubJSON:  makeFakePushSub(pushSrv.URL + "/push"),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctrl := &fakeControllerBackend{
		ready:  false,
		screen: "\x1b[33mWARNING: Claude Code running in Bypass Permissions mode\x1b[0m\n> 1. No, exit\n  2. Yes, I accept\n",
	}
	srv.SetLauncher(ctrl, "http://127.0.0.1:7901")

	ag, err := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName:  "Insta-Graham",
		Space:          "projects",
		CLIKind:        "claude",
		RunStyle:       "scheduled",
		PermissionMode: "full_auto",
		Status:         "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}
	sc, err := st.CreateSchedule(context.Background(), store.Schedule{
		Name:           "Daily 08:15 Reel",
		Space:          "projects",
		TargetAgentID:  ag.ID,
		TargetName:     ag.CanonicalName,
		Kind:           "cron",
		CronExpr:       "15 8 * * *",
		Prompt:         "Post today's 08:15 reel.",
		StartIfOffline: true,
		Enabled:        true,
		ApprovalStatus: "approved",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Trigger the schedule.
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/schedules/"+sc.ID+"/run", bytes.NewBufferString(`{}`))
	req.Host = "127.0.0.1:7901"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", ownerKey)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("run schedule failed: %d %s", rr.Code, rr.Body.String())
	}

	// Wait for wake timeout -> stuck state, Inbox card, push, and wake_failed schedule status.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		gotSc, _ := st.GetSchedule(sc.ID)
		if gotSc.LastStatus == "wake_failed" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	gotSc, err := st.GetSchedule(sc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotSc.LastStatus != "wake_failed" {
		t.Fatalf("expected schedule last_status=wake_failed (not fired), got %q (note=%q)", gotSc.LastStatus, gotSc.LastNote)
	}
	gotAg, _ := st.GetAgent(ag.ID)
	if gotAg.Status != "stuck" {
		t.Fatalf("expected agent status=stuck (not online), got %q", gotAg.Status)
	}
	if ctrl.keysCalled != 0 {
		t.Fatalf("Crewbell must NEVER send keys / accept Bypass Permissions warning, got keysCalled=%d", ctrl.keysCalled)
	}
	if ctrl.sentCount() != 0 {
		t.Fatalf("expected 0 messages typed while stuck, got %d", ctrl.sentCount())
	}

	openInbox, err := st.ListInbox("open")
	if err != nil {
		t.Fatal(err)
	}
	var stuckCard *store.InboxItem
	for i := range openInbox {
		if openInbox[i].RefID == "stuck:"+ag.ID {
			stuckCard = &openInbox[i]
			break
		}
	}
	if stuckCard == nil {
		t.Fatalf("expected open stuck-start Inbox card for %s, got %+v", ag.ID, openInbox)
	}
	if !strings.Contains(stuckCard.Title, "Insta-Graham") {
		t.Fatalf("expected Inbox card title to name agent, got %q", stuckCard.Title)
	}
	if !strings.Contains(stuckCard.Body, "Bypass Permissions mode") || !strings.Contains(stuckCard.Body, "No, exit") {
		t.Fatalf("expected Inbox card body to show terminal screen text, got %q", stuckCard.Body)
	}
	if strings.Contains(stuckCard.Body, "\x1b[") {
		t.Fatalf("expected ANSI escape codes stripped from screen snippet, got %q", stuckCard.Body)
	}

	// Verify Web Push was sent for the stuck-start Inbox card.
	pushDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(pushDeadline) && pushCount.Load() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if pushCount.Load() == 0 {
		t.Fatalf("expected Web Push alert to be sent for stuck start")
	}

	// Now the owner accepts the warning himself -> terminal becomes ready (idle).
	ctrl.setReady(true)

	recDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(recDeadline) {
		if ctrl.sentCount() >= 1 {
			gotAg2, _ := st.GetAgent(ag.ID)
			gotSc2, _ := st.GetSchedule(sc.ID)
			if gotAg2.Status == "online" && gotSc2.LastStatus == "fired" {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Wait several extra recovery poll intervals to verify single-delivery (once and only once).
	time.Sleep(120 * time.Millisecond)
	if ctrl.sentCount() != 1 {
		t.Fatalf("expected waiting message to be delivered ONCE and only once, got %d deliveries", ctrl.sentCount())
	}
	if !strings.Contains(ctrl.sentTexts[0], "Post today's 08:15 reel.") {
		t.Fatalf("unexpected delivered text: %q", ctrl.sentTexts[0])
	}
	gotAg2, _ := st.GetAgent(ag.ID)
	if gotAg2.Status != "online" {
		t.Fatalf("expected agent status back to online after recovery, got %q", gotAg2.Status)
	}
	gotSc2, _ := st.GetSchedule(sc.ID)
	if gotSc2.LastStatus != "fired" {
		t.Fatalf("expected schedule last_status=fired after recovery delivery, got %q", gotSc2.LastStatus)
	}
	openAfter, _ := st.ListInbox("open")
	for _, it := range openAfter {
		if it.RefID == "stuck:"+ag.ID {
			t.Fatalf("expected stuck-start Inbox card to auto-resolve on recovery")
		}
	}
}

func TestFullAutoPatchReturnsWarningNote(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	ownerKey := srv.HubKey()

	ag, err := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Insta-Graham",
		Space:         "projects",
		CLIKind:       "claude",
		Status:        "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPatch, "http://127.0.0.1:7901/v1/agents/"+ag.ID, bytes.NewBufferString(`{"permission_mode":"full_auto"}`))
	req.Host = "127.0.0.1:7901"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", ownerKey)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("patch failed: %d %s", rr.Code, rr.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	note, _ := resp["note"].(string)
	if !strings.Contains(note, "Bypass Permissions") {
		t.Fatalf("expected full_auto patch response note to warn about Bypass Permissions screen, got %q", note)
	}
}
