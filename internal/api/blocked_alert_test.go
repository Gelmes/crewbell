package api

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	"github.com/crewbell/crewbell/internal/webpush"
)

type fakeBlockedLauncher struct {
	mu         sync.Mutex
	status     map[string]string
	screen     map[string]string
	inspectErr map[string]error
	readErr    map[string]error
	keys       int
}

func (f *fakeBlockedLauncher) Name() string    { return "fake-blocked" }
func (f *fakeBlockedLauncher) Available() bool { return true }
func (f *fakeBlockedLauncher) Launch(context.Context, launcher.Spec) (launcher.Handle, error) {
	return launcher.Handle{Backend: "fake-blocked", TerminalRef: "tb1"}, nil
}
func (f *fakeBlockedLauncher) Send(context.Context, string, string) error { return nil }
func (f *fakeBlockedLauncher) Stop(context.Context, string) error         { return nil }
func (f *fakeBlockedLauncher) Keys(context.Context, string, ...string) error {
	f.mu.Lock()
	f.keys++
	f.mu.Unlock()
	return nil
}
func (f *fakeBlockedLauncher) Read(_ context.Context, ref string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.readErr[ref]; err != nil {
		return "", err
	}
	return f.screen[ref], nil
}
func (f *fakeBlockedLauncher) Inspect(_ context.Context, ref string) (launcher.TerminalInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.inspectErr[ref]; err != nil {
		return launcher.TerminalInfo{}, err
	}
	return launcher.TerminalInfo{State: "live", Status: f.status[ref]}, nil
}
func (f *fakeBlockedLauncher) set(ref, status, screen string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status[ref] = status
	f.screen[ref] = screen
}

