package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

type fakeLiveLauncher struct {
	mu    sync.Mutex
	infos map[string]launcher.TerminalInfo
	errs  map[string]error
}

func (f *fakeLiveLauncher) Name() string    { return "fake-live" }
func (f *fakeLiveLauncher) Available() bool { return true }
func (f *fakeLiveLauncher) Launch(context.Context, launcher.Spec) (launcher.Handle, error) {
	return launcher.Handle{Backend: "fake-live", TerminalRef: "tl1"}, nil
}
func (f *fakeLiveLauncher) Send(context.Context, string, string) error   { return nil }
func (f *fakeLiveLauncher) Stop(context.Context, string) error           { return nil }
func (f *fakeLiveLauncher) Read(context.Context, string) (string, error) { return "", nil }
func (f *fakeLiveLauncher) Keys(context.Context, string, ...string) error {
	return nil
}
func (f *fakeLiveLauncher) Inspect(_ context.Context, ref string) (launcher.TerminalInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.errs[ref]; err != nil {
		return launcher.TerminalInfo{}, err
	}
	return f.infos[ref], nil
}

func TestAgentLiveStateHooksActivityRedactionDigestAndPhoneAPI(t *testing.T) {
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
	now := time.Unix(1700000000, 0)
	srv.liveNowFn = func() time.Time { return now }

	ctx := context.Background()
	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Live-Worker",
		Space:         "projects",
		Headline:      "Stale 5-day-old goal that must not show",
		CLIKind:       "claude",
		Status:        "online",
	})
	if err != nil {
		t.Fatal(err)
	}
	launch, err := srv.identity.MintLaunch(ctx, ag.ID, "launch")
	if err != nil {
		t.Fatal(err)
	}

	devTok := "cbdev_" + randomHex(16)
	_, err = st.CreateDevice(ctx, store.Device{
		Name:         "Phone",
		TokenHash:    hashClientToken(devTok),
		Capabilities: append([]string(nil), defaultClientCapabilities...),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Subscribe to SSE bus to verify live "update" events arrive without refresh.
	evCh := srv.clientBus.Subscribe(store.Device{}, true)
	defer srv.clientBus.Unsubscribe(evCh)

	// 1. Prompt submitted with a secret (assembled at runtime) -> working + busy=true + redacted activity!
	fakeSecret := "sk" + "_" + "live" + "_" + "abcdef1234567890abcdef1234"
	actBody, _ := json.Marshal(map[string]any{
		"state":  "working",
		"prompt": "[Crewbell] Lead · cb:m42\nDeploy API with token " + fakeSecret + "\nsecond line ignored",
	})
	reqAct := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/activity", bytes.NewReader(actBody))
	reqAct.Header.Set("Authorization", "Bearer "+launch.Token)
	reqAct.Header.Set("X-Crewbell-PID", "100")
	reqAct.Header.Set("Content-Type", "application/json")
	rrAct := httptest.NewRecorder()
	srv.ServeHTTP(rrAct, reqAct)
	if rrAct.Code != http.StatusOK {
		t.Fatalf("activity failed: %d %s", rrAct.Code, rrAct.Body.String())
	}

	// Verify SSE "update" event fired.
	select {
	case ev := <-evCh:
		if ev.Event != "update" {
			t.Fatalf("expected SSE update event, got %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SSE update event")
	}

	// Check /v1/agents, /v1/digest, /v1/client/agents, and /v1/client/sessions.
	getJSON := func(path string, client bool) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901"+path, nil)
		if client {
			req.Header.Set("Authorization", "Bearer "+devTok)
		} else {
			req.Header.Set("X-Crewbell-Key", srv.HubKey())
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d %s", path, rr.Code, rr.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out
	}

	agResp := getJSON("/v1/agents", false)
	agentsList := agResp["agents"].([]any)
	a0 := agentsList[0].(map[string]any)
	if a0["live_state"] != "working" || a0["busy"] != true || int64(a0["busy_since"].(float64)) != now.Unix() {
		t.Fatalf("expected working + busy=true + busy_since=%d, got %+v", now.Unix(), a0)
	}
	actStr, _ := a0["current_activity"].(string)
	if !strings.Contains(actStr, "Deploy API with token") || strings.Contains(actStr, fakeSecret) || !strings.Contains(actStr, "[REDACTED]") {
		t.Fatalf("expected redacted 1-line activity without framing header, got %q", actStr)
	}
	if strings.Contains(actStr, "Stale 5-day-old") {
		t.Fatalf("must not show stale headline: %q", actStr)
	}

	// Check /v1/digest reports working=1 and includes live_agents.
	digResp := getJSON("/v1/digest", false)
	spaces := digResp["spaces"].([]any)
	sp0 := spaces[0].(map[string]any)
	if int(sp0["working"].(float64)) != 1 {
		t.Fatalf("expected digest working=1, got %+v", sp0)
	}

	// Check phone API /v1/client/agents and /v1/client/sessions.
	cAg := getJSON("/v1/client/agents", true)["agents"].([]any)[0].(map[string]any)
	if cAg["live_state"] != "working" || cAg["busy"] != true {
		t.Fatalf("client agents missing live_state/busy: %+v", cAg)
	}
	cSess := getJSON("/v1/client/sessions", true)["sessions"].([]any)[0].(map[string]any)
	if cSess["live_state"] != "working" || cSess["busy"] != true {
		t.Fatalf("client sessions missing live_state/busy: %+v", cSess)
	}

	// 2. Active in_progress task takes precedence over prompt snippet for current_activity.
	task, err := st.CreateTask(ctx, store.Task{
		Space: "projects", Title: "Ship live agent dots", OwnerAgentID: ag.ID, Status: "in_progress",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.UpdateTaskStatus(ctx, task.ID, "in_progress", nil)
	a1 := getJSON("/v1/agents", false)["agents"].([]any)[0].(map[string]any)
	if a1["current_activity"] != "Ship live agent dots" {
		t.Fatalf("expected in_progress task title as current_activity, got %q", a1["current_activity"])
	}

	// 3. Stop hook (confirm_transport pull with 0 new messages) flips to idle & clears busy.
	now = now.Add(3 * time.Minute)
	reqStop := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/deliveries/pull", bytes.NewBufferString(`{"confirm_transport":true}`))
	reqStop.Header.Set("Authorization", "Bearer "+launch.Token)
	reqStop.Header.Set("X-Crewbell-PID", "100")
	reqStop.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(httptest.NewRecorder(), reqStop)
	a2 := getJSON("/v1/agents", false)["agents"].([]any)[0].(map[string]any)
	if a2["live_state"] != "idle" || a2["busy"] != false || int64(a2["busy_since"].(float64)) != now.Unix() {
		t.Fatalf("expected idle + busy=false + updated busy_since, got %+v", a2)
	}
	// Complete task -> idle agent with no fresh task shows empty current_activity (never stale headline).
	_, _ = st.UpdateTaskStatus(ctx, task.ID, "done", nil)
	a3 := getJSON("/v1/agents", false)["agents"].([]any)[0].(map[string]any)
	if a3["current_activity"] != nil && a3["current_activity"] != "" {
		t.Fatalf("idle agent with nothing fresh must show empty current_activity, got %q", a3["current_activity"])
	}
}

func TestSyncAgentLiveStatesReconcilesMissedStopBlockedAndKilledTerminal(t *testing.T) {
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
	fl := &fakeLiveLauncher{
		infos: map[string]launcher.TerminalInfo{},
		errs:  map[string]error{},
	}
	srv.SetLauncher(fl, "http://127.0.0.1:7901")

	ctx := context.Background()
	ag, _ := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Sync-Worker", Space: "projects", CLIKind: "agy", Status: "online",
	})
	srv.setTerminal(ag.ID, "tl1")

	// 1. Agent stuck "working" from missed Stop hook, terminal says "idle" -> reconciled to "idle"!
	srv.setAgentLiveState(ctx, ag.ID, "working", "long task", true)
	fl.infos["tl1"] = launcher.TerminalInfo{State: "live", Status: "idle"}
	srv.SyncAgentLiveStates(ctx)
	got, _ := st.GetAgent(ag.ID)
	srv.enrichAgentLiveState(&got)
	if got.LiveState != "idle" || got.Busy {
		t.Fatalf("missed Stop hook must reconcile to idle, got state=%q busy=%v", got.LiveState, got.Busy)
	}

	// 2. Terminal becomes "blocked" -> reconciled to "waiting"!
	fl.infos["tl1"] = launcher.TerminalInfo{State: "live", Status: "blocked"}
	srv.SyncAgentLiveStates(ctx)
	got, _ = st.GetAgent(ag.ID)
	srv.enrichAgentLiveState(&got)
	if got.LiveState != "waiting" || !got.Busy {
		t.Fatalf("blocked terminal must reconcile to waiting, got state=%q busy=%v", got.LiveState, got.Busy)
	}

	// 3. Killed terminal (ErrTerminalNotFound) -> offline/sleeping, terminal_ref cleared, busy=false!
	fl.errs["tl1"] = launcher.ErrTerminalNotFound
	srv.SyncAgentLiveStates(ctx)
	got, _ = st.GetAgent(ag.ID)
	srv.enrichAgentLiveState(&got)
	if got.Status != "offline" || got.LiveState != "sleeping" || got.Busy || srv.getTerminal(ag.ID) != "" {
		t.Fatalf("killed terminal must clear ref and mark sleeping/offline, got status=%q live=%q busy=%v ref=%q",
			got.Status, got.LiveState, got.Busy, srv.getTerminal(ag.ID))
	}
}

func TestSyncAgentLiveStatesRecoversAfterHubRestart(t *testing.T) {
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

	ctx := context.Background()
	ag1, _ := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Restart-Working", Space: "projects", CLIKind: "claude", Status: "online",
	})
	ag2, _ := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Restart-Waiting", Space: "projects", CLIKind: "claude", Status: "online",
	})
	ag3, _ := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Restart-Idle", Space: "projects", CLIKind: "claude", Status: "online", Busy: true,
	})

	// Simulate a brand new hub Server starting up against the same store.
	srv := New(st, log)
	fl := &fakeLiveLauncher{
		infos: map[string]launcher.TerminalInfo{
			"tw1": {State: "live", Status: "working"},
			"tw2": {State: "live", Status: "blocked"},
			"tw3": {State: "live", Status: "idle"},
		},
		errs: map[string]error{},
	}
	srv.SetLauncher(fl, "http://127.0.0.1:7901")
	srv.setTerminal(ag1.ID, "tw1")
	srv.setTerminal(ag2.ID, "tw2")
	srv.setTerminal(ag3.ID, "tw3")

	srv.SyncAgentLiveStates(ctx)

	check := func(id, wantState string, wantBusy bool) {
		t.Helper()
		g, err := st.GetAgent(id)
		if err != nil {
			t.Fatal(err)
		}
		srv.enrichAgentLiveState(&g)
		if g.LiveState != wantState || g.Busy != wantBusy {
			t.Fatalf("%s: want live_state=%q busy=%v, got live_state=%q busy=%v", id, wantState, wantBusy, g.LiveState, g.Busy)
		}
	}
	check(ag1.ID, "working", true)
	check(ag2.ID, "waiting", true)
	check(ag3.ID, "idle", false)
}

