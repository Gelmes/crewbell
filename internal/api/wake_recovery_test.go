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
	mu            sync.Mutex
	launched      []launcher.Spec
	ready         bool
	termStatus    string // optional override: "starting", "working", "blocked", "idle", "done"
	state         string // "live" (default) or "exited"
	screen        string
	sentTexts     []string
	keysCalled    int
	sendAttempts  int
	uncertainSend bool // if true, Send returns ErrSendUncertain after recording an attempt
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
	uncertain := f.uncertainSend
	f.mu.Unlock()
	if uncertain {
		f.mu.Lock()
		f.sentTexts = append(f.sentTexts, text)
		f.mu.Unlock()
		return fmt.Errorf("%w: process exited after paste", launcher.ErrSendUncertain)
	}
	if !ready {
		<-ctx.Done()
		return fmt.Errorf("%w: terminal %s not ready before timeout: %w", launcher.ErrTerminalNotReady, terminalRef, ctx.Err())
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
	status := f.termStatus
	if status == "" {
		if f.ready {
			status = "idle"
		} else {
			status = "starting"
		}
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

func TestBusyAgentNotTreatedAsStuck(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(40*time.Millisecond, 15*time.Millisecond)
	ownerKey := srv.HubKey()

	ctrl := &fakeControllerBackend{
		ready:      false,
		termStatus: "working",
		screen:     "Running long build step...",
	}
	srv.SetLauncher(ctrl, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Worker-Bee",
		Space:         "projects",
		CLIKind:       "claude",
		RunStyle:      "workday",
		Status:        "sleeping",
	})
	// Start the agent first.
	if _, err := srv.StartAgent(context.Background(), ag.ID, false, true); err != nil {
		t.Fatal(err)
	}

	sc, _ := st.CreateSchedule(context.Background(), store.Schedule{
		Name: "Check-in", Space: "projects", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "0 * * * *", Prompt: "Status?",
		StartIfOffline: false, Enabled: true, ApprovalStatus: "approved",
	})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/schedules/"+sc.ID+"/run", bytes.NewBufferString(`{}`))
	req.Host = "127.0.0.1:7901"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", ownerKey)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("run schedule failed: %d %s", rr.Code, rr.Body.String())
	}

	time.Sleep(120 * time.Millisecond)
	gotAg, _ := st.GetAgent(ag.ID)
	if gotAg.Status != "online" {
		t.Fatalf("busy agent must stay online (not stuck), got %q", gotAg.Status)
	}
	gotSc, _ := st.GetSchedule(sc.ID)
	if gotSc.LastStatus != "queued" {
		t.Fatalf("expected schedule last_status=queued for busy agent, got %q (note=%q)", gotSc.LastStatus, gotSc.LastNote)
	}
	inbox, _ := st.ListInbox("open")
	for _, it := range inbox {
		if strings.HasPrefix(it.RefID, "stuck:") {
			t.Fatalf("busy agent must NOT create a stuck-start Inbox card: %+v", it)
		}
	}
}

func TestNeverLaunchSecondCopyWhileTerminalAlive(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(40*time.Millisecond, 15*time.Millisecond)
	ownerKey := srv.HubKey()

	ctrl := &fakeControllerBackend{ready: false, termStatus: "starting", state: "live", screen: "Bypass Permissions"}
	srv.SetLauncher(ctrl, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Insta-Graham", Space: "projects", CLIKind: "claude",
		RunStyle: "scheduled", Status: "sleeping",
	})
	sc, _ := st.CreateSchedule(context.Background(), store.Schedule{
		Name: "Daily Reel", Space: "projects", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "15 8 * * *", Prompt: "Post reel",
		StartIfOffline: true, Enabled: true, ApprovalStatus: "approved",
	})

	runOnce := func() {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/schedules/"+sc.ID+"/run", bytes.NewBufferString(`{}`))
		req.Host = "127.0.0.1:7901"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Crewbell-Key", ownerKey)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
	}
	// Fire schedule twice while agent is stuck on a live terminal.
	runOnce()
	time.Sleep(100 * time.Millisecond)
	runOnce()
	time.Sleep(100 * time.Millisecond)

	// Also call StartAgent directly while stuck.
	res, err := srv.StartAgent(context.Background(), ag.ID, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if res["status"] != "already_online" {
		t.Fatalf("expected already_online while stuck terminal is live, got %+v", res)
	}
	ctrl.mu.Lock()
	launches := len(ctrl.launched)
	ctrl.mu.Unlock()
	if launches != 1 {
		t.Fatalf("must NEVER launch a second copy while terminal is alive, got %d launches", launches)
	}

	// Once the terminal exits, relaunching IS allowed.
	ctrl.mu.Lock()
	ctrl.state = "exited"
	ctrl.mu.Unlock()
	if _, err := srv.StartAgent(context.Background(), ag.ID, false, true); err != nil {
		t.Fatal(err)
	}
	ctrl.mu.Lock()
	launchesAfter := len(ctrl.launched)
	ctrl.mu.Unlock()
	if launchesAfter != 2 {
		t.Fatalf("expected relaunch after terminal exited, got %d launches", launchesAfter)
	}
}

