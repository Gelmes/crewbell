package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

type sleepWakeRaceLauncher struct {
	mu             sync.Mutex
	inStop         chan struct{}
	releaseStop    chan struct{}
	signaledStop   bool
	inLaunch       chan struct{}
	releaseLaunch  chan struct{}
	signaledLaunch bool
	stoppedRefs    []string
	launchedRefs   []string
	sentTo         map[string][]string
	nextNum        int
}

func (l *sleepWakeRaceLauncher) Name() string    { return "fake-sleep-race" }
func (l *sleepWakeRaceLauncher) Available() bool { return true }
func (l *sleepWakeRaceLauncher) Launch(_ context.Context, _ launcher.Spec) (launcher.Handle, error) {
	l.mu.Lock()
	if l.inLaunch != nil && !l.signaledLaunch {
		l.signaledLaunch = true
		close(l.inLaunch)
	}
	l.mu.Unlock()
	if l.releaseLaunch != nil {
		<-l.releaseLaunch
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nextNum++
	ref := "t-new"
	if l.nextNum > 1 {
		ref = "t-new-extra"
	}
	l.launchedRefs = append(l.launchedRefs, ref)
	return launcher.Handle{Backend: "fake-sleep-race", TerminalRef: ref}, nil
}
func (l *sleepWakeRaceLauncher) Send(_ context.Context, ref, text string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sentTo == nil {
		l.sentTo = make(map[string][]string)
	}
	l.sentTo[ref] = append(l.sentTo[ref], text)
	return nil
}
func (l *sleepWakeRaceLauncher) Read(context.Context, string) (string, error)  { return "", nil }
func (l *sleepWakeRaceLauncher) Keys(context.Context, string, ...string) error { return nil }
func (l *sleepWakeRaceLauncher) Inspect(_ context.Context, _ string) (launcher.TerminalInfo, error) {
	return launcher.TerminalInfo{State: "live", Status: "idle"}, nil
}
func (l *sleepWakeRaceLauncher) Stop(_ context.Context, ref string) error {
	l.mu.Lock()
	if l.inStop != nil && !l.signaledStop {
		l.signaledStop = true
		close(l.inStop)
	}
	l.mu.Unlock()
	if l.releaseStop != nil {
		<-l.releaseStop
	}
	l.mu.Lock()
	l.stoppedRefs = append(l.stoppedRefs, ref)
	l.mu.Unlock()
	return nil
}

func newSleepWakeTestServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log, err := events.Open(filepath.Join(t.TempDir(), "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	return New(st, log), st
}

func TestSleepAgentMidSleepWakeMessageNeverStuck(t *testing.T) {
	srv, st := newSleepWakeTestServer(t)
	ctx := context.Background()

	rl := &sleepWakeRaceLauncher{
		inStop:      make(chan struct{}),
		releaseStop: make(chan struct{}),
	}
	srv.SetLauncher(rl, "http://127.0.0.1:7901")

	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Race-Worker", Space: "work", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "online",
	})
	if err != nil {
		t.Fatal(err)
	}
	launch, err := srv.identity.MintLaunch(ctx, ag.ID, "launch")
	if err != nil {
		t.Fatal(err)
	}
	srv.setTerminal(ag.ID, "t-old")

	sleepDone := make(chan error, 1)
	go func() {
		sleepDone <- srv.SleepAgent(ctx, ag.ID, "agent_sleep", "wrapping up")
	}()

	// Wait until SleepAgent is actively stopping t-old.
	select {
	case <-rl.inStop:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SleepAgent to enter Stop")
	}

	// 1. A waking message arrives mid-sleep.
	sent, err := srv.broker.Send(ctx, delivery.Message{
		FromAgentID: "user",
		FromName:    "user",
		ToKind:      "agent",
		ToRef:       ag.ID,
		Text:        "Urgent request arriving mid-sleep",
		Wake:        true,
	})
	if err != nil {
		t.Fatalf("broker.Send failed: %v", err)
	}
	deliverDone := make(chan struct{})
	go func() {
		srv.deliverOrRecover(ag.ID, sent)
		close(deliverDone)
	}()

	// 2. Late Stop hook from the dying process must be fenced (409) and must NOT flip status back to "online".
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/deliveries/pull", bytes.NewBufferString(`{"confirm_transport":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+launch.Token)
	req.Header.Set("X-Crewbell-PID", "12345")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected fenced dying Stop pull to return 409, got %d: %s", rr.Code, rr.Body.String())
	}
	if cur, err := st.GetAgent(ag.ID); err != nil || cur.Status != "sleeping" {
		t.Fatalf("expected agent to remain sleeping while stopping, got status=%q err=%v", cur.Status, err)
	}

	// 3. Release Stop -> old terminal finishes stopping, fresh terminal launches and receives the waking message!
	close(rl.releaseStop)
	if err := <-sleepDone; err != nil {
		t.Fatalf("SleepAgent failed: %v", err)
	}
	select {
	case <-deliverDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for deliverOrRecover to deliver to fresh terminal")
	}

	rl.mu.Lock()
	oldSends := append([]string(nil), rl.sentTo["t-old"]...)
	newSends := append([]string(nil), rl.sentTo["t-new"]...)
	stopped := append([]string(nil), rl.stoppedRefs...)
	launched := append([]string(nil), rl.launchedRefs...)
	rl.mu.Unlock()

	if len(oldSends) != 0 {
		t.Fatalf("must NEVER type into dying terminal t-old during sleep, got %v", oldSends)
	}
	if len(stopped) != 1 || stopped[0] != "t-old" {
		t.Fatalf("expected t-old to be stopped, got %v", stopped)
	}
	if len(launched) != 1 || launched[0] != "t-new" {
		t.Fatalf("expected fresh terminal t-new to be launched after sleep, got %v", launched)
	}
	if len(newSends) != 1 {
		t.Fatalf("expected waking message delivered to t-new, got %v", newSends)
	}
}