type swapSyncLauncher struct {
	fakeLiveLauncher
	during func()
}

func (f *swapSyncLauncher) Inspect(ctx context.Context, ref string) (launcher.TerminalInfo, error) {
	info, err := f.fakeLiveLauncher.Inspect(ctx, ref)
	if f.during != nil {
		d := f.during
		f.during = nil
		d()
	}
	return info, err
}

func TestSyncAgentLiveStatesCompareAndClearAndFinishedAndCleanActivity(t *testing.T) {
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

	ctx := context.Background()
	srv := New(st, log)
	fl := &swapSyncLauncher{fakeLiveLauncher: fakeLiveLauncher{
		infos: map[string]launcher.TerminalInfo{},
		errs:  map[string]error{},
	}}
	srv.SetLauncher(fl, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Swap-Worker", Space: "projects", CLIKind: "claude", Status: "online",
	})
	srv.setTerminal(ag.ID, "old-ref")

	// 1. New terminal swapped in during Inspect must survive SyncAgentLiveStates!
	fl.errs["old-ref"] = launcher.ErrTerminalNotFound
	fl.during = func() { srv.setTerminal(ag.ID, "new-ref") }
	srv.SyncAgentLiveStates(ctx)
	got, _ := st.GetAgent(ag.ID)
	if srv.getTerminal(ag.ID) != "new-ref" || got.Status != "online" {
		t.Fatalf("new terminal lost during sync: ref=%q status=%q", srv.getTerminal(ag.ID), got.Status)
	}

	// 2. State "finished" (e.g. /exit) marks agent offline/sleeping!
	fl.infos["new-ref"] = launcher.TerminalInfo{State: "finished"}
	srv.setAgentLiveState(ctx, ag.ID, "working", "previous turn", true)
	srv.SyncAgentLiveStates(ctx)
	got, _ = st.GetAgent(ag.ID)
	srv.enrichAgentLiveState(&got)
	if got.LiveState != "sleeping" || got.Status != "offline" {
		t.Fatalf("finished terminal must mark sleeping/offline, got live=%q status=%q", got.LiveState, got.Status)
	}

	// 3. Ending a turn (idle) clears LastPrompt so next terminal-typed turn doesn't show stale prompt.
	_, _ = st.UpdateAgentFields(ctx, ag.ID, func(a *store.Agent) { a.Status = "online" })
	srv.setAgentLiveState(ctx, ag.ID, "working", "old request", true)
	srv.setAgentLiveState(ctx, ag.ID, "idle", "", false)
	srv.setAgentLiveState(ctx, ag.ID, "working", "", false)
	got, _ = st.GetAgent(ag.ID)
	srv.enrichAgentLiveState(&got)
	if got.CurrentActivity != "" {
		t.Fatalf("previous turn prompt must be cleared on idle, got %q", got.CurrentActivity)
	}

	// 4. Nit: <hc ...> wrapper and "Please handle cb:m1 above." are cleaned/skipped.
	if got := cleanActivityLine(`<hc from="t10b lead">[Crewbell] Lead · cb:m1` + "\n" + `Ship the build</hc>`); got != "Ship the build" {
		t.Fatalf("expected <hc> wrapper stripped, got %q", got)
	}
	if got := cleanActivityLine("Please handle cb:m1 above."); got != "" {
		t.Fatalf("expected nudge line skipped, got %q", got)
	}
}
