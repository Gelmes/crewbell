package ondemand

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

// Actions abstracts the hub operations invoked by the on-demand scheduler.
type Actions interface {
	IsAgentBusy(ctx context.Context, agentID string) bool
	SleepAgent(ctx context.Context, agentID, reason string) error
	WakeAgent(ctx context.Context, agentID string) error
}

// Scheduler enforces the owner's workday stay-on rule, day-end cutoff (never killing mid-turn),
// opt-in >=2h idle timeouts, and scheduled agent triggers.
type Scheduler struct {
	store   *store.Store
	log     *events.Logger
	actions Actions
	nowFn   func() time.Time

	mu                sync.Mutex
	lastCutoffDay     string
	lastScheduledMin  map[string]string // agentID -> "YYYY-MM-DD HH:MM"
}

func NewScheduler(st *store.Store, log *events.Logger, actions Actions) *Scheduler {
	return &Scheduler{
		store:            st,
		log:              log,
		actions:          actions,
		nowFn:            time.Now,
		lastScheduledMin: make(map[string]string),
	}
}

// Run ticks every minute until ctx is cancelled.
func (s *Scheduler) Run(ctx context.Context) {
	t := time.NewTicker(60 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Tick(ctx)
		}
	}
}

// Tick evaluates day-end cutoff, opt-in idle timeouts, and scheduled runs once.
// Never kills a turn in progress: busy agents are skipped and retried on the next tick.
func (s *Scheduler) Tick(ctx context.Context) {
	now := s.nowFn()
	cutoff := s.store.GetConfig("day_end_cutoff", DefaultDayEndCutoff)
	ch, cm, ok := ParseHHMM(cutoff)
	if !ok {
		ch, cm = 3, 30
	}
	todayCal := now.Format("2006-01-02")
	pastCutoffToday := now.Hour() > ch || (now.Hour() == ch && now.Minute() >= cm)

	agents, err := s.store.ListAgents("")
	if err != nil {
		return
	}

	// 1. Day-end cutoff: sleep idle workday & wake-on-message agents started on a previous workday.
	// Busy agents are skipped and retried on the next tick (never killed mid-turn).
	curWorkday := WorkdayKey(now, cutoff)
	if pastCutoffToday {
		for _, a := range agents {
			if a.Status != "online" {
				continue
			}
			if a.RunStyle == "always-on" {
				continue
			}
			if a.RunStyle != "workday" && a.RunStyle != "wake-on-message" {
				continue
			}
			// Only sleep agents from an earlier workday (don't sleep an agent freshly started AFTER today's cutoff!).
			sessionDay := a.LastSessionDay
			if sessionDay == "" && a.CreatedAt > 0 {
				sessionDay = WorkdayKey(time.Unix(a.CreatedAt, 0), cutoff)
			}
			if sessionDay == curWorkday {
				continue
			}
			if a.Busy || (s.actions != nil && s.actions.IsAgentBusy(ctx, a.ID)) {
				s.log.Info("scheduler.cutoff_skip_busy", "agent", a.ID, "name", a.CanonicalName)
				continue
			}
			if s.actions != nil {
				_ = s.actions.SleepAgent(ctx, a.ID, "day_end")
			}
		}
	}

	// 2. Opt-in generous idle timeout (>= 2 hours, default 0 = disabled).
	nowUnix := now.Unix()
	for _, a := range agents {
		if a.Status != "online" || a.IdleTimeoutHours < MinIdleTimeoutHours {
			continue
		}
		if a.RunStyle == "always-on" {
			continue
		}
		lastAct := a.LastActivityAt
		if lastAct == 0 {
			lastAct = a.LastSeenAt
		}
		if lastAct == 0 || nowUnix-lastAct < int64(a.IdleTimeoutHours)*3600 {
			continue
		}
		if a.Busy || (s.actions != nil && s.actions.IsAgentBusy(ctx, a.ID)) {
			continue
		}
		if s.actions != nil {
			_ = s.actions.SleepAgent(ctx, a.ID, "idle_timeout")
		}
	}

	// 3. Scheduled agents (HH:MM match in local time, deduped per minute).
	curHHMM := now.Format("15:04")
	curMinKey := todayCal + " " + curHHMM
	for _, a := range agents {
		if a.RunStyle != "scheduled" || strings.TrimSpace(a.ScheduleExpr) == "" {
			continue
		}
		if strings.TrimSpace(a.ScheduleExpr) != curHHMM {
			continue
		}
		s.mu.Lock()
		already := s.lastScheduledMin[a.ID] == curMinKey
		if !already {
			s.lastScheduledMin[a.ID] = curMinKey
		}
		s.mu.Unlock()
		if !already && a.Status != "online" && s.actions != nil {
			_ = s.actions.WakeAgent(ctx, a.ID)
		}
	}
}
