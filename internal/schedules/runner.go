package schedules

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

const (
	DefaultGraceWindow = time.Hour
	MaxGraceWindow     = 24 * time.Hour
	DefaultGateTimeout = 60 * time.Second
)

func effectiveGrace(sc store.Schedule, defaultGrace time.Duration) time.Duration {
	if sc.MaxLateMinutes > 0 {
		d := time.Duration(sc.MaxLateMinutes) * time.Minute
		if d > MaxGraceWindow {
			return MaxGraceWindow
		}
		return d
	}
	if defaultGrace <= 0 {
		return DefaultGraceWindow
	}
	return defaultGrace
}

// GateOutcome is the 3-way result of running a schedule's gate_cmd.
type GateOutcome string

const (
	GateProceed GateOutcome = "proceed"
	GateSkip    GateOutcome = "skip"
	GateError   GateOutcome = "gate_error"
)

type Hooks struct {
	EnsureRunning func(ctx context.Context, agentID string) error
	// HasWaker reports whether an async terminal waker will handle delivery after broker.Send.
	// When true, Fire records LastStatus="waking" before sending so the waker updates it to "fired" or "wake_failed".
	HasWaker func() bool
	// RunGate evaluates a schedule's gate_cmd:
	//   - GateProceed: exit 0 -> send scheduled prompt
	//   - GateSkip:    clean non-zero exit (1) -> mark gate_skipped, do not send
	//   - GateError:   timeout, command not found (9009/127), or exec/non-1 error ->
	//                  hold job (mark gate_error), alert owner Inbox, and do NOT send.
	RunGate func(ctx context.Context, cwd, cmd string) (outcome GateOutcome, output string)
}

type Runner struct {
	store       *store.Store
	broker      *delivery.Broker
	log         *events.Logger
	hooks       Hooks
	graceWindow time.Duration
	nowFn       func() time.Time

	mu          sync.Mutex
	lastFiredAt map[string]string // scheduleID -> "YYYY-MM-DD HH:MM"
}

func NewRunner(st *store.Store, broker *delivery.Broker, log *events.Logger, hooks Hooks) *Runner {
	if hooks.RunGate == nil {
		hooks.RunGate = defaultRunGate
	}
	return &Runner{
		store:       st,
		broker:      broker,
		log:         log,
		hooks:       hooks,
		graceWindow: DefaultGraceWindow,
		nowFn:       time.Now,
		lastFiredAt: make(map[string]string),
	}
}

func (r *Runner) SetNowFunc(fn func() time.Time) { r.nowFn = fn }
func (r *Runner) SetGraceWindow(d time.Duration) { r.graceWindow = d }

// defaultRunGate executes gate_cmd through cmd /S /C on Windows (sh -c elsewhere).
// Exit 0 proceeds; clean non-zero exits skip; command-not-found (9009 on Windows, 127 on POSIX)
// and exec errors return GateError so a broken gate never silently skips or lets a post through.
func defaultRunGate(ctx context.Context, cwd, cmdStr string) (GateOutcome, string) {
	return runGateWithTimeout(ctx, cwd, cmdStr, DefaultGateTimeout)
}

