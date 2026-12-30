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

func TestFreshStartWithSessionStartAndMCPHandshakeBeginsExactlyOneTurn(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(3*time.Second, 15*time.Millisecond)
	ownerKey := srv.HubKey()

	var mu sync.Mutex
	termStatus := "starting"
	launchToken := ""
	var sentTexts []string
	hb := &launcher.HerdrBackend{
		HCPath:     "/bin/hc",
		ClaudePath: "/bin/claude",
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(args) >= 1 && args[0] == "run" {
				for _, a := range args {
					if strings.HasPrefix(a, "CREWBELL_TOKEN=") {
						launchToken = strings.TrimPrefix(a, "CREWBELL_TOKEN=")
					}
				}
				return []byte(`{"address":"t109"}`), nil
			}
			if len(args) >= 2 && args[0] == "get" {
				return []byte(`{"state":"live","status":{"state":"` + termStatus + `"}}`), nil
			}
			if len(args) >= 1 && args[0] == "send" {
				// hc send [flags...] <ref> <text>
				sentTexts = append(sentTexts, args[len(args)-1])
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
	sc, _ := st.CreateSchedule(context.Background(), store.Schedule{
		Name: "Daily Reel", Space: "projects", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "15 8 * * *", Prompt: "Publish reel UNIQUE_REEL_C19",
		StartIfOffline: true, Enabled: true, ApprovalStatus: "approved",
	})

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/schedules/"+sc.ID+"/run", bytes.NewBufferString(`{}`))
	req.Host = "127.0.0.1:7901"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", ownerKey)
	srv.ServeHTTP(httptest.NewRecorder(), req)

	// Wait for fresh launch to issue CREWBELL_TOKEN.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		tok := launchToken
		mu.Unlock()
		if tok != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	tok := launchToken
	mu.Unlock()
	if tok == "" {
		t.Fatal("expected fresh start launch to pass CREWBELL_TOKEN")
	}

	agentCall := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		r.Host = "127.0.0.1:7901"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("X-Crewbell-PID", "4242")
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, r)
		return rr
	}

	// 1. Simulate SessionStart hook while terminal is still "starting":
	//    context-pack -> pull -> ack(transport).
	if rr := agentCall(http.MethodGet, "/v1/agents/context-pack", ""); rr.Code != http.StatusOK {
		t.Fatalf("context-pack failed: %d %s", rr.Code, rr.Body.String())
	}
	rrPull := agentCall(http.MethodPost, "/v1/deliveries/pull", `{}`)
	if rrPull.Code != http.StatusOK {
		t.Fatalf("SessionStart pull failed: %d %s", rrPull.Code, rrPull.Body.String())
	}
	var pulled struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(rrPull.Body.Bytes(), &pulled); err != nil || len(pulled.Messages) != 1 {
		t.Fatalf("expected 1 message in SessionStart pull, got %s", rrPull.Body.String())
	}
	msgID := pulled.Messages[0].ID
	if rr := agentCall(http.MethodPost, "/v1/deliveries/ack", fmt.Sprintf(`{"ids":[%q],"stage":"transport"}`, msgID)); rr.Code != http.StatusOK {
		t.Fatalf("SessionStart transport ack failed: %d %s", rr.Code, rr.Body.String())
	}

	// 2. Simulate MCP startup handshake before any turn begins.
	for _, rpc := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"ping"}`,
	} {
		rr := agentCall(http.MethodPost, "/v1/mcp", rpc)
		if rr.Code != http.StatusOK && rr.Code != http.StatusAccepted {
			t.Fatalf("MCP handshake %s failed: %d %s", rpc, rr.Code, rr.Body.String())
		}
	}

	// Delivery state MUST still be delivered_transport (NOT seen_in_turn) after MCP handshake!
	var stateAfterHandshake string
	if err := st.DB().QueryRow(`SELECT state FROM deliveries WHERE target_agent_id=? AND msg_id=?`, ag.ID, msgID).Scan(&stateAfterHandshake); err != nil {
		t.Fatal(err)
	}
	if stateAfterHandshake != "delivered_transport" {
		t.Fatalf("MCP startup handshake must NOT promote delivered_transport to %q", stateAfterHandshake)
	}

	// 3. Terminal becomes ready (idle) -> wake must send exactly 1 short nudge (never skip!).
	mu.Lock()
	termStatus = "idle"
	mu.Unlock()

	sendDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(sendDeadline) {
		mu.Lock()
		n := len(sentTexts)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	gotSends := append([]string(nil), sentTexts...)
	mu.Unlock()
	if len(gotSends) != 1 {
		t.Fatalf("expected exactly 1 wake send to start turn 1, got %d (%v)", len(gotSends), gotSends)
	}
	if strings.Contains(gotSends[0], "UNIQUE_REEL_C19") {
		t.Fatalf("must send short nudge, not duplicate full payload, got %q", gotSends[0])
	}
	if !strings.Contains(gotSends[0], "cb:"+msgID) {
		t.Fatalf("expected nudge referencing cb:%s, got %q", msgID, gotSends[0])
	}

	// 4. Turn 1 starts (UserPromptSubmit / PreInvocation acks seen_in_turn) and then ends (Stop hook).
	if rr := agentCall(http.MethodPost, "/v1/deliveries/ack", fmt.Sprintf(`{"ids":[%q],"stage":"seen_in_turn"}`, msgID)); rr.Code != http.StatusOK {
		t.Fatalf("UserPromptSubmit seen_in_turn ack failed: %d %s", rr.Code, rr.Body.String())
	}
	rrStop := agentCall(http.MethodPost, "/v1/deliveries/pull", `{"confirm_transport":true}`)
	if rrStop.Code != http.StatusOK {
		t.Fatalf("Stop pull failed: %d %s", rrStop.Code, rrStop.Body.String())
	}
	var stopPulled struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(rrStop.Body.Bytes(), &stopPulled); err != nil {
		t.Fatal(err)
	}
	if len(stopPulled.Messages) != 0 {
		t.Fatalf("Stop hook after turn 1 must return 0 messages (never start a 2nd turn), got %+v", stopPulled.Messages)
	}

	gotSc, _ := st.GetSchedule(sc.ID)
	if gotSc.LastStatus != "fired" {
		t.Fatalf("expected schedule last_status=fired, got %q", gotSc.LastStatus)
	}
}

func TestMCPToolCallConfirmsTransportSeenAndPreventsSecondTurn(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	ownerKey := srv.HubKey()

	ctrl := &fakeControllerBackend{ready: true}
	srv.SetLauncher(ctrl, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Scout", Space: "projects", CLIKind: "claude",
		RunStyle: "workday", Status: "sleeping",
	})
	if _, err := srv.StartAgent(context.Background(), ag.ID, false, true); err != nil {
		t.Fatal(err)
	}
	tok := ctrl.launched[0].Token

	agentCall := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		r.Host = "127.0.0.1:7901"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("X-Crewbell-PID", "5151")
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, r)
		return rr
	}

	// Queue a non-wake message, pull & ack transport (simulating SessionStart or Stop handoff).
	msgReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/messages",
		bytes.NewBufferString(`{"to_kind":"agent","to_ref":"`+ag.ID+`","text":"check status","wake":false}`))
	msgReq.Host = "127.0.0.1:7901"
	msgReq.Header.Set("Content-Type", "application/json")
	msgReq.Header.Set("X-Crewbell-Key", ownerKey)
	srv.ServeHTTP(httptest.NewRecorder(), msgReq)

	rrPull := agentCall(http.MethodPost, "/v1/deliveries/pull", `{}`)
	var pulled struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(rrPull.Body.Bytes(), &pulled)
	if len(pulled.Messages) != 1 {
		t.Fatalf("expected 1 pulled message, got %s", rrPull.Body.String())
	}
	msgID := pulled.Messages[0].ID
	agentCall(http.MethodPost, "/v1/deliveries/ack", fmt.Sprintf(`{"ids":[%q],"stage":"transport"}`, msgID))

	// Non-tool MCP traffic must leave state as delivered_transport.
	agentCall(http.MethodPost, "/v1/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	agentCall(http.MethodPost, "/v1/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	var state string
	_ = st.DB().QueryRow(`SELECT state FROM deliveries WHERE target_agent_id=? AND msg_id=?`, ag.ID, msgID).Scan(&state)
	if state != "delivered_transport" {
		t.Fatalf("expected delivered_transport after initialize/tools/list, got %q", state)
	}

	// An actual tools/call proves a turn is running and promotes to seen_in_turn.
	rrCall := agentCall(http.MethodPost, "/v1/mcp", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_peers","arguments":{}}}`)
	if rrCall.Code != http.StatusOK {
		t.Fatalf("tools/call failed: %d %s", rrCall.Code, rrCall.Body.String())
	}
	_ = st.DB().QueryRow(`SELECT state FROM deliveries WHERE target_agent_id=? AND msg_id=?`, ag.ID, msgID).Scan(&state)
	if state != "seen_in_turn" {
		t.Fatalf("expected seen_in_turn after tools/call, got %q", state)
	}

	// Subsequent Stop pull must return 0 messages (never a 2nd turn).
	rrStop := agentCall(http.MethodPost, "/v1/deliveries/pull", `{"confirm_transport":true}`)
	var stopPulled struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(rrStop.Body.Bytes(), &stopPulled)
	if len(stopPulled.Messages) != 0 {
		t.Fatalf("expected 0 messages on Stop after tools/call, got %+v", stopPulled.Messages)
	}
}

