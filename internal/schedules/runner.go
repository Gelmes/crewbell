package schedules

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

type Hooks struct {
	EnsureRunning func(ctx context.Context, agentID string) error
	RunGate       func(ctx context.Context, cwd, cmd string) (bool, string)
}

type Runner struct {
	store  *store.Store
	broker *delivery.Broker
	log    *events.Logger
	hooks  Hooks
	nowFn  func() time.Time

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
		nowFn:       time.Now,
		lastFiredAt: make(map[string]string),
	}
}

func (r *Runner) SetNowFunc(fn func() time.Time) { r.nowFn = fn }

func defaultRunGate(ctx context.Context, cwd, cmdStr string) (bool, string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var c *exec.Cmd
	if runtime.GOOS == "windows" {
		c = exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command", cmdStr)
	} else {
		c = exec.CommandContext(ctx, "sh", "-c", cmdStr)
	}
	if strings.TrimSpace(cwd) != "" {
		c.Dir = cwd
	}
	out, err := c.CombinedOutput()
	if err != nil {
		return false, strings.TrimSpace(string(out))
	}
	return true, strings.TrimSpace(string(out))
}

// Tick checks all enabled & approved schedules due at now and executes them.
func (r *Runner) Tick(ctx context.Context) {
	now := r.nowFn()
	minKey := now.Format("2006-01-02 15:04")
	list, err := r.store.ListSchedules("")
	if err != nil {
		return
	}
	for _, sc := range list {
		if !sc.Enabled || sc.ApprovalStatus != "approved" {
			continue
		}
		due := false
		if sc.Kind == "at" {
			due = sc.AtUnix > 0 && now.Unix() >= sc.AtUnix && sc.LastRunAt == 0
		} else {
			due = MatchCron(sc.CronExpr, now)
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
		ok, out := r.hooks.RunGate(ctx, sc.Cwd, sc.GateCmd)
		if !ok {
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
		_ = r.hooks.EnsureRunning(ctx, target)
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
		r.log.Info("schedule.fire", "schedule", sc.ID, "target", target)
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
		// Allow 7 as Sunday in dow field.
		if maxV == 7 && n == 7 {
			n = 0
		}
		if val == n {
			return true
		}
	}
	return false
}