func runGateWithTimeout(ctx context.Context, cwd, cmdStr string, timeout time.Duration) (GateOutcome, string) {
	if timeout <= 0 {
		timeout = DefaultGateTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := buildGateCommand(ctx, cmdStr)
	if strings.TrimSpace(cwd) != "" {
		c.Dir = cwd
	}
	out, err := c.CombinedOutput()
	outStr := strings.TrimSpace(string(out))
	if err == nil {
		return GateProceed, outStr // exit 0 -> proceed
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		msg := fmt.Sprintf("gate_cmd timed out after %s (holding job)", timeout)
		if outStr != "" {
			msg += ": " + outStr
		}
		return GateError, msg
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() != 0 {
		code := exitErr.ExitCode()
		if isGateCommandNotFoundExit(code, outStr) {
			return GateError, fmt.Sprintf("gate command not found (exit %d): %s", code, outStr)
		}
		if code == 1 {
			return GateSkip, outStr // clean exit 1 -> normal skip
		}
		return GateError, fmt.Sprintf("gate failed (exit %d): %s", code, outStr)
	}
	return GateError, "gate exec error: " + err.Error()
}

// Tick checks all enabled & approved schedules due at now (or within the catch-up grace window).
func (r *Runner) Tick(ctx context.Context) {
	now := r.nowFn()
	minKey := now.Format("2006-01-02 15:04")
	defaultGrace := r.graceWindow
	if defaultGrace <= 0 {
		defaultGrace = DefaultGraceWindow
	}
	list, err := r.store.ListSchedules("")
	if err != nil {
		return
	}
	for _, sc := range list {
		if !sc.Enabled || sc.ApprovalStatus != "approved" {
			continue
		}
		grace := effectiveGrace(sc, defaultGrace)
		// Persisted same-minute dedup survives hub restarts.
		if sc.LastRunAt > 0 && time.Unix(sc.LastRunAt, 0).In(now.Location()).Format("2006-01-02 15:04") == minKey {
			continue
		}

		due := false
		if sc.Kind == "at" {
			if sc.AtUnix > 0 && sc.LastRunAt == 0 && now.Unix() >= sc.AtUnix {
				late := time.Duration(now.Unix()-sc.AtUnix) * time.Second
				if late > grace {
					r.markMissed(ctx, sc, now.Unix(), fmt.Sprintf("missed by %s (beyond %s grace window)", late.Round(time.Minute), grace))
					continue
				}
				due = true
			}
		} else {
			if MatchCron(sc.CronExpr, now) {
				due = true
			} else {
				// Effective watermark: never catch up or mark missed for slots from before the
				// schedule ran, was created, or was switched on.
				sinceUnix := sc.LastRunAt
				if sinceUnix == 0 {
					sinceUnix = sc.CreatedAt
					if sc.EnabledAt > sinceUnix {
						sinceUnix = sc.EnabledAt
					}
				} else if sc.EnabledAt > sinceUnix && sc.EnabledAt <= now.Unix() {
					sinceUnix = sc.EnabledAt
				}
				if sinceUnix > 0 {
					sinceMin := time.Unix(sinceUnix, 0).In(now.Location()).Truncate(time.Minute)
					nowMin := now.Truncate(time.Minute)
					graceMins := int(grace / time.Minute)
					for back := 1; back <= graceMins; back++ {
						cand := nowMin.Add(-time.Duration(back) * time.Minute)
						if !cand.After(sinceMin) {
							break
						}
						if MatchCron(sc.CronExpr, cand) {
							due = true
							break
						}
					}
					if !due {
						// Check if a cron slot was missed beyond the grace window (up to 24h back)
						// and leave a Missed Inbox card so it doesn't disappear without trace.
						maxLookback := 24 * 60
						if graceMins >= maxLookback {
							maxLookback = graceMins + 60
						}
						for back := graceMins + 1; back <= maxLookback; back++ {
							cand := nowMin.Add(-time.Duration(back) * time.Minute)
							if !cand.After(sinceMin) {
								break
							}
							if MatchCron(sc.CronExpr, cand) {
								late := nowMin.Sub(cand)
								r.markMissed(ctx, sc, now.Unix(), fmt.Sprintf("missed %s run by %s (beyond %s grace window)", cand.Format("2006-01-02 15:04"), late.Round(time.Minute), grace))
								break
							}
						}
					}
				}
			}
		}
		if !due {
			continue
		}
		r.mu.Lock()
		if r.lastFiredAt[sc.ID] == minKey {
			r.mu.Unlock()
			continue
		}
		r.lastFiredAt[sc.ID] = minKey
		r.mu.Unlock()

		_, _ = r.Fire(ctx, sc.ID)
	}
}

func (r *Runner) markMissed(ctx context.Context, sc store.Schedule, nowUnix int64, note string) {
	_, _ = r.store.UpdateSchedule(ctx, sc.ID, func(s *store.Schedule) {
		s.LastRunAt = nowUnix
		s.LastStatus = "missed"
		s.LastNote = note
		if s.Kind == "at" {
			s.Enabled = false
		}
	})
	_, _ = r.store.CreateInboxItem(ctx, store.InboxItem{
		Kind:    "fyi",
		Space:   sc.Space,
		RefID:   sc.ID,
		Title:   fmt.Sprintf("Missed schedule %s (%s)", sc.ID, sc.Name),
		Body:    note,
		Options: []string{"Dismiss"},
	})
	if r.log != nil {
		r.log.Info("schedule.missed", "schedule", sc.ID, "note", note)
	}
}

// Fire executes one schedule immediately (honoring gate_cmd, prompt_file, start_if_offline, and one-off auto-disable).
func (r *Runner) Fire(ctx context.Context, id string) (store.Schedule, error) {
	sc, err := r.store.GetSchedule(id)
	if err != nil {
		return store.Schedule{}, err
	}
	if sc.ApprovalStatus != "approved" {
		return sc, fmt.Errorf("schedule %s is pending owner approval", sc.ID)
	}
	now := r.nowFn().Unix()

	if strings.TrimSpace(sc.GateCmd) != "" {
		outcome, out := r.hooks.RunGate(ctx, sc.Cwd, sc.GateCmd)
		switch outcome {
		case GateSkip:
			if r.log != nil {
				r.log.Info("schedule.gate_skip", "schedule", sc.ID, "name", sc.Name)
			}
			return r.store.UpdateSchedule(ctx, sc.ID, func(s *store.Schedule) {
				s.LastRunAt = now
				s.LastStatus = "gate_skipped"
				s.LastNote = out
				if s.Kind == "at" {
					s.Enabled = false
				}
			})
		case GateError:
			if r.log != nil {
				r.log.Info("schedule.gate_error", "schedule", sc.ID, "name", sc.Name, "gate_cmd", sc.GateCmd, "err", out)
			}
			_, _ = r.store.CreateInboxItem(ctx, store.InboxItem{
				Kind:    "fyi",
				AgentID: sc.TargetAgentID,
				Space:   sc.Space,
				RefID:   "gate_error:" + sc.ID,
				Title:   fmt.Sprintf("Gate failed on %s (%s) — run did NOT happen", sc.ID, sc.Name),
				Body:    fmt.Sprintf("Schedule %s (%s) did NOT run because its gate command could not be found or executed.\n\nGate command: %s\nError: %s\n\nWhat to do: fix the gate command (or path) in Schedules, then trigger or send this run by hand if still needed.", sc.ID, sc.Name, sc.GateCmd, out),
				Options: []string{"Dismiss"},
			})
			return r.store.UpdateSchedule(ctx, sc.ID, func(s *store.Schedule) {
				s.LastRunAt = now
				s.LastStatus = "gate_error"
				s.LastNote = out
				if s.Kind == "at" {
					s.Enabled = false
				}
			})
		}
	}

	promptText := strings.TrimSpace(sc.Prompt)
	if strings.TrimSpace(sc.PromptFile) != "" {
		b, err := os.ReadFile(sc.PromptFile)
		if err != nil {
			return r.store.UpdateSchedule(ctx, sc.ID, func(s *store.Schedule) {
				s.LastRunAt = now
				s.LastStatus = "error"
				s.LastNote = "read prompt_file: " + err.Error()
			})
		}
		promptText = strings.TrimSpace(string(b))
	}
	if promptText == "" {
		promptText = fmt.Sprintf("Scheduled trigger %s (%s).", sc.ID, sc.Name)
	}

	target := strings.TrimSpace(sc.TargetAgentID)
	if target == "" {
		target = strings.TrimSpace(sc.TargetName)
	}
	if sc.StartIfOffline && target != "" && r.hooks.EnsureRunning != nil {
		if err := r.hooks.EnsureRunning(ctx, target); err != nil {
			agentLabel := target
			agentSpace := sc.Space
			if a, gErr := r.store.GetAgent(target); gErr == nil {
				if a.CanonicalName != "" {
					agentLabel = fmt.Sprintf("%s (%s)", a.CanonicalName, a.ID)
				}
				if a.Space != "" {
					agentSpace = a.Space
				}
			}
			note := fmt.Sprintf("start failed for %s: %s", agentLabel, err.Error())
			if r.log != nil {
				r.log.Info("schedule.start_failed", "schedule", sc.ID, "target", target, "err", err.Error())
			}
			_, _ = r.store.CreateInboxItem(ctx, store.InboxItem{
				Kind:    "fyi",
				AgentID: target,
				Space:   agentSpace,
				RefID:   "start_failed:" + sc.ID,
				Title:   fmt.Sprintf("Start failed: %s (schedule %s)", agentLabel, sc.ID),
				Body:    fmt.Sprintf("Schedule %s (%s) could not start %s.\nError: %s\n\nThis run was skipped and will not be retried automatically.", sc.ID, sc.Name, agentLabel, err.Error()),
				Options: []string{"Dismiss"},
			})
			updated, _ := r.store.UpdateSchedule(ctx, sc.ID, func(s *store.Schedule) {
				s.LastRunAt = now
				s.LastStatus = "start_failed"
				s.LastNote = note
				if s.Kind == "at" {
					s.Enabled = false
				}
			})
			return updated, err
		}
	}

	asyncWake := target != "" && r.broker != nil && r.hooks.HasWaker != nil && r.hooks.HasWaker()
	if asyncWake {
		// Record "waking" BEFORE broker.Send launches the async waker so the waker's
		// final "fired" or "wake_failed" status is never overwritten by Fire.
		_, _ = r.store.UpdateSchedule(ctx, sc.ID, func(s *store.Schedule) {
			s.LastRunAt = now
			s.LastStatus = "waking"
			s.LastNote = "waiting for agent delivery"
			if s.Kind == "at" {
				s.Enabled = false
			}
		})
	}

	if target != "" && r.broker != nil {
		_, err := r.broker.Send(ctx, delivery.Message{
			FromName: "scheduler",
			ToKind:   "agent",
			ToRef:    target,
			Kind:     "message",
			Text:     fmt.Sprintf("[Schedule %s] %s", sc.ID, promptText),
			Wake:     true,
		})
		if err != nil {
			return r.store.UpdateSchedule(ctx, sc.ID, func(s *store.Schedule) {
				s.LastRunAt = now
				s.LastStatus = "error"
				s.LastNote = err.Error()
			})
		}
	}

	if r.log != nil {
		r.log.Info("schedule.fire", "schedule", sc.ID, "target", target, "async_wake", asyncWake)
	}
	if asyncWake {
		if latest, gErr := r.store.GetSchedule(sc.ID); gErr == nil {
			return latest, nil
		}
		return sc, nil
	}
	return r.store.UpdateSchedule(ctx, sc.ID, func(s *store.Schedule) {
		s.LastRunAt = now
		s.LastStatus = "fired"
		s.LastNote = ""
		if s.Kind == "at" {
			s.Enabled = false
		}
	})
}

// MatchCron evaluates a standard 5-field cron expression (min hour dom month dow) against t.
func MatchCron(expr string, t time.Time) bool {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return false
	}
	return matchField(fields[0], t.Minute(), 0, 59) &&
		matchField(fields[1], t.Hour(), 0, 23) &&
		matchField(fields[2], t.Day(), 1, 31) &&
		matchField(fields[3], int(t.Month()), 1, 12) &&
		matchField(fields[4], int(t.Weekday()), 0, 7)
}

func matchField(spec string, val, minV, maxV int) bool {
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		step := 1
		if idx := strings.IndexByte(part, '/'); idx >= 0 {
			st, err := strconv.Atoi(part[idx+1:])
			if err != nil || st <= 0 {
				return false
			}
			step = st
			part = part[:idx]
		}
		if part == "*" {
			if (val-minV)%step == 0 {
				return true
			}
			continue
		}
		if idx := strings.IndexByte(part, '-'); idx >= 0 {
			lo, err1 := strconv.Atoi(part[:idx])
			hi, err2 := strconv.Atoi(part[idx+1:])
			if err1 != nil || err2 != nil {
				return false
			}
			if val >= lo && val <= hi && (val-lo)%step == 0 {
				return true
			}
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return false
		}
		if maxV == 7 && n == 7 {
			n = 0
		}
		if val == n {
			return true
		}
	}
	return false
}

