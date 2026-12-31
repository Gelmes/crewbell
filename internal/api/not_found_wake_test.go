package api

import (
	"context"
	"encoding/json"
	"os"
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

func TestLiveTerminalWithNoTerminalTextIsWokenAndOnlineMissingRefAdoptsOrLogs(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	evDir := t.TempDir()
	log, err := events.Open(evDir)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	srv := New(st, log)
	ctx := context.Background()

	projDir := t.TempDir()
	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Tricky-Title", Space: "work", Cwd: projDir,
		CLIKind: "claude", RunStyle: "workday", Status: "online",
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var launchCount int
	var sent []string

	livePayload, _ := json.Marshal(map[string]any{
		"address": "t10d",
		"state":   "live",
		"name":    "tricky-title-no-terminal-not_found",
		"title":   `fix "no terminal " and "not_found" wake bug`,
		"cwd":     projDir,
		"argv":    []string{"crewbell", "exec", "CREWBELL_AGENT=" + ag.ID, "--", "claude"},
		"labels":  map[string]string{"crewbell.agent": ag.ID},
		"status":  map[string]any{"state": "idle", "msg": `last msg mentioned no terminal and "not_found"`},
	})

	hb := &launcher.HerdrBackend{
		HCPath:     "/bin/hc",
		ClaudePath: "/bin/claude",
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(args) >= 1 {
				switch args[0] {
				case "run":
					launchCount++
					return []byte(`{"address":"t-dup"}`), nil
				case "get":
					if len(args) >= 2 && (args[1] == "t10d" || args[1] == "tricky-title") {
						return livePayload, nil
					}
					return []byte(`{"error":{"kind":"not_found","message":"no terminal"}}`), os.ErrNotExist
				case "send":
					sent = append(sent, args[len(args)-1])
					return nil, nil
				}
			}
			return nil, nil
		},
	}
	srv.SetLauncher(hb, "http://127.0.0.1:7901")

	// Case 1: Live terminal whose title/name/status.msg contain "no terminal " and "not_found"
	// must be woken on t10d and NEVER launched a second time.
	srv.setTerminal(ag.ID, "t10d")
	msg1, err := srv.broker.Send(ctx, delivery.Message{
		FromAgentID: "user", FromName: "user",
		ToKind: "agent", ToRef: ag.ID,
		Text: "First wake message", Wake: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.deliverOrRecover(ag.ID, msg1)

	mu.Lock()
	c1Launches, c1Sent := launchCount, len(sent)
	mu.Unlock()
	if c1Launches != 0 || c1Sent != 1 {
		t.Fatalf("expected 0 launches and 1 send on t10d, got launches=%d sent=%d", c1Launches, c1Sent)
	}

	// Case 2: Agent is online with empty terminal_ref (e.g. lost ref after restart),
	// but its owned live Herdr terminal t10d still exists -> deliverOrRecover adopts t10d and wakes it!
	srv.setTerminal(ag.ID, "")
	msg2, err := srv.broker.Send(ctx, delivery.Message{
		FromAgentID: "user", FromName: "user",
		ToKind: "agent", ToRef: ag.ID,
		Text: "Second wake after lost terminal_ref", Wake: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.deliverOrRecover(ag.ID, msg2)

	mu.Lock()
	c2Launches, c2Sent := launchCount, len(sent)
	mu.Unlock()
	if c2Launches != 0 || c2Sent != 2 {
		t.Fatalf("expected adopt t10d (0 launches, 2 total sends), got launches=%d sent=%d", c2Launches, c2Sent)
	}
	if ref := srv.getTerminal(ag.ID); ref != "t10d" {
		t.Fatalf("expected terminal_ref re-adopted as t10d, got %q", ref)
	}

	// Case 3: Owner-terminal agent (online, empty terminal_ref, NO Herdr terminal) ->
	// must NOT launch a second copy and MUST log wake.skipped_no_terminal in events.log!
	agOwner, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Owner-Own-Tab", Space: "work", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "online",
	})
	if err != nil {
		t.Fatal(err)
	}
	msg3, err := srv.broker.Send(ctx, delivery.Message{
		FromAgentID: "user", FromName: "user",
		ToKind: "agent", ToRef: agOwner.ID,
		Text: "Message to owner-terminal agent", Wake: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.deliverOrRecover(agOwner.ID, msg3)

	mu.Lock()
	c3Launches := launchCount
	mu.Unlock()
	if c3Launches != 0 {
		t.Fatalf("must NOT launch a second copy for owner-terminal agent, got launches=%d", c3Launches)
	}
	time.Sleep(20 * time.Millisecond)
	logBytes, err := os.ReadFile(filepath.Join(evDir, "events.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logBytes), "wake.skipped_no_terminal") {
		t.Fatalf("expected wake.skipped_no_terminal in events.log, got:\n%s", string(logBytes))
	}
}
