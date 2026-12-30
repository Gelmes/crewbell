package openfolder

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/store"
)

func TestAttachDetachClearsOSC7501AndDoesNotReattach(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()

	dir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonDir, err := CanonicalDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = hub.st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Worker-One", Space: "work", Cwd: canonDir,
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	var attachCount atomic.Int32
	var waitedAsleep atomic.Bool
	yes := true

	res, err := Run(ctx, Options{
		Path:                 dir,
		BaseURL:              hub.ts.URL,
		HubKey:               hub.key,
		Out:                  &out,
		ErrOut:               &out,
		IsTTY:                &yes,
		AgentFilter:          "Worker-One",
		ReattachPollInterval: 20 * time.Millisecond,
		WaitTerminalUp:       func(context.Context, string) error { return nil },
		Attach: func(context.Context, string) error {
			attachCount.Add(1)
			return nil
		},
		// Terminal is still live after Attach returns => user detached with ctrl+\.
		CheckTerminalLive: func(context.Context, string) (bool, error) { return true, nil },
		WaitAsleepPrompt: func(context.Context) error {
			waitedAsleep.Store(true)
			return ErrCancelled
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Action != "attached" {
		t.Fatalf("expected Action=attached, got %q", res.Action)
	}
	if attachCount.Load() != 1 {
		t.Fatalf("expected 1 attach, got %d", attachCount.Load())
	}
	if waitedAsleep.Load() {
		t.Fatalf("ctrl+\\ detach must not enter asleep/reattach wait")
	}
	if !strings.Contains(out.String(), OSC7501Clear) {
		t.Fatalf("expected OSC 7501 clear sequence in output, got %q", out.String())
	}
	if strings.Contains(out.String(), "is asleep") {
		t.Fatalf("did not expect asleep message on ctrl+\\ detach, got %q", out.String())
	}
}

func TestAttachSleepShowsPromptAndEnterRestartsAndReattaches(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()

	dir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonDir, err := CanonicalDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	ag, err := hub.st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Worker-Two", Space: "work", Cwd: canonDir,
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	var mu sync.Mutex
	var attachedRefs []string
	liveRefs := map[string]bool{}
	yes := true

	res, err := Run(ctx, Options{
		Path:                 dir,
		BaseURL:              hub.ts.URL,
		HubKey:               hub.key,
		Out:                  &out,
		ErrOut:               &out,
		IsTTY:                &yes,
		AgentFilter:          "Worker-Two",
		ReattachPollInterval: 20 * time.Millisecond,
		WaitTerminalUp:       func(context.Context, string) error { return nil },
		Attach: func(c context.Context, ref string) error {
			mu.Lock()
			attachedRefs = append(attachedRefs, ref)
			n := len(attachedRefs)
			mu.Unlock()
			if n == 1 {
				// First session: agent goes to sleep and its terminal dies.
				_ = hub.srv.SleepAgent(c, ag.ID, "idle_sleep", "")
				mu.Lock()
				liveRefs[ref] = false
				mu.Unlock()
				return nil
			}
			// Second session: user detaches with ctrl+\ (terminal stays live).
			mu.Lock()
			liveRefs[ref] = true
			mu.Unlock()
			return nil
		},
		CheckTerminalLive: func(_ context.Context, ref string) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			return liveRefs[ref], nil
		},
		WaitAsleepPrompt: func(context.Context) error {
			// Simulate user pressing Enter to wake the agent again.
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(attachedRefs) != 2 {
		t.Fatalf("expected 2 attaches (initial + restart), got %v", attachedRefs)
	}
	if res.TerminalRef != attachedRefs[1] {
		t.Fatalf("expected final TerminalRef=%q, got %q", attachedRefs[1], res.TerminalRef)
	}
	gotOut := out.String()
	if !strings.Contains(gotOut, OSC7501Clear) {
		t.Fatalf("expected OSC 7501 clear sequence in output")
	}
	wantPrompt := "Worker-Two is asleep. Press Enter to start them again, or close this tab."
	if !strings.Contains(gotOut, wantPrompt) {
		t.Fatalf("expected asleep prompt %q in output, got:\n%s", wantPrompt, gotOut)
	}
}

func TestAttachSleepAutoReattachesWhenAgentStartsElsewhere(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()

	dir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonDir, err := CanonicalDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	ag, err := hub.st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Worker-Three", Space: "work", Cwd: canonDir,
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	var mu sync.Mutex
	var attachedRefs []string
	liveRefs := map[string]bool{}
	promptStarted := make(chan struct{})
	yes := true

	go func() {
		<-promptStarted
		// Another caller starts the agent while the tab is sitting at the asleep prompt.
		time.Sleep(40 * time.Millisecond)
		if _, err := hub.srv.StartAgent(context.Background(), ag.ID, false, false); err == nil {
			if cur, err := hub.st.GetAgent(ag.ID); err == nil && cur.TerminalRef != "" {
				mu.Lock()
				liveRefs[cur.TerminalRef] = true
				mu.Unlock()
			}
		}
	}()

	res, err := Run(ctx, Options{
		Path:                 dir,
		BaseURL:              hub.ts.URL,
		HubKey:               hub.key,
		Out:                  &out,
		ErrOut:               &out,
		IsTTY:                &yes,
		AgentFilter:          "Worker-Three",
		ReattachPollInterval: 20 * time.Millisecond,
		WaitTerminalUp:       func(context.Context, string) error { return nil },
		Attach: func(c context.Context, ref string) error {
			mu.Lock()
			attachedRefs = append(attachedRefs, ref)
			n := len(attachedRefs)
			mu.Unlock()
			if n == 1 {
				_ = hub.srv.SleepAgent(c, ag.ID, "idle_sleep", "")
				mu.Lock()
				liveRefs[ref] = false
				mu.Unlock()
				return nil
			}
			// Auto-reattached session ends via ctrl+\ detach.
			mu.Lock()
			liveRefs[ref] = true
			mu.Unlock()
			return nil
		},
		CheckTerminalLive: func(_ context.Context, ref string) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			return liveRefs[ref], nil
		},
		WaitAsleepPrompt: func(c context.Context) error {
			close(promptStarted)
			// User does not press Enter; wait until auto-reattach cancels c.
			<-c.Done()
			return c.Err()
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(attachedRefs) != 2 {
		t.Fatalf("expected auto-reattach (2 attaches), got %v", attachedRefs)
	}
	if res.TerminalRef != attachedRefs[1] {
		t.Fatalf("expected final TerminalRef=%q, got %q", attachedRefs[1], res.TerminalRef)
	}
	if !strings.Contains(out.String(), "Worker-Three started — re-attaching") {
		t.Fatalf("expected auto-reattach notice in output, got:\n%s", out.String())
	}
}

func TestAttachCheckLiveErrorRetriesAndLeavesCleanly(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()

	dir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonDir, err := CanonicalDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = hub.st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Worker-Four", Space: "work", Cwd: canonDir,
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	var checkCalls atomic.Int32
	var waitedAsleep atomic.Bool
	yes := true

	res, err := Run(ctx, Options{
		Path:                 dir,
		BaseURL:              hub.ts.URL,
		HubKey:               hub.key,
		Out:                  &out,
		ErrOut:               &out,
		IsTTY:                &yes,
		AgentFilter:          "Worker-Four",
		ReattachPollInterval: 20 * time.Millisecond,
		WaitTerminalUp:       func(context.Context, string) error { return nil },
		Attach:               func(context.Context, string) error { return nil },
		CheckTerminalLive: func(context.Context, string) (bool, error) {
			checkCalls.Add(1)
			return false, errors.New("hc get timed out")
		},
		WaitAsleepPrompt: func(context.Context) error {
			waitedAsleep.Store(true)
			return ErrCancelled
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Action != "attached" {
		t.Fatalf("expected Action=attached, got %q", res.Action)
	}
	if checkCalls.Load() != 2 {
		t.Fatalf("expected CheckTerminalLive to be retried once (2 calls), got %d", checkCalls.Load())
	}
	if waitedAsleep.Load() {
		t.Fatalf("persistent hc get error must leave cleanly, not enter asleep/reattach loop")
	}
	if strings.Contains(out.String(), "is asleep") {
		t.Fatalf("did not expect asleep prompt on hc get error, got %q", out.String())
	}
}

func TestIsHCTerminalLiveNotFoundShowsAsleepPrompt(t *testing.T) {
	// Create a fake hc executable that answers exit 3 with not_found JSON (as hc does after hc kill + hc rm).
	binDir := t.TempDir()
	var fakeHC string
	if runtime.GOOS == "windows" {
		fakeHC = filepath.Join(binDir, "fake-hc.cmd")
		script := "@echo off\r\nif \"%1\"==\"get\" (\r\n  if \"%2\"==\"t-live-title\" (\r\n    echo {\"state\":\"live\",\"title\":\"fix no terminal found bug\"}\r\n    exit /b 0\r\n  )\r\n  echo {\"error\":{\"kind\":\"not_found\",\"message\":\"no terminal %2\"}}\r\n  exit /b 3\r\n)\r\nexit /b 0\r\n"
		if err := os.WriteFile(fakeHC, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	} else {
		fakeHC = filepath.Join(binDir, "fake-hc.sh")
		script := "#!/bin/sh\nif [ \"$1\" = \"get\" ]; then\n  if [ \"$2\" = \"t-live-title\" ]; then\n    echo '{\"state\":\"live\",\"title\":\"fix no terminal found bug\"}'\n    exit 0\n  fi\n  echo '{\"error\":{\"kind\":\"not_found\",\"message\":\"no terminal '\"$2\"'\"}}'\n  exit 3\nfi\nexit 0\n"
		if err := os.WriteFile(fakeHC, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Direct check: real isHCTerminalLive must return (false, nil) for not_found (NOT an error),
	// and (true, nil) for a live terminal even when its title contains "no terminal ".
	liveTitle, err := isHCTerminalLive(context.Background(), fakeHC, "t-live-title")
	if err != nil || !liveTitle {
		t.Fatalf("expected live=true, err=nil for live terminal with 'no terminal ' in title, got live=%v err=%v", liveTitle, err)
	}
	live, err := isHCTerminalLive(context.Background(), fakeHC, "t99")
	if err != nil {
		t.Fatalf("expected nil error for not_found, got err=%v", err)
	}
	if live {
		t.Fatalf("expected live=false for not_found")
	}

	// 2. Full Run flow using the real isHCTerminalLive (via CheckTerminalLive calling it directly).
	hub := newScratchHub(t)
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonDir, err := CanonicalDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	ag, err := hub.st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Worker-NotFound", Space: "work", Cwd: canonDir,
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	var prompted atomic.Bool
	yes := true

	_, err = Run(ctx, Options{
		Path:                 dir,
		BaseURL:              hub.ts.URL,
		HubKey:               hub.key,
		HCPath:               fakeHC,
		Out:                  &out,
		ErrOut:               &out,
		IsTTY:                &yes,
		AgentFilter:          "Worker-NotFound",
		ReattachPollInterval: 20 * time.Millisecond,
		WaitTerminalUp:       func(context.Context, string) error { return nil },
		Attach: func(c context.Context, _ string) error {
			_ = hub.srv.SleepAgent(c, ag.ID, "owner_sleep", "")
			return nil
		},
		CheckTerminalLive: func(c context.Context, ref string) (bool, error) {
			return isHCTerminalLive(c, fakeHC, ref)
		},
		WaitAsleepPrompt: func(context.Context) error {
			prompted.Store(true)
			return ErrCancelled
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !prompted.Load() {
		t.Fatalf("expected asleep prompt to be shown when hc get returns not_found, output:\n%s", out.String())
	}
	want := "Worker-NotFound is asleep. Press Enter to start them again, or close this tab."
	if !strings.Contains(out.String(), want) {
		t.Fatalf("expected %q in output, got:\n%s", want, out.String())
	}
}
