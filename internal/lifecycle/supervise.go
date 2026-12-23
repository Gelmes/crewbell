package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/crewbell/crewbell/internal/events"
)

const StderrLogFileName = "hub-stderr.log"

const maxStderrLogBytes = 5 * 1024 * 1024 // 5 MiB rotation

// SuperviseOptions configures the restart-loop supervisor around `crewbell serve`.
type SuperviseOptions struct {
	Home           string
	Port           int
	ExePath        string
	Args           []string      // defaults to ["serve", "--port", <port>, "--home", <home>]
	InitialBackoff time.Duration // defaults to 1s
	MaxBackoff     time.Duration // defaults to 30s
	StableUptime   time.Duration // uptime after which backoff resets; defaults to 30s
	MaxRestarts    int           // 0 = unlimited (used in tests)
	Logger         *events.Logger
	ConfigureCmd   func(*exec.Cmd) // optional platform-specific cmd setup (e.g. HideWindow)
}

// Supervise runs `crewbell serve` in a restart loop, capturing stderr to <home>/hub-stderr.log
// and recording child starts/exits in events.log.
// A clean exit (code 0, e.g. via `crewbell stop` / `/v1/shutdown`) exits the supervisor cleanly.
// Non-zero exits restart with exponential backoff unless another live hub already owns hub.lock.
func Supervise(ctx context.Context, o SuperviseOptions) error {
	if o.Home == "" {
		return errors.New("supervise: home directory is required")
	}
	if err := os.MkdirAll(o.Home, 0o700); err != nil {
		return fmt.Errorf("supervise: create home: %w", err)
	}
	if o.InitialBackoff <= 0 {
		o.InitialBackoff = 1 * time.Second
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = 30 * time.Second
	}
	if o.StableUptime <= 0 {
		o.StableUptime = 30 * time.Second
	}
	args := o.Args
	if len(args) == 0 {
		args = []string{"serve", "--port", fmt.Sprint(o.Port), "--home", o.Home}
	}
	log := o.Logger
	if log == nil {
		var err error
		log, err = events.Open(o.Home)
		if err != nil {
			return fmt.Errorf("supervise: open event log: %w", err)
		}
		defer log.Close()
	}

	backoff := o.InitialBackoff
	restarts := 0
	log.Info("hub.supervise.start", "port", o.Port, "pid", os.Getpid())
	defer log.Info("hub.supervise.stop", "port", o.Port, "pid", os.Getpid())

	for {
		if ctx.Err() != nil {
			return nil
		}
		stderrFile, err := openStderrLog(o.Home)
		if err != nil {
			log.Error("hub.supervise.stderr_open_failed", "error", err.Error())
		}
		if stderrFile != nil {
			_, _ = fmt.Fprintf(stderrFile, "\n--- crewbell supervise launch %s (port=%d, supervisor_pid=%d) ---\n",
				time.Now().UTC().Format(time.RFC3339), o.Port, os.Getpid())
		}

		cmd := exec.CommandContext(ctx, o.ExePath, args...)
		cmd.Env = append(os.Environ(), "CREWBELL_SUPERVISED=1")
		if stderrFile != nil {
			cmd.Stderr = stderrFile
		}
		if o.ConfigureCmd != nil {
			o.ConfigureCmd(cmd)
		}

		started := time.Now()
		if err := cmd.Start(); err != nil {
			if stderrFile != nil {
				_ = stderrFile.Close()
			}
			log.Error("hub.supervise.spawn_failed", "error", err.Error())
			return err
		}
		childPID := cmd.Process.Pid
		log.Info("hub.supervise.child_start", "child_pid", childPID, "port", o.Port)

		waitErr := cmd.Wait()
		uptime := time.Since(started)
		if stderrFile != nil {
			_ = stderrFile.Close()
		}

		if ctx.Err() != nil {
			log.Info("hub.supervise.child_exit", "child_pid", childPID, "reason", "supervisor_cancelled", "uptime_s", int(uptime.Seconds()))
			return nil
		}
		if waitErr == nil {
			log.Info("hub.supervise.child_exit", "child_pid", childPID, "exit_code", 0, "reason", "clean_exit", "uptime_s", int(uptime.Seconds()))
			return nil
		}

		exitCode := -1
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			exitCode = ee.ExitCode()
		}
		log.Error("hub.supervise.child_exit", "child_pid", childPID, "exit_code", exitCode, "error", waitErr.Error(), "uptime_s", int(uptime.Seconds()))

		// Do not spin-loop if another live hub owns hub.lock.
		if st, _ := InspectHubLock(o.Home); st.Present && st.Alive && st.Info.PID != childPID {
			log.Warn("hub.supervise.abort", "reason", "lock_held_by_live_hub", "owner_pid", st.Info.PID, "owner_port", st.Info.Port)
			return nil
		}

		restarts++
		if o.MaxRestarts > 0 && restarts >= o.MaxRestarts {
			return fmt.Errorf("supervise: reached max restarts (%d): %w", o.MaxRestarts, waitErr)
		}

		if uptime >= o.StableUptime {
			backoff = o.InitialBackoff
		}
		log.Warn("hub.supervise.restart_wait", "backoff_ms", backoff.Milliseconds(), "attempt", restarts)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > o.MaxBackoff {
			backoff = o.MaxBackoff
		}
	}
}

func openStderrLog(home string) (*os.File, error) {
	p := filepath.Join(home, StderrLogFileName)
	if info, err := os.Stat(p); err == nil && info.Size() >= maxStderrLogBytes {
		_ = os.Remove(p + ".1")
		_ = os.Rename(p, p+".1")
	}
	return os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
}