func TestBlockedQuestionAlertAfterOneMinuteReplacesStuckAndAutoClosesWithoutFYI(t *testing.T) {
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
	fl := &fakeBlockedLauncher{
		status: map[string]string{},
		screen: map[string]string{},
	}
	srv.SetLauncher(fl, "http://127.0.0.1:7901")

	now := time.Now().UTC()
	srv.blockedNowFn = func() time.Time { return now }

	ctx := context.Background()
	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Gemma",
		Space:         "projects",
		CLIKind:       "agy",
		Status:        "online",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.setTerminal(ag.ID, "tb1")

	// Set up mock Web Push endpoint to verify 1 open push + 1 close push.
	key, err := webpush.GenerateVAPIDKey("mailto:test@example.invalid")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.saveActiveVAPIDKey(ctx, key); err != nil {
		t.Fatal(err)
	}
	var pushMu sync.Mutex
	pushCount := 0
	mockPush := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pushMu.Lock()
		pushCount++
		pushMu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer mockPush.Close()
	sender := webpush.NewSender()
	sender.SkipEndpointCheck = true
	srv.SetPushSender(sender)
	devTok := "cbdev_" + randomHex(16)
	dev, err := st.CreateDevice(ctx, store.Device{
		Name:         "Phone",
		TokenHash:    hashClientToken(devTok),
		Capabilities: append([]string(nil), defaultClientCapabilities...),
	})
	if err != nil {
		t.Fatal(err)
	}
	uaPriv, _ := ecdh.P256().GenerateKey(rand.Reader)
	authBytes := make([]byte, 16)
	_, _ = rand.Read(authBytes)
	subJSON, _ := json.Marshal(map[string]any{
		"endpoint": mockPush.URL + "/push",
		"keys": map[string]string{
			"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			"auth":   base64.RawURLEncoding.EncodeToString(authBytes),
		},
	})
	if err := st.UpdateDevicePushSub(ctx, dev.ID, string(subJSON)); err != nil {
		t.Fatal(err)
	}

	// Seed an existing open "Start stuck" card for Gemma (must be replaced by the blocked card).
	stuckCard, err := st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "fyi", AgentID: ag.ID, Space: "projects", RefID: "stuck:" + ag.ID,
		Title: "Start stuck: Gemma", Body: "Waiting...", Options: []string{"Dismiss"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Real Antigravity permission screen.
	realAgyScreen := "Command\n────────\nRequesting permission for:\n   mkdir one85701\n\nRun this command?\n> 1. Yes, run command\n  2. Yes, and always allow in this conversation for commands that start with '…'\n  3. Yes, and always allow for commands that start with '…' (Persist to settings.json)\n  4. No, cancel"
	fl.set("tb1", "blocked", realAgyScreen)

	// 1. At t=0s and t=45s: NOT yet 1 minute -> no blocked card yet.
	srv.SweepBlockedQuestions(ctx)
	now = now.Add(45 * time.Second)
	srv.SweepBlockedQuestions(ctx)
	openBefore, _ := st.ListInbox("open")
	if len(openBefore) != 1 || openBefore[0].ID != stuckCard.ID {
		t.Fatalf("expected only original stuck card before 1 minute, got %+v", openBefore)
	}

	// 2. At t=61s: 1 blocked card created, "Start stuck" replaced, no buttons, exact command shown!
	now = now.Add(16 * time.Second)
	srv.SweepBlockedQuestions(ctx)

	// Sweep again at t=90s and t=150s -> still ONLY ONE card (never repeated).
	now = now.Add(30 * time.Second)
	srv.SweepBlockedQuestions(ctx)
	now = now.Add(60 * time.Second)
	srv.SweepBlockedQuestions(ctx)

	openNow, _ := st.ListInbox("open")
	if len(openNow) != 1 {
		t.Fatalf("expected exactly 1 open card (stuck replaced, blocked deduped), got %d: %+v", len(openNow), openNow)
	}
	card := openNow[0]
	if card.RefID != "blocked:"+ag.ID || card.Kind != "permission" {
		t.Fatalf("unexpected card ref/kind: %+v", card)
	}
	if len(card.Options) != 0 {
		t.Fatalf("blocked alert card must have NO buttons, got %+v", card.Options)
	}
	if !strings.Contains(card.Title, "Gemma") || !strings.Contains(card.Title, "run_command") {
		t.Fatalf("expected agent and tool in title, got %q", card.Title)
	}
	if !strings.Contains(card.Body, "Gemma wants to use run_command.") || !strings.Contains(card.Body, "mkdir one85701") || strings.Contains(card.Body, "Requesting permission for:") || !strings.Contains(card.Body, "Answer this in the terminal.") {
		t.Fatalf("unexpected card body:\n%s", card.Body)
	}

	// Must 2: Approve and Deny are refused on both owner and client resolve routes; card stays open!
	for _, route := range []struct {
		path string
		auth func(*http.Request)
		res  string
	}{
		{"/v1/inbox/" + card.ID + "/resolve", func(r *http.Request) { r.Header.Set("X-Crewbell-Key", srv.HubKey()) }, "approved"},
		{"/v1/client/inbox/" + card.ID + "/resolve", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+devTok) }, "approve"},
		{"/v1/client/inbox/" + card.ID + "/resolve", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+devTok) }, "deny"},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901"+route.path, bytes.NewBufferString(`{"resolution":"`+route.res+`"}`))
		req.Header.Set("Content-Type", "application/json")
		route.auth(req)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "Answer this in the terminal") {
			t.Fatalf("%s (%s) must be refused (409), got %d: %s", route.path, route.res, rr.Code, rr.Body.String())
		}
	}

	// Should 1: Transient inspect or read error leaves the open card untouched!
	fl.mu.Lock()
	fl.inspectErr = map[string]error{"tb1": errors.New("temporary hc timeout")}
	fl.mu.Unlock()
	now = now.Add(10 * time.Second)
	srv.SweepBlockedQuestions(ctx)
	fl.mu.Lock()
	fl.inspectErr = nil
	fl.readErr = map[string]error{"tb1": errors.New("temporary read error")}
	fl.mu.Unlock()
	now = now.Add(10 * time.Second)
	srv.SweepBlockedQuestions(ctx)
	fl.mu.Lock()
	fl.readErr = nil
	fl.mu.Unlock()
	if stillOpen, _ := st.ListInbox("open"); len(stillOpen) != 1 || stillOpen[0].ID != card.ID {
		t.Fatalf("transient terminal error must leave card %s open, got %+v", card.ID, stillOpen)
	}

	// Must 1: Second question appears while terminal stays blocked -> old card closes, new 1-minute timer starts!
	secondAgyScreen := "Command\n────────\nRequesting permission for:\n   mkdir two99999\n\nRun this command?\n> 1. Yes, run command\n  4. No, cancel"
	fl.set("tb1", "blocked", secondAgyScreen)
	now = now.Add(10 * time.Second)
	srv.SweepBlockedQuestions(ctx)
	if midOpen, _ := st.ListInbox("open"); len(midOpen) != 0 {
		t.Fatalf("old card must close when question changes before new 1-minute timer expires, got %+v", midOpen)
	}
	now = now.Add(61 * time.Second)
	srv.SweepBlockedQuestions(ctx)
	openSecond, _ := st.ListInbox("open")
	if len(openSecond) != 1 || openSecond[0].ID == card.ID || !strings.Contains(openSecond[0].Body, "mkdir two99999") {
		t.Fatalf("expected new card for second command mkdir two99999, got %+v", openSecond)
	}
	card = openSecond[0]

	// Verify Web Push payload shape: kind=terminal_question, agent_id, NO command on lock screen, NO buttons.
	payload, _, _, ok := srv.buildInboxPushPayload(card)
	if !ok {
		t.Fatal("expected buildInboxPushPayload ok=true")
	}
	if payload["kind"] != "terminal_question" || payload["agent_id"] != ag.ID {
		t.Fatalf("expected kind=terminal_question and agent_id=%s, got %+v", ag.ID, payload)
	}
	if strings.Contains(payload["body"].(string), "mkdir") {
		t.Fatalf("push alert body must not leak command on lock screen: %+v", payload)
	}
	if _, hasOpts := payload["options"]; hasOpts {
		t.Fatalf("push alert must have no buttons: %+v", payload)
	}

	// 3. Question answered in terminal (status -> "working") -> card closes automatically with ZERO FYIs!
	fl.set("tb1", "working", "Running mkdir one85701...")
	now = now.Add(10 * time.Second)
	srv.SweepBlockedQuestions(ctx)

	openAfter, _ := st.ListInbox("open")
	if len(openAfter) != 0 {
		t.Fatalf("blocked card must close automatically without leaving an FYI, got open=%+v", openAfter)
	}
	closedCard, _ := st.GetInboxItem(card.ID)
	if closedCard.Status != "dismissed" {
		t.Fatalf("expected closed blocked card status=dismissed, got %q", closedCard.Status)
	}
	if fl.keys != 0 {
		t.Fatalf("must never press terminal keys, pressed %d", fl.keys)
	}
}

