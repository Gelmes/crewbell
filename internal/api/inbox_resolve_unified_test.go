package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

type failingOrRecordingLauncher struct {
	failNext error
	launches []launcher.Spec
}

func (l *failingOrRecordingLauncher) Name() string    { return "fail-or-rec" }
func (l *failingOrRecordingLauncher) Available() bool { return true }
func (l *failingOrRecordingLauncher) Launch(_ context.Context, spec launcher.Spec) (launcher.Handle, error) {
	if l.failNext != nil {
		err := l.failNext
		l.failNext = nil
		return launcher.Handle{}, err
	}
	l.launches = append(l.launches, spec)
	return launcher.Handle{Backend: "fail-or-rec", TerminalRef: "t-u1"}, nil
}
func (l *failingOrRecordingLauncher) Send(context.Context, string, string) error { return nil }
func (l *failingOrRecordingLauncher) Stop(context.Context, string) error         { return nil }

func TestPhoneApprovalExecutesActionsAndKeepsCardOpenOnFailure(t *testing.T) {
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

	srv := New(st, log)
	rec := &failingOrRecordingLauncher{}
	srv.SetLauncher(rec, "http://127.0.0.1:7901")

	ctx := context.Background()
	devTok := "cbdev_" + randomHex(16)
	_, err = st.CreateDevice(ctx, store.Device{
		Name:         "Test Phone",
		TokenHash:    hashClientToken(devTok),
		Capabilities: append([]string(nil), defaultClientCapabilities...),
	})
	if err != nil {
		t.Fatal(err)
	}

	resolveFromPhone := func(itemID string, payload map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/inbox/"+itemID+"/resolve", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+devTok)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// 1. Spawn approval from phone: failure leaves card OPEN; retry succeeds and launches agent!
	spawnPayloadJSON, _ := json.Marshal(spawnPayload{
		Name: "Phone-Spawned", Space: "projects", Dir: t.TempDir(), CLIKind: "claude", Role: "helper",
	})
	spawnCard, err := st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "spawn", Space: "projects", Title: "Spawn Phone-Spawned",
		Options: []string{"Approve & Launch", "Deny"}, PayloadJSON: string(spawnPayloadJSON),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec.failNext = errors.New("launcher busy")
	rrFail := resolveFromPhone(spawnCard.ID, map[string]any{"resolution": "Approve & Launch"})
	if rrFail.Code != http.StatusConflict {
		t.Fatalf("expected 409 when spawn launch fails, got %d: %s", rrFail.Code, rrFail.Body.String())
	}
	stillOpen, _ := st.GetInboxItem(spawnCard.ID)
	if stillOpen.Status != "open" {
		t.Fatalf("spawn card MUST stay open when launch fails, got status=%q", stillOpen.Status)
	}
	// Retry the exact same open spawn card -> now succeeds and launches Phone-Spawned!
	rrOK := resolveFromPhone(spawnCard.ID, map[string]any{"resolution": "Approve & Launch"})
	if rrOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for phone spawn approval retry, got %d: %s", rrOK.Code, rrOK.Body.String())
	}
	if len(rec.launches) != 1 || rec.launches[0].Name != "Phone-Spawned" {
		t.Fatalf("expected phone spawn approval to launch Phone-Spawned, got %+v", rec.launches)
	}
	closedSpawn, _ := st.GetInboxItem(spawnCard.ID)
	if closedSpawn.Status != "resolved" {
		t.Fatalf("expected spawn card resolved after launch succeeded, got %q", closedSpawn.Status)
	}

	// 2. Schedule approval from phone enables and approves the schedule!
	ag, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Sched-Worker", Space: "projects", CLIKind: "claude", Status: "sleeping"})
	sc, err := st.CreateSchedule(ctx, store.Schedule{
		Name: "Daily check", Space: "projects", TargetAgentID: ag.ID, Kind: "cron",
		CronExpr: "0 9 * * *", Prompt: "check status", Enabled: false, ApprovalStatus: "pending_approval",
	})
	if err != nil {
		t.Fatal(err)
	}
	schedCard, _ := st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "schedule_approval", Space: "projects", RefID: sc.ID, Title: "Approve schedule",
		Options: []string{"Approve", "Deny"},
	})
	rrSched := resolveFromPhone(schedCard.ID, map[string]any{"resolution": "Approve"})
	if rrSched.Code != http.StatusOK {
		t.Fatalf("expected 200 for phone schedule approval, got %d: %s", rrSched.Code, rrSched.Body.String())
	}
	gotSc, _ := st.GetSchedule(sc.ID)
	if !gotSc.Enabled || gotSc.ApprovalStatus != "approved" {
		t.Fatalf("phone schedule approval must enable+approve schedule, got enabled=%v status=%q", gotSc.Enabled, gotSc.ApprovalStatus)
	}

	// 3. Start fresh from phone: failure leaves card OPEN; success starts agent fresh and closes card!
	freshCard, _ := st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "resume_missing", AgentID: ag.ID, Space: "projects", Title: "Missing conversation",
		Options: []string{"Start fresh", "Dismiss"},
	})
	rec.failNext = errors.New("start failed")
	rrFreshFail := resolveFromPhone(freshCard.ID, map[string]any{"resolution": "Start fresh"})
	if rrFreshFail.Code != http.StatusConflict {
		t.Fatalf("expected 409 when Start fresh fails, got %d: %s", rrFreshFail.Code, rrFreshFail.Body.String())
	}
	stillOpenFresh, _ := st.GetInboxItem(freshCard.ID)
	if stillOpenFresh.Status != "open" {
		t.Fatalf("Start fresh card MUST stay open when StartAgent fails, got %q", stillOpenFresh.Status)
	}
	rrFreshOK := resolveFromPhone(freshCard.ID, map[string]any{"resolution": "Start fresh"})
	if rrFreshOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for Start fresh from phone, got %d: %s", rrFreshOK.Code, rrFreshOK.Body.String())
	}
	if len(rec.launches) != 2 || rec.launches[1].AgentID != ag.ID {
		t.Fatalf("expected Start fresh from phone to launch %s, got %+v", ag.ID, rec.launches)
	}
	closedFresh, _ := st.GetInboxItem(freshCard.ID)
	if closedFresh.Status != "resolved" {
		t.Fatalf("expected Start fresh card resolved after StartAgent succeeded, got %q", closedFresh.Status)
	}
}