func TestSleepAgentOldUnreadWakeMessageDoesNotRewake(t *testing.T) {
	srv, st := newSleepWakeTestServer(t)
	ctx := context.Background()

	rl := &sleepWakeRaceLauncher{}
	srv.SetLauncher(rl, "http://127.0.0.1:7901")

	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Sleepy-Worker", Space: "work", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "online",
	})
	if err != nil {
		t.Fatal(err)
	}
	launch, err := srv.identity.MintLaunch(ctx, ag.ID, "launch")
	if err != nil {
		t.Fatal(err)
	}
	srv.setTerminal(ag.ID, "t-old")

	// Older unread waking message exists BEFORE owner presses Sleep.
	if _, err := srv.broker.Send(ctx, delivery.Message{
		FromAgentID: "user",
		FromName:    "user",
		ToKind:      "agent",
		ToRef:       ag.ID,
		Text:        "Older unread message before sleep",
		Wake:        true,
	}); err != nil {
		t.Fatalf("broker.Send failed: %v", err)
	}
	// Wait for the message's initial delivery attempt to t-old so it doesn't race SleepAgent on a busy host.
	waitDeliv := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDeliv) {
		rl.mu.Lock()
		n := len(rl.sentTo["t-old"])
		rl.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if err := srv.SleepAgent(ctx, ag.ID, "owner_sleep", ""); err != nil {
		t.Fatalf("SleepAgent(owner_sleep) failed: %v", err)
	}

	// Late hook call after sleep must be rejected and must NOT flip status to online.
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/deliveries/pull", bytes.NewBufferString(`{"confirm_transport":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+launch.Token)
	req.Header.Set("X-Crewbell-PID", "12345")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected late hook pull after sleep to be fenced (409), got %d", rr.Code)
	}

	time.Sleep(80 * time.Millisecond)

	cur, err := st.GetAgent(ag.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Status != "sleeping" {
		t.Fatalf("expected agent to stay sleeping, got %q", cur.Status)
	}
	rl.mu.Lock()
	launched := len(rl.launchedRefs)
	rl.mu.Unlock()
	if launched != 0 {
		t.Fatalf("older unread waking message must NOT re-wake agent after owner_sleep, got %d launches", launched)
	}
}