func TestDeliveredTransportSendsShortNudgeNotFullText(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(40*time.Millisecond, 15*time.Millisecond)
	ownerKey := srv.HubKey()

	ctrl := &fakeControllerBackend{ready: false, screen: "Bypass Permissions"}
	srv.SetLauncher(ctrl, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Insta-Graham", Space: "projects", CLIKind: "claude",
		RunStyle: "scheduled", Status: "sleeping",
	})
	sc, _ := st.CreateSchedule(context.Background(), store.Schedule{
		Name: "Daily Reel", Space: "projects", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "15 8 * * *", Prompt: "UNIQUE_REEL_PAYLOAD_XYZ",
		StartIfOffline: true, Enabled: true, ApprovalStatus: "approved",
	})

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/schedules/"+sc.ID+"/run", bytes.NewBufferString(`{}`))
	req.Host = "127.0.0.1:7901"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", ownerKey)
	srv.ServeHTTP(httptest.NewRecorder(), req)

	// Wait until stuck.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if a, _ := st.GetAgent(ag.ID); a.Status == "stuck" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Simulate SessionStart hook marking the delivery as delivered_transport before terminal goes idle.
	_, err = st.DB().Exec(`UPDATE deliveries SET state='delivered_transport' WHERE target_agent_id=?`, ag.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctrl.setReady(true)

	recDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(recDeadline) && ctrl.sentCount() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)
	if ctrl.sentCount() != 1 {
		t.Fatalf("expected 1 nudge send, got %d", ctrl.sentCount())
	}
	if strings.Contains(ctrl.sentTexts[0], "UNIQUE_REEL_PAYLOAD_XYZ") {
		t.Fatalf("must NOT re-type full message body when already delivered_transport, got %q", ctrl.sentTexts[0])
	}
	if !strings.Contains(ctrl.sentTexts[0], "Please handle cb:") {
		t.Fatalf("expected short nudge referencing cb: ID, got %q", ctrl.sentTexts[0])
	}
}

func TestUncertainSendDoesNotRetryAndAlertsOwner(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(40*time.Millisecond, 15*time.Millisecond)
	ownerKey := srv.HubKey()

	ctrl := &fakeControllerBackend{ready: true, uncertainSend: true}
	srv.SetLauncher(ctrl, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Insta-Graham", Space: "projects", CLIKind: "claude",
		RunStyle: "scheduled", Status: "sleeping",
	})
	sc, _ := st.CreateSchedule(context.Background(), store.Schedule{
		Name: "Daily Reel", Space: "projects", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "15 8 * * *", Prompt: "Post reel",
		StartIfOffline: true, Enabled: true, ApprovalStatus: "approved",
	})

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/schedules/"+sc.ID+"/run", bytes.NewBufferString(`{}`))
	req.Host = "127.0.0.1:7901"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", ownerKey)
	srv.ServeHTTP(httptest.NewRecorder(), req)

	time.Sleep(150 * time.Millisecond)
	ctrl.mu.Lock()
	attempts := ctrl.sendAttempts
	ctrl.mu.Unlock()
	if attempts != 1 {
		t.Fatalf("uncertain send must NEVER be retried automatically, got %d attempts", attempts)
	}
	gotSc, _ := st.GetSchedule(sc.ID)
	if gotSc.LastStatus != "send_uncertain" {
		t.Fatalf("expected schedule last_status=send_uncertain, got %q", gotSc.LastStatus)
	}
	openInbox, _ := st.ListInbox("open")
	found := false
	for _, it := range openInbox {
		if strings.HasPrefix(it.RefID, "uncertain:") && strings.Contains(it.Body, "NOT retry automatically") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected Send uncertain Inbox card, got %+v", openInbox)
	}
}