func TestPromoteWakeQueueDeliversWaitingMessage(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(3*time.Second, 15*time.Millisecond)
	ownerKey := srv.HubKey()
	setReq := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:7901/v1/settings", bytes.NewBufferString(`{"max_live_agents":1}`))
	setReq.Host = "127.0.0.1:7901"
	setReq.Header.Set("Content-Type", "application/json")
	setReq.Header.Set("X-Crewbell-Key", ownerKey)
	if rr := httptest.NewRecorder(); func() int { srv.ServeHTTP(rr, setReq); return rr.Code }() != http.StatusOK {
		t.Fatal("failed to set max_live_agents=1")
	}

	var mu sync.Mutex
	launchSeq := 0
	betaToken := ""
	betaRef := ""
	betaStatus := "starting"
	var betaSends []string
	hb := &launcher.HerdrBackend{
		HCPath:     "/bin/hc",
		ClaudePath: "/bin/claude",
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(args) >= 1 && args[0] == "run" {
				launchSeq++
				ref := fmt.Sprintf("t%d", launchSeq)
				if launchSeq == 2 {
					betaRef = ref
					for _, a := range args {
						if strings.HasPrefix(a, "CREWBELL_TOKEN=") {
							betaToken = strings.TrimPrefix(a, "CREWBELL_TOKEN=")
						}
					}
				}
				return []byte(fmt.Sprintf(`{"address":%q}`, ref)), nil
			}
			if len(args) >= 2 && args[0] == "get" {
				ref := args[1]
				if ref == betaRef {
					return []byte(`{"state":"live","status":{"state":"` + betaStatus + `"}}`), nil
				}
				return []byte(`{"state":"live","status":{"state":"idle"}}`), nil
			}
			if len(args) >= 1 && args[0] == "send" {
				// hc send [flags...] <ref> <text>
				ref := args[len(args)-2]
				text := args[len(args)-1]
				if ref == betaRef {
					betaSends = append(betaSends, text)
				}
				return []byte(`{"started":true}`), nil
			}
			return nil, nil
		},
	}
	srv.SetLauncher(hb, "http://127.0.0.1:7901")

	alpha, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Alpha", Space: "projects", CLIKind: "claude",
		RunStyle: "workday", Status: "sleeping",
	})
	beta, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Beta", Space: "projects", CLIKind: "claude",
		RunStyle: "workday", Status: "sleeping",
	})

	// Fill the 1/1 live slot with Alpha.
	if _, err := srv.StartAgent(context.Background(), alpha.ID, false, true); err != nil {
		t.Fatal(err)
	}

	// Fire a schedule targeting sleeping Beta while live cap 1/1 is reached.
	sc, _ := st.CreateSchedule(context.Background(), store.Schedule{
		Name: "Queued Job", Space: "projects", TargetAgentID: beta.ID,
		Kind: "cron", CronExpr: "15 8 * * *", Prompt: "Run PROMOTED_JOB_PAYLOAD",
		StartIfOffline: true, Enabled: true, ApprovalStatus: "approved",
	})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/schedules/"+sc.ID+"/run", bytes.NewBufferString(`{}`))
	req.Host = "127.0.0.1:7901"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", ownerKey)
	srv.ServeHTTP(httptest.NewRecorder(), req)

	// Wait until schedule is marked queued due to cap.
	capDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(capDeadline) {
		if got, _ := st.GetSchedule(sc.ID); got.LastStatus == "queued" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got, _ := st.GetSchedule(sc.ID); got.LastStatus != "queued" {
		t.Fatalf("expected schedule last_status=queued at cap, got %q", got.LastStatus)
	}

	// Put Alpha to sleep -> promoteWakeQueue must start Beta AND deliver its waiting message.
	if err := srv.SleepAgent(context.Background(), alpha.ID, "done", ""); err != nil {
		t.Fatal(err)
	}

	// Wait for Beta to be launched.
	launchDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(launchDeadline) {
		mu.Lock()
		tok := betaToken
		mu.Unlock()
		if tok != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	tok := betaToken
	mu.Unlock()
	if tok == "" {
		t.Fatal("expected promoteWakeQueue to launch Beta after Alpha slept")
	}

	betaCall := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		r.Host = "127.0.0.1:7901"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("X-Crewbell-PID", "6161")
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, r)
		return rr
	}

	// Simulate SessionStart pulling & transport-acking the message + MCP handshake while starting.
	rrPull := betaCall(http.MethodPost, "/v1/deliveries/pull", `{}`)
	var pulled struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(rrPull.Body.Bytes(), &pulled)
	if len(pulled.Messages) != 1 {
		t.Fatalf("expected Beta SessionStart to pull 1 waiting message, got %s", rrPull.Body.String())
	}
	msgID := pulled.Messages[0].ID
	betaCall(http.MethodPost, "/v1/deliveries/ack", fmt.Sprintf(`{"ids":[%q],"stage":"transport"}`, msgID))
	betaCall(http.MethodPost, "/v1/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	betaCall(http.MethodPost, "/v1/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)

	// Beta becomes idle -> promoted wake must send exactly 1 short nudge!
	mu.Lock()
	betaStatus = "idle"
	mu.Unlock()

	sendDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(sendDeadline) {
		mu.Lock()
		n := len(betaSends)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	gotSends := append([]string(nil), betaSends...)
	mu.Unlock()
	if len(gotSends) != 1 {
		t.Fatalf("expected promoteWakeQueue to deliver 1 wake nudge to Beta, got %d (%v)", len(gotSends), gotSends)
	}
	if strings.Contains(gotSends[0], "PROMOTED_JOB_PAYLOAD") {
		t.Fatalf("expected short nudge for delivered_transport message, got %q", gotSends[0])
	}
	if !strings.Contains(gotSends[0], "cb:"+msgID) {
		t.Fatalf("expected nudge referencing cb:%s, got %q", msgID, gotSends[0])
	}

	// Turn 1 starts & ends -> Stop returns 0 messages (never a 2nd turn) and schedule is fired.
	betaCall(http.MethodPost, "/v1/deliveries/ack", fmt.Sprintf(`{"ids":[%q],"stage":"seen_in_turn"}`, msgID))
	rrStop := betaCall(http.MethodPost, "/v1/deliveries/pull", `{"confirm_transport":true}`)
	var stopPulled struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(rrStop.Body.Bytes(), &stopPulled)
	if len(stopPulled.Messages) != 0 {
		t.Fatalf("expected 0 messages on Stop after turn 1, got %+v", stopPulled.Messages)
	}
	if got, _ := st.GetSchedule(sc.ID); got.LastStatus != "fired" {
		t.Fatalf("expected schedule last_status=fired after promoted wake, got %q", got.LastStatus)
	}
}

