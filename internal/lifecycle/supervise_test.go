package lifecycle

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestHelperSupervisorChild is invoked as a subprocess by TestSuperviseRestartsAndCapturesStderr.
func TestHelperSupervisorChild(t *testing.T) {
	mode := os.Getenv("CREWBELL_TEST_CHILD_MODE")
	if mode == "" {
		return
	}
	marker := os.Getenv("CREWBELL_TEST_CHILD_MARKER")
	switch mode {
	case "crash_then_clean":
		if _, err := os.Stat(marker); os.IsNotExist(err) {
			_ = os.WriteFile(marker, []byte("crashed"), 0o600)
			fmt.Fprintln(os.Stderr, "simulated fatal crash in hub child")
			os.Exit(2)
		}
		os.Exit(0)
	case "clean":
		os.Exit(0)
	}
}

func TestSuperviseRestartsOnCrashAndCapturesStderr(t *testing.T) {
	home := t.TempDir()
	marker := filepath.Join(home, "crashed.once")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREWBELL_TEST_CHILD_MODE", "crash_then_clean")
	t.Setenv("CREWBELL_TEST_CHILD_MARKER", marker)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err = Supervise(ctx, SuperviseOptions{
		Home:           home,
		Port:           17901,
		ExePath:        exe,
		Args:           []string{"-test.run=^TestHelperSupervisorChild$"},
		InitialBackoff: 50 * time.Millisecond,
		MaxBackoff:     100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("expected clean exit after restart, got: %v", err)
	}

	stderrBytes, err := os.ReadFile(filepath.Join(home, StderrLogFileName))
	if err != nil {
		t.Fatalf("read hub-stderr.log: %v", err)
	}
	if !strings.Contains(string(stderrBytes), "simulated fatal crash in hub child") {
		t.Fatalf("expected stderr log to contain crash message, got: %q", string(stderrBytes))
	}

	evBytes, err := os.ReadFile(filepath.Join(home, "events.log"))
	if err != nil {
		t.Fatalf("read events.log: %v", err)
	}
	ev := string(evBytes)
	if !strings.Contains(ev, "hub.supervise.child_exit") || !strings.Contains(ev, "hub.supervise.restart_wait") || !strings.Contains(ev, "clean_exit") {
		t.Fatalf("expected supervisor crash/restart/clean_exit events in events.log, got:\n%s", ev)
	}
}