func TestScreenRedactionAndSpoofProtectionAndStartupReconcile(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(40*time.Millisecond, 15*time.Millisecond)
	ownerKey := srv.HubKey()

	ctrl := &fakeControllerBackend{
		ready: false,
		screen: strings.Join([]string{
			"ANTHROPIC_API_KEY=sk-ant-api03-SUPERSECRETKEY123456",
			"Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTYifQ.sig1234567890",
			"github_token: ghp_1234567890abcdef1234567890abcdef",
			"WARNING: Claude Code running in Bypass Permissions mode",
		}, "\n"),
	}
	srv.SetLauncher(ctrl, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Insta-Graham", Space: "projects", CLIKind: "claude",
		RunStyle: "workday", Status: "sleeping",
	})
	sc, _ := st.CreateSchedule(context.Background(), store.Schedule{
		ID: "c41", Name: "Daily Reel", Space: "projects", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "15 8 * * *", Prompt: "Post reel",
		LastStatus: "fired", Enabled: true, ApprovalStatus: "approved",
	})

	// Send a message as owner (NOT scheduler) containing "[Schedule c41]" — must NOT alter c41's status!
	msgReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/messages",
		bytes.NewBufferString(`{"to_kind":"agent","to_ref":"`+ag.ID+`","text":"[Schedule c41] spoof attempt","wake":true}`))
	msgReq.Host = "127.0.0.1:7901"
	msgReq.Header.Set("Content-Type", "application/json")
	msgReq.Header.Set("X-Crewbell-Key", ownerKey)
	srv.ServeHTTP(httptest.NewRecorder(), msgReq)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if a, _ := st.GetAgent(ag.ID); a.Status == "stuck" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 1. Schedule c41 must remain "fired" (not spoofed to wake_failed by non-scheduler message).
	gotSc, _ := st.GetSchedule(sc.ID)
	if gotSc.LastStatus != "fired" {
		t.Fatalf("non-scheduler message spoofed schedule c41 status to %q", gotSc.LastStatus)
	}

	// 2. Screen snippet on Inbox card must redact all secrets while keeping the warning text.
	openInbox, _ := st.ListInbox("open")
	var card *store.InboxItem
	for i := range openInbox {
		if openInbox[i].RefID == "stuck:"+ag.ID {
			card = &openInbox[i]
			break
		}
	}
	if card == nil {
		t.Fatalf("expected stuck card")
	}
	for _, secret := range []string{"sk-ant-api03-SUPERSECRETKEY123456", "eyJhbGciOiJIUzI1NiJ9", "ghp_1234567890abcdef"} {
		if strings.Contains(card.Body, secret) {
			t.Fatalf("secret %q leaked into Inbox card body: %s", secret, card.Body)
		}
	}
	if !strings.Contains(card.Body, "[REDACTED]") || !strings.Contains(card.Body, "Bypass Permissions mode") {
		t.Fatalf("expected [REDACTED] and warning text in card body, got: %s", card.Body)
	}

	// 3. Startup reconciliation turns leftover "waking" schedules into "interrupted".
	_, _ = st.UpdateSchedule(context.Background(), sc.ID, func(s *store.Schedule) { s.LastStatus = "waking" })
	_ = api.New(st, log)
	reconciled, _ := st.GetSchedule(sc.ID)
	if reconciled.LastStatus != "interrupted" {
		t.Fatalf("expected startup reconciliation to turn leftover waking -> interrupted, got %q", reconciled.LastStatus)
	}
}

func TestMidTurnHandledMessageNotTypedAgain(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(2*time.Second, 15*time.Millisecond)
	ownerKey := srv.HubKey()

	var mu sync.Mutex
	termStatus := "working"
	hcSendCalls := 0
	hb := &launcher.HerdrBackend{
		HCPath:     "/bin/hc",
		ClaudePath: "/bin/claude",
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) >= 1 && args[0] == "run" {
				return []byte(`{"address":"t4m"}`), nil
			}
			if len(args) >= 2 && args[0] == "get" {
				mu.Lock()
				stStr := termStatus
				mu.Unlock()
				return []byte(`{"state":"live","status":{"state":"` + stStr + `"}}`), nil
			}
			if len(args) >= 1 && args[0] == "send" {
				mu.Lock()
				hcSendCalls++
				mu.Unlock()
				return []byte(`{"started":true}`), nil
			}
			return nil, nil
		},
	}
	srv.SetLauncher(hb, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Insta-Graham", Space: "projects", CLIKind: "claude",
		RunStyle: "scheduled", Status: "sleeping",
	})
	if _, err := srv.StartAgent(context.Background(), ag.ID, false, true); err != nil {
		t.Fatal(err)
	}
	sc, _ := st.CreateSchedule(context.Background(), store.Schedule{
		Name: "Daily Reel", Space: "projects", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "15 8 * * *", Prompt: "Publish reel once",
		StartIfOffline: false, Enabled: true, ApprovalStatus: "approved",
	})

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/schedules/"+sc.ID+"/run", bytes.NewBufferString(`{}`))
	req.Host = "127.0.0.1:7901"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", ownerKey)
	srv.ServeHTTP(httptest.NewRecorder(), req)

	// While WaitReady is polling "working", simulate Stop hook delivering & marking the message seen_in_turn,
	// then the terminal going idle inside the wake window.
	time.Sleep(100 * time.Millisecond)
	if _, err := st.DB().Exec(`UPDATE deliveries SET state='seen_in_turn', seen_at=1, acked_at=1 WHERE target_agent_id=?`, ag.ID); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	termStatus = "idle"
	mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got, _ := st.GetSchedule(sc.ID); got.LastStatus == "fired" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	sends := hcSendCalls
	mu.Unlock()
	if sends != 0 {
		t.Fatalf("message already handled mid-turn (seen_in_turn) must NEVER be typed again, got %d hc send calls", sends)
	}
	gotSc, _ := st.GetSchedule(sc.ID)
	if gotSc.LastStatus != "fired" {
		t.Fatalf("expected schedule last_status=fired, got %q", gotSc.LastStatus)
	}
}