func TestMultiMessageWakeNudgesAllWaitingWithWakeFirstAndSkipsClosed(t *testing.T) {
	runCase := func(t *testing.T, fyiFirst bool) {
		t.Helper()
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open("")
		srv := api.New(st, log)
		srv.SetWakeTiming(3*time.Second, 15*time.Millisecond)
		ownerKey := srv.HubKey()

		// Fill 1/1 cap with Alpha so we can cleanly queue multiple messages for Beta before Beta starts.
		setReq := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:7901/v1/settings", bytes.NewBufferString(`{"max_live_agents":1}`))
		setReq.Host = "127.0.0.1:7901"
		setReq.Header.Set("Content-Type", "application/json")
		setReq.Header.Set("X-Crewbell-Key", ownerKey)
		srv.ServeHTTP(httptest.NewRecorder(), setReq)

		var mu sync.Mutex
		launchSeq := 0
		betaToken := ""
		betaRef := ""
		betaStatus := "starting"
		var betaSends []string
		hb := &launcher.HerdrBackend{
			HCPath:     "/bin/hc",
			ClaudePath: "/bin/claude",
			RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				mu.Lock()
				defer mu.Unlock()
				if len(args) >= 1 && args[0] == "run" {
					launchSeq++
					ref := fmt.Sprintf("t%d", launchSeq)
					if launchSeq == 2 {
						betaRef = ref
						for _, a := range args {
							if strings.HasPrefix(a, "CREWBELL_TOKEN=") {
								betaToken = strings.TrimPrefix(a, "CREWBELL_TOKEN=")
							}
						}
					}
					return []byte(fmt.Sprintf(`{"address":%q}`, ref)), nil
				}
				if len(args) >= 2 && args[0] == "get" {
					if args[1] == betaRef {
						return []byte(`{"state":"live","status":{"state":"` + betaStatus + `"}}`), nil
					}
					return []byte(`{"state":"live","status":{"state":"idle"}}`), nil
				}
				if len(args) >= 1 && args[0] == "send" {
					if args[len(args)-2] == betaRef {
						betaSends = append(betaSends, args[len(args)-1])
					}
					return []byte(`{"started":true}`), nil
				}
				return nil, nil
			},
		}
		srv.SetLauncher(hb, "http://127.0.0.1:7901")

		alpha, _ := st.CreateAgent(context.Background(), store.Agent{
			CanonicalName: "Alpha", Space: "projects", CLIKind: "claude",
			RunStyle: "workday", Status: "sleeping",
		})
		beta, _ := st.CreateAgent(context.Background(), store.Agent{
			CanonicalName: "Beta", Space: "projects", CLIKind: "claude",
			RunStyle: "workday", Status: "sleeping",
		})
		if _, err := srv.StartAgent(context.Background(), alpha.ID, false, true); err != nil {
			t.Fatal(err)
		}

		postMsg := func(text string, wake bool) string {
			body, _ := json.Marshal(map[string]any{
				"to_kind": "agent",
				"to_ref":  beta.ID,
				"text":    text,
				"wake":    wake,
			})
			r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/messages", bytes.NewReader(body))
			r.Host = "127.0.0.1:7901"
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Crewbell-Key", ownerKey)
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, r)
			if rr.Code != http.StatusOK && rr.Code != http.StatusCreated {
				t.Fatalf("post message failed: %d %s", rr.Code, rr.Body.String())
			}
			var out struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(rr.Body.Bytes(), &out)
			return out.ID
		}

		var firstID, secondID string
		if fyiFirst {
			// FYI (wake:false) queued ahead of the real request (wake:true).
			firstID = postMsg("FYI note", false)
			secondID = postMsg("Real request", true)
		} else {
			// Two wakeable messages waiting.
			firstID = postMsg("First request", true)
			secondID = postMsg("Second request", true)
		}

		// Sleep Alpha -> promoteWakeQueue launches Beta.
		if err := srv.SleepAgent(context.Background(), alpha.ID, "done", ""); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			tok := betaToken
			mu.Unlock()
			if tok != "" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		mu.Lock()
		tok := betaToken
		mu.Unlock()
		if tok == "" {
			t.Fatal("expected Beta to launch on promotion")
		}

		betaCall := func(method, path, body string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
			r.Host = "127.0.0.1:7901"
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer "+tok)
			r.Header.Set("X-Crewbell-PID", "7171")
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, r)
			return rr
		}

		// SessionStart pulls all waiting messages and acks transport.
		rrPull := betaCall(http.MethodPost, "/v1/deliveries/pull", `{}`)
		var pulled struct {
			Messages []struct {
				ID string `json:"id"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(rrPull.Body.Bytes(), &pulled)
		var pulledIDs []string
		for _, m := range pulled.Messages {
			pulledIDs = append(pulledIDs, m.ID)
		}
		if len(pulledIDs) != 2 {
			t.Fatalf("expected 2 messages in SessionStart pull, got %v", pulledIDs)
		}
		ackPayload, _ := json.Marshal(map[string]any{"ids": pulledIDs, "stage": "transport"})
		betaCall(http.MethodPost, "/v1/deliveries/ack", string(ackPayload))

		// Beta becomes idle -> nudge MUST name both waiting IDs, with wake messages first.
		mu.Lock()
		betaStatus = "idle"
		mu.Unlock()

		sendDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(sendDeadline) {
			mu.Lock()
			n := len(betaSends)
			mu.Unlock()
			if n > 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond)

		mu.Lock()
		gotSends := append([]string(nil), betaSends...)
		mu.Unlock()
		if len(gotSends) != 1 {
			t.Fatalf("expected exactly 1 combined nudge, got %d: %v", len(gotSends), gotSends)
		}
		var expected string
		if fyiFirst {
			expected = fmt.Sprintf("Please handle cb:%s and cb:%s above.", secondID, firstID)
		} else {
			expected = fmt.Sprintf("Please handle cb:%s and cb:%s above.", firstID, secondID)
		}
		if gotSends[0] != expected {
			t.Fatalf("expected nudge %q, got %q", expected, gotSends[0])
		}

		// UserPromptSubmit acks both IDs as seen_in_turn; Stop returns 0 messages.
		seenPayload, _ := json.Marshal(map[string]any{"ids": pulledIDs, "stage": "seen_in_turn"})
		betaCall(http.MethodPost, "/v1/deliveries/ack", string(seenPayload))
		rrStop := betaCall(http.MethodPost, "/v1/deliveries/pull", `{"confirm_transport":true}`)
		var stopPulled struct {
			Messages []struct {
				ID string `json:"id"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(rrStop.Body.Bytes(), &stopPulled)
		if len(stopPulled.Messages) != 0 {
			t.Fatalf("expected 0 messages on Stop, got %+v", stopPulled.Messages)
		}
	}

	t.Run("two wake messages", func(t *testing.T) { runCase(t, false) })
	t.Run("FYI ahead of wake request", func(t *testing.T) { runCase(t, true) })
}

