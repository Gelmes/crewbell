package launcher

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestHerdrBuildArgvClaudeAndAgy(t *testing.T) {
	h := &HerdrBackend{
		HCPath:     "/bin/hc",
		ClaudePath: "/bin/claude",
		AgyPath:    "/bin/agy",
		RunCmd: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte(`{"address":"t99"}`), nil
		},
	}

	// Claude launch
	sp := Spec{
		AgentID: "a1", Name: "api", Space: "acme", Dir: "/projects/acme/api",
		CLIKind: "claude", Token: "tok_a1_g1_abc", BaseURL: "http://127.0.0.1:7900", CrewbellEx: "/bin/crewbell",
	}
	argv, err := h.BuildArgv(sp)
	if err != nil {
		t.Fatalf("claude BuildArgv: %v", err)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{"--bg", "--json", "--no-parent", "--outlive-parent", "--no-notify", "--name api", "crewbell.agent=a1", "CREWBELL_TOKEN=tok_a1_g1_abc", "/bin/claude"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in argv: %s", want, joined)
		}
	}

	// agy resumed launch
	sp.CLIKind = "agy"
	sp.ResumeID = "agy-1111-2222"
	handle, err := h.Launch(context.Background(), sp)
	if err != nil || handle.TerminalRef != "t99" {
		t.Fatalf("agy Launch failed: handle=%+v err=%v", handle, err)
	}
	cmdStr := strings.Join(handle.Command, " ")
	if !strings.Contains(cmdStr, "/bin/agy --no-server --conversation 1111-2222") {
		t.Fatalf("unexpected agy command: %s", cmdStr)
	}
	if strings.Contains(cmdStr, "--dangerously-skip-permissions") {
		t.Fatalf("default ask mode should not pass --dangerously-skip-permissions: %s", cmdStr)
	}

	// Full auto permission mode for agy and claude
	sp.PermissionMode = "full_auto"
	agyFull, err := h.BuildArgv(sp)
	if err != nil {
		t.Fatalf("agy full_auto BuildArgv: %v", err)
	}
	if !strings.Contains(strings.Join(agyFull, " "), "/bin/agy --no-server --dangerously-skip-permissions --conversation 1111-2222") {
		t.Fatalf("expected agy full_auto flag, got: %s", strings.Join(agyFull, " "))
	}

	sp.CLIKind = "claude"
	sp.ResumeID = ""
	claudeFull, err := h.BuildArgv(sp)
	if err != nil {
		t.Fatalf("claude full_auto BuildArgv: %v", err)
	}
	if !strings.Contains(strings.Join(claudeFull, " "), "/bin/claude --dangerously-skip-permissions") {
		t.Fatalf("expected claude full_auto flag, got: %s", strings.Join(claudeFull, " "))
	}
}

func TestHerdrSendWaitsUntilIdle(t *testing.T) {
	polls := 0
	sent := false
	h := &HerdrBackend{
		HCPath: "/bin/hc",
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "get" {
				polls++
				if polls < 2 {
					return []byte(`{"state":"live","status":{"state":"working"}}`), nil
				}
				return []byte(`{"state":"live","status":{"state":"idle"}}`), nil
			}
			if len(args) >= 3 && args[0] == "send" {
				sent = true
				return []byte(`{"started":true}`), nil
			}
			return nil, nil
		},
	}
	if err := h.Send(context.Background(), "t99", "hello"); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if polls != 2 || !sent {
		t.Fatalf("expected 2 readiness polls before send, got polls=%d sent=%v", polls, sent)
	}
}

func TestHerdrSendDoesNotTypeWhenNotReadyOnTimeout(t *testing.T) {
	sent := false
	h := &HerdrBackend{
		HCPath: "/bin/hc",
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "get" {
				return []byte(`{"state":"live","status":{"state":"starting"}}`), nil
			}
			if len(args) >= 1 && args[0] == "send" {
				sent = true
				return []byte(`{"started":true}`), nil
			}
			return nil, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	err := h.Send(ctx, "t4m", "hello")
	if err == nil {
		t.Fatalf("expected Send to return an error when terminal never becomes ready")
	}
	if sent {
		t.Fatalf("Send must NEVER type into an unready terminal after readiness timeout")
	}
}

func TestHerdrSendTreatsShellStillRunningAsReady(t *testing.T) {
	var sendArgs []string
	h := &HerdrBackend{
		HCPath: "/bin/hc",
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "get" {
				return []byte(`{"state":"live","status":{"app":"claude-code","state":"working","msg":"1 shell still running"}}`), nil
			}
			if len(args) >= 1 && args[0] == "send" {
				sendArgs = append([]string(nil), args...)
				return []byte(`{"started":true}`), nil
			}
			return nil, nil
		},
	}
	if err := h.Send(context.Background(), "t4d", "hello Marie"); err != nil {
		t.Fatalf("expected '1 shell still running' to be treated as ready, got err: %v", err)
	}
	if len(sendArgs) == 0 {
		t.Fatalf("expected hc send to be called")
	}
	// Must NOT pass --if idle (hc reports state=working) and must NOT pass --force.
	joined := strings.Join(sendArgs, " ")
	if strings.Contains(joined, "--if") || strings.Contains(joined, "--force") {
		t.Fatalf("unexpected flags for shell_running send: %s", joined)
	}
	if !strings.Contains(joined, "t4d hello Marie") {
		t.Fatalf("unexpected send args: %s", joined)
	}
}