func TestRecoverStuckWakesOneTimeStartupAndNeverResendsRead(t *testing.T) {
	srv, st := newSleepWakeTestServer(t)
	ctx := context.Background()

	// Set up pre-existing DB state BEFORE attaching a launcher (simulates hub startup recovery).
	// Agent 1: sleeping agent with a stuck queued waking message -> MUST be recovered once!
	agStuck, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Stuck-Sleeping", Space: "work", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = srv.broker.Send(ctx, delivery.Message{
		FromAgentID: "user", FromName: "user",
		ToKind: "agent", ToRef: agStuck.ID,
		Text: "Stuck wake on sleeping agent", Wake: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Agent 2: owner-terminal agent (status="online", terminal_ref="") -> MUST NEVER be hijacked or fenced!
	agOwnerTerm, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Owner-Terminal-Agent", Space: "work", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "online",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerLaunch, err := srv.identity.MintLaunch(ctx, agOwnerTerm.ID, "launch")
	if err != nil {
		t.Fatal(err)
	}
	_, err = srv.broker.Send(ctx, delivery.Message{
		FromAgentID: "user", FromName: "user",
		ToKind: "agent", ToRef: agOwnerTerm.ID,
		Text: "Waiting for owner-terminal agent hook pull", Wake: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Agent 3: sleeping agent whose waking message was ALREADY read (seen_in_turn) -> MUST NEVER be resent!
	agRead, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Already-Read", Space: "work", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}
	msgRead, err := srv.broker.Send(ctx, delivery.Message{
		FromAgentID: "user", FromName: "user",
		ToKind: "agent", ToRef: agRead.ID,
		Text: "Already read wake message", Wake: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.broker.Ack(ctx, agRead.ID, []string{msgRead.ID}, "seen_in_turn", nil); err != nil {
		t.Fatal(err)
	}

	// Now attach the launcher and run one-time startup recovery.
	rl := &sleepWakeRaceLauncher{}
	srv.SetLauncher(rl, "http://127.0.0.1:7901")

	n := srv.RecoverStuckWakes(ctx, true)
	if n != 1 {
		t.Fatalf("expected exactly 1 stuck agent recovered (Stuck-Sleeping only), got %d", n)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rl.mu.Lock()
		got := len(rl.sentTo["t-new"])
		rl.mu.Unlock()
		if got >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	rl.mu.Lock()
	launched := len(rl.launchedRefs)
	sent := len(rl.sentTo["t-new"])
	rl.mu.Unlock()

	if launched != 1 || sent != 1 {
		t.Fatalf("expected Stuck-Sleeping launched once and delivered once, got launched=%d sent=%d", launched, sent)
	}
	if curRead, _ := st.GetAgent(agRead.ID); curRead.Status != "sleeping" {
		t.Fatalf("Already-Read agent must stay sleeping and never be resent, got status=%q", curRead.Status)
	}
	// Owner-terminal agent's token must still authenticate (never fenced or hijacked!).
	if _, err := srv.identity.Authenticate(ctx, ownerLaunch.Token, 54321, 0); err != nil {
		t.Fatalf("owner-terminal agent token must NOT be fenced by RecoverStuckWakes, got err=%v", err)
	}
}

func TestRecoverStuckWakesRespectsCapAndDeduplicatesCapCard(t *testing.T) {
	srv, st := newSleepWakeTestServer(t)
	ctx := context.Background()
	_ = st.SetConfig(ctx, "max_live_agents", "1")

	rl := &sleepWakeRaceLauncher{}
	srv.SetLauncher(rl, "http://127.0.0.1:7901")

	// Live agent fills the 1/1 cap.
	agLive, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Live-One", Space: "work", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "online",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.setTerminal(agLive.ID, "t-live")

	// Sleeping agent hits cap twice -> must create at most 1 open cap:<id> inbox card, and RecoverStuckWakes must skip!
	agWait, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Waiting-Two", Space: "work", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.StartAgent(ctx, agWait.ID, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.StartAgent(ctx, agWait.ID, false, false); err != nil {
		t.Fatal(err)
	}
	if n := srv.RecoverStuckWakes(ctx, true); n != 0 {
		t.Fatalf("expected RecoverStuckWakes to skip at live cap, got %d", n)
	}

	openItems, _ := st.ListInbox("open")
	capCards := 0
	for _, it := range openItems {
		if it.RefID == "cap:"+agWait.ID {
			capCards++
		}
	}
	if capCards != 1 {
		t.Fatalf("expected exactly 1 open cap card for Waiting-Two, got %d", capCards)
	}
}

// Verifies the real hc-launch race window: MintLaunch has already set status='online'
// while Launch is still in flight (terminal_ref==""). A second waking message arriving
// in that window must wait on startMu, NOT skip with wake.skipped_no_terminal, result in
// exactly 1 launch, and have each message typed at most once with none left waiting.
func TestDeliverOrRecoverWaitsForInFlightLaunchWithoutSkippingSecondMessage(t *testing.T) {
	srv, st := newSleepWakeTestServer(t)
	ctx := context.Background()

	rl := &sleepWakeRaceLauncher{
		inLaunch:      make(chan struct{}),
		releaseLaunch: make(chan struct{}),
	}
	srv.SetLauncher(rl, "http://127.0.0.1:7901")

	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Launch-Race-Worker", Space: "work", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Send first waking message -> starts Launch and pauses inside rl.Launch (after MintLaunch set status='online').
	m1, err := srv.broker.Send(ctx, delivery.Message{
		FromAgentID: "user", FromName: "user", ToKind: "agent", ToRef: ag.ID,
		Text: "First waking message", Wake: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	d1Done := make(chan struct{})
	go func() {
		srv.deliverOrRecover(ag.ID, m1)
		close(d1Done)
	}()

	select {
	case <-rl.inLaunch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StartAgent to enter Launch")
	}

	// Confirm the exact race precondition: status is already "online" while terminal_ref is still "".
	if cur, err := st.GetAgent(ag.ID); err != nil || cur.Status != "online" {
		t.Fatalf("expected agent status='online' mid-launch, got %q err=%v", cur.Status, err)
	}
	if ref := srv.getTerminal(ag.ID); ref != "" {
		t.Fatalf("expected empty terminal_ref mid-launch, got %q", ref)
	}

	// 2. Send a second waking message while Launch is still in flight.
	m2, err := srv.broker.Send(ctx, delivery.Message{
		FromAgentID: "user", FromName: "user", ToKind: "agent", ToRef: ag.ID,
		Text: "Second waking message", Wake: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	d2Done := make(chan struct{})
	go func() {
		srv.deliverOrRecover(ag.ID, m2)
		close(d2Done)
	}()

	// Give goroutine 2 a moment to hit startMu.Lock() while Launch is held.
	time.Sleep(25 * time.Millisecond)

	// 3. Release Launch and wait for both deliverOrRecover goroutines to finish.
	close(rl.releaseLaunch)
	select {
	case <-d1Done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for m1 deliverOrRecover")
	}
	select {
	case <-d2Done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for m2 deliverOrRecover")
	}

	rl.mu.Lock()
	launched := append([]string(nil), rl.launchedRefs...)
	sent := append([]string(nil), rl.sentTo["t-new"]...)
	rl.mu.Unlock()

	if len(launched) != 1 || launched[0] != "t-new" {
		t.Fatalf("expected exactly 1 launch [t-new], got %v", launched)
	}
	joined := strings.Join(sent, "\n---\n")
	c1 := strings.Count(joined, "cb:"+m1.ID)
	c2 := strings.Count(joined, "cb:"+m2.ID)
	if c1 != 1 || c2 != 1 {
		t.Fatalf("expected each message typed exactly once (m1=%d, m2=%d), sends=%v", c1, c2, sent)
	}
}