func TestClosedBeforeReadMessageNotDeliveredOrNudged(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(3*time.Second, 15*time.Millisecond)
	ownerKey := srv.HubKey()

	setReq := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:7901/v1/settings", bytes.NewBufferString(`{"max_live_agents":1}`))
	setReq.Host = "127.0.0.1:7901"
	setReq.Header.Set("Content-Type", "application/json")
	setReq.Header.Set("X-Crewbell-Key", ownerKey)
	srv.ServeHTTP(httptest.NewRecorder(), setReq)

	var mu sync.Mutex
	launchSeq := 0
	alphaToken := ""
	betaToken := ""
	betaRef := ""
	betaStatus := "starting"
	var betaSends []string
	hb := &launcher.HerdrBackend{
		HCPath:     "/bin/hc",
		ClaudePath: "/bin/claude",
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(args) >= 1 && args[0] == "run" {
				launchSeq++
				ref := fmt.Sprintf("t%d", launchSeq)
				tok := ""
				for _, a := range args {
					if strings.HasPrefix(a, "CREWBELL_TOKEN=") {
						tok = strings.TrimPrefix(a, "CREWBELL_TOKEN=")
					}
				}
				if launchSeq == 1 {
					alphaToken = tok
				} else if launchSeq == 2 {
					betaRef = ref
					betaToken = tok
				}
				return []byte(fmt.Sprintf(`{"address":%q}`, ref)), nil
			}
			if len(args) >= 2 && args[0] == "get" {
				if args[1] == betaRef {
					return []byte(`{"state":"live","status":{"state":"` + betaStatus + `"}}`), nil
				}
				return []byte(`{"state":"live","status":{"state":"idle"}}`), nil
			}
			if len(args) >= 1 && args[0] == "send" {
				if args[len(args)-2] == betaRef {
					betaSends = append(betaSends, args[len(args)-1])
				}
				return []byte(`{"started":true}`), nil
			}
			return nil, nil
		},
	}
	srv.SetLauncher(hb, "http://127.0.0.1:7901")

	alpha, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Alpha", Space: "projects", CLIKind: "claude",
		RunStyle: "workday", Status: "sleeping",
	})
	beta, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Beta", Space: "projects", CLIKind: "claude",
		RunStyle: "workday", Status: "sleeping",
	})
	if _, err := srv.StartAgent(context.Background(), alpha.ID, false, true); err != nil {
		t.Fatal(err)
	}

	postMsgAsAlpha := func(text string, wake bool) string {
		body, _ := json.Marshal(map[string]any{"to_kind": "agent", "to_ref": beta.ID, "text": text, "wake": wake})
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/messages", bytes.NewReader(body))
		r.Host = "127.0.0.1:7901"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+alphaToken)
		r.Header.Set("X-Crewbell-PID", "8181")
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, r)
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out.ID
	}

	keepID := postMsgAsAlpha("Keep this request", true)
	closedID := postMsgAsAlpha("Close this before Beta reads it", true)

	// Alpha closes closedID via /v1/threads/close before Beta starts or reads it.
	closeBody, _ := json.Marshal(map[string]any{"ids": []string{closedID}, "reason": "superseded"})
	closeReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/threads/close", bytes.NewReader(closeBody))
	closeReq.Host = "127.0.0.1:7901"
	closeReq.Header.Set("Content-Type", "application/json")
	closeReq.Header.Set("Authorization", "Bearer "+alphaToken)
	closeReq.Header.Set("X-Crewbell-PID", "8181")
	rrClose := httptest.NewRecorder()
	srv.ServeHTTP(rrClose, closeReq)
	if rrClose.Code != http.StatusOK {
		t.Fatalf("close_thread failed: %d %s", rrClose.Code, rrClose.Body.String())
	}

	// Sleep Alpha -> Beta launches via promoteWakeQueue.
	if err := srv.SleepAgent(context.Background(), alpha.ID, "done", ""); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		tok := betaToken
		mu.Unlock()
		if tok != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	tok := betaToken
	mu.Unlock()

	betaCall := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		r.Host = "127.0.0.1:7901"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("X-Crewbell-PID", "8282")
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, r)
		return rr
	}

	// SessionStart pull MUST NOT return closedID.
	rrPull := betaCall(http.MethodPost, "/v1/deliveries/pull", `{}`)
	var pulled struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(rrPull.Body.Bytes(), &pulled)
	if len(pulled.Messages) != 1 || pulled.Messages[0].ID != keepID {
		t.Fatalf("expected only keepID=%s in SessionStart pull (not closedID=%s), got %+v", keepID, closedID, pulled.Messages)
	}
	ackPayload, _ := json.Marshal(map[string]any{"ids": []string{keepID}, "stage": "transport"})
	betaCall(http.MethodPost, "/v1/deliveries/ack", string(ackPayload))

	mu.Lock()
	betaStatus = "idle"
	mu.Unlock()

	sendDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(sendDeadline) {
		mu.Lock()
		n := len(betaSends)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	gotSends := append([]string(nil), betaSends...)
	mu.Unlock()
	if len(gotSends) != 1 {
		t.Fatalf("expected 1 nudge, got %d: %v", len(gotSends), gotSends)
	}
	expected := fmt.Sprintf("Please handle cb:%s above.", keepID)
	if gotSends[0] != expected {
		t.Fatalf("closed message must not be nudged; expected %q, got %q", expected, gotSends[0])
	}
}