// NextRunUnix returns the next scheduled run timestamp (unix seconds) in from's local timezone,
// or 0 if the schedule is finished or has no upcoming run within 35 days.
func NextRunUnix(sc store.Schedule, from time.Time) int64 {
	st := strings.ToLower(strings.TrimSpace(sc.LastStatus))
	ap := strings.ToLower(strings.TrimSpace(sc.ApprovalStatus))
	if st == "done" || st == "cancelled" || ap == "done" || ap == "cancelled" {
		return 0
	}
	if sc.Kind == "at" {
		if sc.AtUnix > 0 && sc.LastRunAt == 0 {
			return sc.AtUnix
		}
		return 0
	}
	fields := strings.Fields(strings.TrimSpace(sc.CronExpr))
	if len(fields) != 5 {
		return 0
	}
	cur := from.In(time.Local).Truncate(time.Minute).Add(time.Minute)
	limit := cur.Add(35 * 24 * time.Hour)
	for cur.Before(limit) {
		if !matchField(fields[3], int(cur.Month()), 1, 12) ||
			!matchField(fields[2], cur.Day(), 1, 31) ||
			!matchField(fields[4], int(cur.Weekday()), 0, 7) {
			// Skip to start of next day
			cur = time.Date(cur.Year(), cur.Month(), cur.Day()+1, 0, 0, 0, 0, cur.Location())
			continue
		}
		if !matchField(fields[1], cur.Hour(), 0, 23) {
			cur = time.Date(cur.Year(), cur.Month(), cur.Day(), cur.Hour()+1, 0, 0, 0, cur.Location())
			continue
		}
		if matchField(fields[0], cur.Minute(), 0, 59) {
			return cur.Unix()
		}
		cur = cur.Add(time.Minute)
	}
	return 0
}