type cancelAwareLauncher struct {
	onLaunch func(ctx context.Context) error
	launches int
}

func (l *cancelAwareLauncher) Name() string    { return "cancel-aware" }
func (l *cancelAwareLauncher) Available() bool { return true }
func (l *cancelAwareLauncher) Launch(ctx context.Context, spec launcher.Spec) (launcher.Handle, error) {
	if l.onLaunch != nil {
		if err := l.onLaunch(ctx); err != nil {
			return launcher.Handle{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return launcher.Handle{}, err
	}
	l.launches++
	return launcher.Handle{Backend: "cancel-aware", TerminalRef: "t-ca-1"}, nil
}
func (l *cancelAwareLauncher) Send(context.Context, string, string) error { return nil }
func (l *cancelAwareLauncher) Stop(context.Context, string) error         { return nil }

func TestPhoneSpawnSurvivesClientDisconnectMidLaunch(t *testing.T) {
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

	srv := New(st, log)
	ctx := context.Background()
	devTok := "cbdev_" + randomHex(16)
	_, _ = st.CreateDevice(ctx, store.Device{
		Name:         "Flaky Phone",
		TokenHash:    hashClientToken(devTok),
		Capabilities: append([]string(nil), defaultClientCapabilities...),
	})

	reqCtx, cancelReq := context.WithCancel(context.Background())
	cal := &cancelAwareLauncher{
		onLaunch: func(lCtx context.Context) error {
			// Simulate the phone disconnecting mid-launch!
			cancelReq()
			return lCtx.Err()
		},
	}
	srv.SetLauncher(cal, "http://127.0.0.1:7901")

	spJSON, _ := json.Marshal(spawnPayload{
		Name: "Disconnect-Spawn", Space: "projects", Dir: t.TempDir(), CLIKind: "claude", Role: "helper",
	})
	card, _ := st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "spawn", Space: "projects", Title: "Spawn Disconnect-Spawn",
		Options: []string{"Approve & Launch", "Deny"}, PayloadJSON: string(spJSON),
	})

	b, _ := json.Marshal(map[string]any{"resolution": "Approve & Launch"})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/inbox/"+card.ID+"/resolve", bytes.NewReader(b)).WithContext(reqCtx)
	req.Header.Set("Authorization", "Bearer "+devTok)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK || cal.launches != 1 {
		t.Fatalf("spawn must survive client disconnect via WithoutCancel, got code=%d launches=%d body=%s", rr.Code, cal.launches, rr.Body.String())
	}
	closed, _ := st.GetInboxItem(card.ID)
	if closed.Status != "resolved" {
		t.Fatalf("card must be resolved once detached launch succeeded, got %q", closed.Status)
	}
}