func TestConcurrentWakesWithoutCapSendOnlyOneNudge(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(3*time.Second, 15*time.Millisecond)
	ownerKey := srv.HubKey()

	var mu sync.Mutex
	betaToken := ""
	betaStatus := "starting"
	var sentTexts []string
	hb := &launcher.HerdrBackend{
		HCPath:     "/bin/hc",
		ClaudePath: "/bin/claude",
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(args) >= 1 && args[0] == "run" {
				for _, a := range args {
					if strings.HasPrefix(a, "CREWBELL_TOKEN=") {
						betaToken = strings.TrimPrefix(a, "CREWBELL_TOKEN=")
					}
				}
				return []byte(`{"address":"t200"}`), nil
			}
			if len(args) >= 2 && args[0] == "get" {
				return []byte(`{"state":"live","status":{"state":"` + betaStatus + `"}}`), nil
			}
			if len(args) >= 1 && args[0] == "send" {
				sentTexts = append(sentTexts, args[len(args)-1])
				return []byte(`{"started":true}`), nil
			}
			return nil, nil
		},
	}
	srv.SetLauncher(hb, "http://127.0.0.1:7901")

	beta, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Beta", Space: "projects", CLIKind: "claude",
		RunStyle: "workday", Status: "sleeping",
	})

	postMsg := func(text string) string {
		body, _ := json.Marshal(map[string]any{"to_kind": "agent", "to_ref": beta.ID, "text": text, "wake": true})
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/messages", bytes.NewReader(body))
		r.Host = "127.0.0.1:7901"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Crewbell-Key", ownerKey)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, r)
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out.ID
	}

	// Send two wakeable messages back-to-back with a free slot (two concurrent deliverOrRecover goroutines).
	m1 := postMsg("Concurrent job 1")
	m2 := postMsg("Concurrent job 2")

	// Wait for Beta launch.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		tok := betaToken
		mu.Unlock()
		if tok != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	tok := betaToken
	mu.Unlock()
	if tok == "" {
		t.Fatal("expected Beta to launch")
	}

	betaCall := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		r.Host = "127.0.0.1:7901"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("X-Crewbell-PID", "9090")
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, r)
		return rr
	}

	// SessionStart pulls both and acks transport while terminal is starting.
	rrPull := betaCall(http.MethodPost, "/v1/deliveries/pull", `{}`)
	var pulled struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(rrPull.Body.Bytes(), &pulled)
	if len(pulled.Messages) != 2 {
		t.Fatalf("expected 2 messages in SessionStart pull, got %+v", pulled.Messages)
	}
	ackBody, _ := json.Marshal(map[string]any{"ids": []string{m1, m2}, "stage": "transport"})
	betaCall(http.MethodPost, "/v1/deliveries/ack", string(ackBody))

	// Flip to idle -> BOTH concurrent wakes unblock WaitReady, but per-agent lock ensures ONLY 1 nudge is typed.
	mu.Lock()
	betaStatus = "idle"
	mu.Unlock()

	sendDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(sendDeadline) {
		mu.Lock()
		n := len(sentTexts)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	gotSends := append([]string(nil), sentTexts...)
	mu.Unlock()
	if len(gotSends) != 1 {
		t.Fatalf("concurrent wakes without cap must type ONLY 1 combined nudge, got %d: %v", len(gotSends), gotSends)
	}
	if !strings.Contains(gotSends[0], "cb:"+m1) || !strings.Contains(gotSends[0], "cb:"+m2) {
		t.Fatalf("expected combined nudge naming both %s and %s, got %q", m1, m2, gotSends[0])
	}
}