type slowLaunchController struct {
	fakeControllerBackend
	delay time.Duration
}

func (s *slowLaunchController) Launch(ctx context.Context, sp launcher.Spec) (launcher.Handle, error) {
	time.Sleep(s.delay)
	return s.fakeControllerBackend.Launch(ctx, sp)
}

func TestConcurrentStartsLaunchOnlyOneCopy(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)

	ctrl := &slowLaunchController{
		fakeControllerBackend: fakeControllerBackend{ready: true, state: "live"},
		delay:                 60 * time.Millisecond,
	}
	srv.SetLauncher(ctrl, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Insta-Graham", Space: "projects", CLIKind: "claude",
		RunStyle: "scheduled", Status: "sleeping",
	})

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = srv.StartAgent(context.Background(), ag.ID, false, true)
		}()
	}
	wg.Wait()

	ctrl.mu.Lock()
	launches := len(ctrl.launched)
	ctrl.mu.Unlock()
	if launches != 1 {
		t.Fatalf("concurrent StartAgent calls must launch ONLY 1 copy, got %d", launches)
	}
}

func TestRemovedTerminalNotFoundAllowsRelaunch(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)

	var mu sync.Mutex
	launchNum := 0
	getMode := "live" // "live" | "not_found" | "other_err"
	hb := &launcher.HerdrBackend{
		HCPath:     "/bin/hc",
		ClaudePath: "/bin/claude",
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(args) >= 1 && args[0] == "run" {
				launchNum++
				return []byte(fmt.Sprintf(`{"address":"t%d"}`, launchNum)), nil
			}
			if len(args) >= 2 && args[0] == "get" {
				switch getMode {
				case "not_found":
					return []byte(`{"error":{"kind":"not_found","message":"no terminal \"t1\""}}`), fmt.Errorf("exit status 3")
				case "other_err":
					return []byte(`connection refused`), fmt.Errorf("exit status 1")
				default:
					return []byte(`{"state":"live","status":{"state":"idle"}}`), nil
				}
			}
			return nil, nil
		},
	}
	srv.SetLauncher(hb, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Insta-Graham", Space: "projects", CLIKind: "claude",
		RunStyle: "scheduled", Status: "sleeping",
	})
	if _, err := srv.StartAgent(context.Background(), ag.ID, false, true); err != nil {
		t.Fatal(err)
	}

	// Non-not_found error keeps "don't launch" safety behavior while online.
	mu.Lock()
	getMode = "other_err"
	mu.Unlock()
	resOther, err := srv.StartAgent(context.Background(), ag.ID, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if resOther["status"] != "already_online" {
		t.Fatalf("expected already_online on transient non-not_found inspect error, got %+v", resOther)
	}

	// hc get not_found treats the removed terminal as exited and allows relaunching.
	mu.Lock()
	getMode = "not_found"
	mu.Unlock()
	resRelaunch, err := srv.StartAgent(context.Background(), ag.ID, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if resRelaunch["status"] != "started" {
		t.Fatalf("expected relaunch (status=started) when hc get returns not_found, got %+v", resRelaunch)
	}
	mu.Lock()
	n := launchNum
	mu.Unlock()
	if n != 2 {
		t.Fatalf("expected 2 total launches after not_found relaunch, got %d", n)
	}
}