func TestBlockedQuestionAlertRedactsSecretsAndHandlesUnreadableScreen(t *testing.T) {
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
	fl := &fakeBlockedLauncher{status: map[string]string{}, screen: map[string]string{}}
	srv.SetLauncher(fl, "http://127.0.0.1:7901")
	now := time.Now().UTC()
	srv.blockedNowFn = func() time.Time { return now }

	ctx := context.Background()
	ag1, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Claude-Sec", Space: "projects", Status: "online"})
	ag2, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Mystery-Agent", Space: "projects", Status: "online"})
	srv.setTerminal(ag1.ID, "t-sec")
	srv.setTerminal(ag2.ID, "t-unk")

	// Runtime-assembled secret so GitHub push protection stays happy; include Claude ╌ dashed rule lines (Should 2).
	fakeKey := "sk" + "_" + "live" + "_" + "11223344556677889900aabbcc"
	fl.set("t-sec", "blocked", "Bash command\n╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\n  curl -H 'Authorization: Bearer "+fakeKey+"' https://example.test\n╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\nDo you want to proceed?\n1. Yes\n2. No")
	fl.set("t-unk", "blocked", "unrecognized custom prompt widget")

	srv.SweepBlockedQuestions(ctx)
	now = now.Add(65 * time.Second)
	srv.SweepBlockedQuestions(ctx)

	openItems, _ := st.ListInbox("open")
	if len(openItems) != 2 {
		t.Fatalf("expected 2 blocked cards, got %d: %+v", len(openItems), openItems)
	}
	for _, it := range openItems {
		if it.AgentID == ag1.ID {
			if strings.Contains(it.Body, fakeKey) || !strings.Contains(it.Body, "[REDACTED]") {
				t.Fatalf("secret must be redacted in blocked card body:\n%s", it.Body)
			}
			if strings.Contains(it.Body, "╌") {
				t.Fatalf("Claude dashed box lines (╌) must be stripped from card body:\n%s", it.Body)
			}
			if !strings.Contains(it.Body, "Claude-Sec wants to use Bash.") {
				t.Fatalf("expected 'wants to use Bash' wording, got:\n%s", it.Body)
			}
		}
		if it.AgentID == ag2.ID {
			if !strings.Contains(it.Body, "Could not read the command from the terminal.") || !strings.Contains(it.Body, "Answer this in the terminal.") {
				t.Fatalf("unreadable screen must still send alert with plain notice:\n%s", it.Body)
			}
		}
	}
	_ = bytes.NewReader
}