func TestHCSendNothingWasTypedRetriesCleanlyAndFullTextNamesOtherTransport(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(3*time.Second, 15*time.Millisecond)
	ownerKey := srv.HubKey()

	var mu sync.Mutex
	sendAttempts := 0
	var sentTexts []string
	hb := &launcher.HerdrBackend{
		HCPath:     "/bin/hc",
		ClaudePath: "/bin/claude",
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(args) >= 1 && args[0] == "run" {
				return []byte(`{"address":"t201"}`), nil
			}
			if len(args) >= 2 && args[0] == "get" {
				return []byte(`{"state":"live","status":{"state":"idle"}}`), nil
			}
			if len(args) >= 1 && args[0] == "send" {
				sendAttempts++
				if sendAttempts == 1 {
					return []byte(`{"error":{"message":"still starting: its output has not settled","hint":"nothing was typed"}}`), fmt.Errorf("exit status 5")
				}
				sentTexts = append(sentTexts, args[len(args)-1])
				return []byte(`{"started":true}`), nil
			}
			return nil, nil
		},
	}
	srv.SetLauncher(hb, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Scout", Space: "projects", CLIKind: "claude",
		RunStyle: "workday", Status: "sleeping",
	})

	// Seed an older delivered_transport message (already in SessionStart context).
	r1 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/messages",
		bytes.NewBufferString(`{"to_kind":"agent","to_ref":"`+ag.ID+`","text":"Earlier FYI","wake":false}`))
	r1.Host = "127.0.0.1:7901"
	r1.Header.Set("Content-Type", "application/json")
	r1.Header.Set("X-Crewbell-Key", ownerKey)
	rr1 := httptest.NewRecorder()
	srv.ServeHTTP(rr1, r1)
	var out1 struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rr1.Body.Bytes(), &out1)
	_, _ = st.DB().Exec(`UPDATE deliveries SET state='delivered_transport' WHERE target_agent_id=? AND msg_id=?`, ag.ID, out1.ID)

	// Send a wakeable message whose delivery state is still queued (full-text path).
	r2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/messages",
		bytes.NewBufferString(`{"to_kind":"agent","to_ref":"`+ag.ID+`","text":"Urgent full-text job","wake":true}`))
	r2.Host = "127.0.0.1:7901"
	r2.Header.Set("Content-Type", "application/json")
	r2.Header.Set("X-Crewbell-Key", ownerKey)
	srv.ServeHTTP(httptest.NewRecorder(), r2)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(sentTexts)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	mu.Lock()
	attempts := sendAttempts
	got := append([]string(nil), sentTexts...)
	mu.Unlock()
	if attempts != 2 || len(got) != 1 {
		t.Fatalf("expected 1 retry after 'nothing was typed' (2 attempts, 1 success), got attempts=%d sent=%d", attempts, len(got))
	}
	if !strings.Contains(got[0], "Urgent full-text job") || !strings.Contains(got[0], "Also handle cb:"+out1.ID+" above.") {
		t.Fatalf("expected full text plus 'Also handle cb:%s above.', got %q", out1.ID, got[0])
	}
	if openItems, _ := st.ListInbox("open"); len(openItems) != 0 {
		t.Fatalf("safe 'nothing was typed' retry must NOT create Inbox alert cards, got %+v", openItems)
	}
}