func TestIsShellStillRunningReadyStrictMatch(t *testing.T) {
	for _, msg := range []string{
		"1 shell still running",
		"2 shells still running",
		"12 shells still running",
		"  1 shell still running  ",
	} {
		if !IsShellStillRunningReady("working", msg) {
			t.Fatalf("expected working+%q to be ready", msg)
		}
		if IsShellStillRunningReady("starting", msg) || IsShellStillRunningReady("blocked", msg) {
			t.Fatalf("expected non-working status with %q NOT to be ready", msg)
		}
	}

	// Free-text tool call descriptions containing "shell" and "running" must NEVER count as ready.
	for _, midTurnMsg := range []string{
		"Checking whether the PowerShell job is still running",
		"Running shell tests",
		"Run PowerShell script for running totals",
		"1 shell still running while editing files",
		"Waiting on 1 shell still running",
		"shell still running",
		"",
	} {
		if IsShellStillRunningReady("working", midTurnMsg) {
			t.Fatalf("mid-turn description %q must NOT count as ready", midTurnMsg)
		}
	}

	// End-to-end WaitReady must NOT return ready for mid-turn tool descriptions.
	for _, midTurnMsg := range []string{
		"Checking whether the PowerShell job is still running",
		"Running shell tests",
		"Run PowerShell script for running totals",
	} {
		sent := false
		h := &HerdrBackend{
			HCPath: "/bin/hc",
			RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) >= 2 && args[0] == "get" {
					return []byte(`{"state":"live","status":{"app":"claude-code","state":"working","msg":"` + midTurnMsg + `"}}`), nil
				}
				if len(args) >= 1 && args[0] == "send" {
					sent = true
				}
				return nil, nil
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		err := h.Send(ctx, "t4d", "hello")
		cancel()
		if err == nil || sent {
			t.Fatalf("Send must not type during mid-turn msg %q (err=%v sent=%v)", midTurnMsg, err, sent)
		}
	}
}

func TestIsHCNotFoundIgnoresTitleNameAndStatusMsgOnSuccess(t *testing.T) {
	liveJSON := []byte(`{"address":"t10d","state":"live","name":"fix-no-terminal-not_found","title":"handle no terminal and \"not_found\" errors","status":{"state":"idle","msg":"checked no terminal found and not_found"}}`)
	notFoundJSON := []byte(`{"error":{"kind":"not_found","message":"no terminal \"t99\""}}`)

	h := &HerdrBackend{
		HCPath: "/bin/hc",
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "get" {
				if args[1] == "t99" {
					return notFoundJSON, errors.New("exit status 3")
				}
				return liveJSON, nil
			}
			if len(args) >= 1 && args[0] == "send" {
				return nil, nil
			}
			return nil, nil
		},
	}

	// 1. Inspect must see live, NOT ErrTerminalNotFound.
	ti, err := h.Inspect(context.Background(), "t10d")
	if err != nil || ti.State != "live" || ti.Status != "idle" {
		t.Fatalf("Inspect falsely rejected live terminal with 'no terminal '/'not_found' in metadata: ti=%+v err=%v", ti, err)
	}

	// 2. FindByName must find t10d as live.
	fInfo, addr, err := h.FindByName(context.Background(), "fix-no-terminal-not_found")
	if err != nil || addr != "t10d" || fInfo.State != "live" {
		t.Fatalf("FindByName failed on live terminal with 'no terminal '/'not_found' in metadata: info=%+v addr=%q err=%v", fInfo, addr, err)
	}

	// 3. Send (WaitReady + SendReady) must succeed without ErrTerminalNotFound.
	if err := h.Send(context.Background(), "t10d", "wake up"); err != nil {
		t.Fatalf("Send failed on live terminal with 'no terminal '/'not_found' in metadata: %v", err)
	}

	// 4. Genuine missing terminal (exit 3 + error.kind=not_found) still returns ErrTerminalNotFound.
	if _, err := h.Inspect(context.Background(), "t99"); !errors.Is(err, ErrTerminalNotFound) {
		t.Fatalf("expected ErrTerminalNotFound for t99, got %v", err)
	}
}