func TestFullTextWakeIncludesAllQueuedAndPushedMessagesWakeFirst(t *testing.T) {
	for _, stateMode := range []string{"queued", "pushed"} {
		t.Run("both_"+stateMode, func(t *testing.T) {
			st, err := store.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			log, _ := events.Open("")
			srv := api.New(st, log)
			srv.SetWakeTiming(3*time.Second, 15*time.Millisecond)
			ownerKey := srv.HubKey()

			setReq := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:7901/v1/settings", bytes.NewBufferString(`{"max_live_agents":1}`))
			setReq.Host = "127.0.0.1:7901"
			setReq.Header.Set("Content-Type", "application/json")
			setReq.Header.Set("X-Crewbell-Key", ownerKey)
			srv.ServeHTTP(httptest.NewRecorder(), setReq)

			var mu sync.Mutex
			launchSeq := 0
			betaRef := ""
			betaStatus := "starting"
			var betaSends []string
			hb := &launcher.HerdrBackend{
				HCPath:     "/bin/hc",
				ClaudePath: "/bin/claude",
				RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
					mu.Lock()
					defer mu.Unlock()
					if len(args) >= 1 && args[0] == "run" {
						launchSeq++
						ref := fmt.Sprintf("t%d", launchSeq)
						if launchSeq == 2 {
							betaRef = ref
						}
						return []byte(fmt.Sprintf(`{"address":%q}`, ref)), nil
					}
					if len(args) >= 2 && args[0] == "get" {
						if args[1] == betaRef {
							return []byte(`{"state":"live","status":{"state":"` + betaStatus + `"}}`), nil
						}
						return []byte(`{"state":"live","status":{"state":"idle"}}`), nil
					}
					if len(args) >= 1 && args[0] == "send" {
						if args[len(args)-2] == betaRef {
							betaSends = append(betaSends, args[len(args)-1])
						}
						return []byte(`{"started":true}`), nil
					}
					return nil, nil
				},
			}
			srv.SetLauncher(hb, "http://127.0.0.1:7901")

			alpha, _ := st.CreateAgent(context.Background(), store.Agent{
				CanonicalName: "Alpha", Space: "projects", CLIKind: "claude",
				RunStyle: "workday", Status: "sleeping",
			})
			beta, _ := st.CreateAgent(context.Background(), store.Agent{
				CanonicalName: "Beta", Space: "projects", CLIKind: "claude",
				RunStyle: "workday", Status: "sleeping",
			})
			if _, err := srv.StartAgent(context.Background(), alpha.ID, false, true); err != nil {
				t.Fatal(err)
			}

			postMsg := func(text string, wake bool) string {
				body, _ := json.Marshal(map[string]any{"to_kind": "agent", "to_ref": beta.ID, "text": text, "wake": wake})
				r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/messages", bytes.NewReader(body))
				r.Host = "127.0.0.1:7901"
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Crewbell-Key", ownerKey)
				rr := httptest.NewRecorder()
				srv.ServeHTTP(rr, r)
				var out struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(rr.Body.Bytes(), &out)
				return out.ID
			}

			// FYI ahead of a wake request; SessionStart has NOT acked transport yet (both queued or both pushed).
			fyiID := postMsg("FYI_BODY_ALPHA", false)
			reqID := postMsg("REQ_BODY_BETA", true)
			if stateMode == "pushed" {
				_, _ = st.DB().Exec(`UPDATE deliveries SET state='pushed' WHERE target_agent_id=?`, beta.ID)
			}

			if err := srv.SleepAgent(context.Background(), alpha.ID, "done", ""); err != nil {
				t.Fatal(err)
			}
			// Wait until Beta launches, then flip to idle BEFORE any SessionStart transport ack.
			launchDeadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(launchDeadline) {
				mu.Lock()
				r := betaRef
				mu.Unlock()
				if r != "" {
					break
				}
				time.Sleep(15 * time.Millisecond)
			}
			mu.Lock()
			betaStatus = "idle"
			mu.Unlock()

			sendDeadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(sendDeadline) {
				mu.Lock()
				n := len(betaSends)
				mu.Unlock()
				if n > 0 {
					break
				}
				time.Sleep(15 * time.Millisecond)
			}
			time.Sleep(150 * time.Millisecond)

			mu.Lock()
			got := append([]string(nil), betaSends...)
			mu.Unlock()
			if len(got) != 1 {
				t.Fatalf("expected exactly 1 combined full-text wake, got %d: %v", len(got), got)
			}
			reqIdx := strings.Index(got[0], "cb:"+reqID)
			fyiIdx := strings.Index(got[0], "cb:"+fyiID)
			if reqIdx < 0 || fyiIdx < 0 {
				t.Fatalf("expected both cb:%s and cb:%s in full-text wake, got %q", reqID, fyiID, got[0])
			}
			if reqIdx > fyiIdx {
				t.Fatalf("expected wake request cb:%s BEFORE FYI cb:%s, got %q", reqID, fyiID, got[0])
			}
			if !strings.Contains(got[0], "REQ_BODY_BETA") || !strings.Contains(got[0], "FYI_BODY_ALPHA") {
				t.Fatalf("expected both message bodies in full-text wake, got %q", got[0])
			}
		})
	}
}
