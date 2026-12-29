package api

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

const (
	defaultWakeTimeout      = 45 * time.Second
	defaultRecoveryPoll     = 2 * time.Second
	maxRecoveryWatchRuntime = 24 * time.Hour
)

type pendingWake struct {
	msg        delivery.Message
	scheduleID string
}

var (
	ansiEscapeRe  = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)
	scheduleTagRe = regexp.MustCompile(`^\[Schedule (c\d+)\]`)
)

// SetWakeTiming overrides the wake timeout and recovery poll interval (used in tests).
func (s *Server) SetWakeTiming(wakeTimeout, recoveryPoll time.Duration) {
	s.wakeMu.Lock()
	s.wakeTimeoutDur = wakeTimeout
	s.recoveryPollDur = recoveryPoll
	s.wakeMu.Unlock()
}

func (s *Server) wakeTimeout() time.Duration {
	s.wakeMu.Lock()
	d := s.wakeTimeoutDur
	s.wakeMu.Unlock()
	if d > 0 {
		return d
	}
	return defaultWakeTimeout
}

func (s *Server) recoveryPollInterval() time.Duration {
	s.wakeMu.Lock()
	d := s.recoveryPollDur
	s.wakeMu.Unlock()
	if d > 0 {
		return d
	}
	return defaultRecoveryPoll
}

func extractScheduleID(text string) string {
	m := scheduleTagRe.FindStringSubmatch(strings.TrimSpace(text))
	if len(m) == 2 {
		return m[1]
	}
	return ""
}

func formatFramedMessage(msg delivery.Message) string {
	from := msg.FromName
	if from == "" {
		from = msg.FromAgentID
	}
	return fmt.Sprintf("[Crewbell] %s · cb:%s\n%s", from, msg.ID, msg.Text)
}

func cleanTerminalSnippet(raw string) string {
	s := ansiEscapeRe.ReplaceAllString(raw, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var lines []string
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimRight(line, " \t")
		if strings.TrimSpace(trimmed) == "" {
			continue
		}
		lines = append(lines, trimmed)
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	out := strings.Join(lines, "\n")
	if len(out) > 1200 {
		out = "…" + out[len(out)-1199:]
	}
	return out
}

func (s *Server) isWakeDelivered(msgID string) bool {
	if msgID == "" {
		return false
	}
	s.wakeMu.Lock()
	done := s.wakeDelivered[msgID]
	s.wakeMu.Unlock()
	return done
}

func (s *Server) markWakeDelivered(msgID string) {
	if msgID == "" {
		return
	}
	s.wakeMu.Lock()
	s.wakeDelivered[msgID] = true
	s.wakeMu.Unlock()
}

func (s *Server) enqueuePendingWake(agentID string, pw pendingWake) {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	if s.wakeDelivered[pw.msg.ID] {
		return
	}
	for _, existing := range s.pendingWakes[agentID] {
		if existing.msg.ID == pw.msg.ID {
			return
		}
	}
	s.pendingWakes[agentID] = append(s.pendingWakes[agentID], pw)
}

func (s *Server) hasRecoveryWatcher(agentID, ref string) bool {
	s.wakeMu.Lock()
	cur := s.recoveryWatchers[agentID]
	s.wakeMu.Unlock()
	return cur != "" && (ref == "" || cur == ref)
}

// deliverOrRecover handles broker.OnDeliver for wakeable messages.
// It never auto-accepts startup warnings; if start/wake fails, it alerts the owner
// with an Inbox card + Web Push, marks the agent stuck and the schedule wake_failed,
// and watches until the terminal is ready to deliver each waiting message once.
func (s *Server) deliverOrRecover(agentID string, msg delivery.Message) {
	if s.isWakeDelivered(msg.ID) {
		return
	}
	waker, hasWaker := s.launcher.(launcher.Waker)
	ref := s.getTerminal(agentID)
	if ref == "" {
		// Wake-on-message for sleeping registered agents (NEVER wakes held agents still on peerlink).
		if a, err := s.store.GetAgent(agentID); err == nil && a.RetiredAt == 0 && a.Status != "online" && a.Status != "held" {
			if a.RunStyle == "workday" || a.RunStyle == "always-on" || a.RunStyle == "wake-on-message" || a.RunStyle == "one-shot" {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				_, startErr := s.StartAgent(ctx, agentID, false, false)
				cancel()
				if startErr != nil {
					s.log.Info("wake.start_error", "agent", agentID, "err", startErr.Error())
					s.handleStartOrWakeFailure(agentID, "", msg, startErr)
					return
				}
				ref = s.getTerminal(agentID)
			}
		}
	}
	if ref == "" || !hasWaker {
		return
	}

	schedID := extractScheduleID(msg.Text)

	// If this agent is already stuck and being watched, queue without burning another full wake timeout.
	if s.hasRecoveryWatcher(agentID, ref) {
		s.enqueuePendingWake(agentID, pendingWake{msg: msg, scheduleID: schedID})
		if schedID != "" {
			s.markScheduleWakeFailed(schedID, agentID, fmt.Errorf("agent is still stuck on start screen"))
		}
		return
	}

	framed := formatFramedMessage(msg)
	ctx, cancel := context.WithTimeout(context.Background(), s.wakeTimeout())
	err := waker.Send(ctx, ref, framed)
	cancel()
	if err != nil {
		s.log.Info("wake.error", "agent", agentID, "terminal", ref, "err", err.Error())
		s.handleStartOrWakeFailure(agentID, ref, msg, err)
		return
	}

	s.markWakeDelivered(msg.ID)
	if schedID != "" {
		s.markScheduleDelivered(schedID, "")
	}
	s.clearStuckStateIfOnline(agentID)
}

func (s *Server) markScheduleWakeFailed(schedID, agentID string, wakeErr error) {
	if schedID == "" {
		return
	}
	label := agentID
	if a, err := s.store.GetAgent(agentID); err == nil && a.CanonicalName != "" {
		label = fmt.Sprintf("%s (%s)", a.CanonicalName, a.ID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = s.store.UpdateSchedule(ctx, schedID, func(sc *store.Schedule) {
		sc.LastStatus = "wake_failed"
		sc.LastNote = fmt.Sprintf("agent %s stuck on start/wake: %s", label, wakeErr.Error())
	})
}

func (s *Server) markScheduleDelivered(schedID, note string) {
	if schedID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = s.store.UpdateSchedule(ctx, schedID, func(sc *store.Schedule) {
		if sc.LastStatus == "waking" || sc.LastStatus == "wake_failed" || sc.LastStatus == "" {
			sc.LastStatus = "fired"
			sc.LastNote = note
		}
	})
}

func (s *Server) handleStartOrWakeFailure(agentID, ref string, msg delivery.Message, wakeErr error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	agentName := agentID
	agentSpace := "default"
	if a, err := s.store.GetAgent(agentID); err == nil {
		if a.CanonicalName != "" {
			agentName = a.CanonicalName
		}
		if a.Space != "" {
			agentSpace = a.Space
		}
	}
	agentLabel := agentName
	if agentName != agentID {
		agentLabel = fmt.Sprintf("%s (%s)", agentName, agentID)
	}

	// Capture terminal screen output (read-only; never send keys or accept warnings).
	screenText := ""
	if ref != "" {
		if ctrl, ok := s.launcher.(launcher.Controller); ok {
			readCtx, readCancel := context.WithTimeout(context.Background(), 3*time.Second)
			if raw, rErr := ctrl.Read(readCtx, ref); rErr == nil {
				screenText = cleanTerminalSnippet(raw)
			}
			readCancel()
		}
	}

	// Mark agent stuck so the hub/UI do not falsely report it as "online".
	_, _ = s.store.UpdateAgentFields(ctx, agentID, func(a *store.Agent) {
		if a.RetiredAt == 0 {
			a.Status = "stuck"
			a.Busy = false
		}
	})

	schedID := extractScheduleID(msg.Text)
	if schedID != "" {
		s.markScheduleWakeFailed(schedID, agentID, wakeErr)
	}

	// Queue waiting message for single-delivery once the agent is ready.
	s.enqueuePendingWake(agentID, pendingWake{msg: msg, scheduleID: schedID})

	// Send the owner an Inbox card + Web Push (deduped while an open stuck card exists for this agent).
	stuckRef := "stuck:" + agentID
	alreadyOpen := false
	if openItems, err := s.store.ListInbox("open"); err == nil {
		for _, it := range openItems {
			if it.RefID == stuckRef {
				alreadyOpen = true
				break
			}
		}
	}
	if !alreadyOpen {
		var bodyParts []string
		if schedID != "" {
			bodyParts = append(bodyParts, fmt.Sprintf("%s failed to become ready for schedule %s (waiting message %s).", agentLabel, schedID, msg.ID))
		} else {
			bodyParts = append(bodyParts, fmt.Sprintf("%s failed to become ready for waiting message %s.", agentLabel, msg.ID))
		}
		if ref != "" {
			bodyParts = append(bodyParts, fmt.Sprintf("Terminal: %s | Error: %s", ref, wakeErr.Error()))
		} else {
			bodyParts = append(bodyParts, fmt.Sprintf("Error: %s", wakeErr.Error()))
		}
		bodyParts = append(bodyParts, "Crewbell will not accept startup warnings for you. Once you clear the screen and the agent is ready, the waiting message will be delivered automatically.")
		if screenText != "" {
			bodyParts = append(bodyParts, "Screen shows:\n"+screenText)
		} else {
			bodyParts = append(bodyParts, "Screen shows: (unavailable)")
		}
		_, _ = s.store.CreateInboxItem(ctx, store.InboxItem{
			Kind:    "fyi",
			AgentID: agentID,
			Space:   agentSpace,
			RefID:   stuckRef,
			Title:   fmt.Sprintf("Start stuck: %s", agentLabel),
			Body:    strings.Join(bodyParts, "\n\n"),
			Options: []string{"Dismiss"},
		})
	}

	if ref != "" {
		s.ensureRecoveryWatcher(agentID, ref)
	}
}

func (s *Server) ensureRecoveryWatcher(agentID, ref string) {
	ctrl, ok := s.launcher.(launcher.Controller)
	if !ok || ref == "" {
		return
	}
	s.wakeMu.Lock()
	if s.recoveryWatchers[agentID] == ref {
		s.wakeMu.Unlock()
		return
	}
	s.recoveryWatchers[agentID] = ref
	s.wakeMu.Unlock()

	go s.watchStuckTerminal(agentID, ref, ctrl)
}

func (s *Server) watchStuckTerminal(agentID, ref string, ctrl launcher.Controller) {
	defer func() {
		s.wakeMu.Lock()
		if s.recoveryWatchers[agentID] == ref {
			delete(s.recoveryWatchers, agentID)
		}
		s.wakeMu.Unlock()
	}()

	deadline := time.Now().Add(maxRecoveryWatchRuntime)
	ticker := time.NewTicker(s.recoveryPollInterval())
	defer ticker.Stop()

	for range ticker.C {
		if time.Now().After(deadline) {
			return
		}
		if s.getTerminal(agentID) != ref {
			return
		}
		s.wakeMu.Lock()
		pendingCount := len(s.pendingWakes[agentID])
		s.wakeMu.Unlock()
		if pendingCount == 0 {
			return
		}

		inspectCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		info, err := ctrl.Inspect(inspectCtx, ref)
		cancel()
		if err != nil {
			continue
		}
		if info.State != "" && info.State != "live" {
			// Terminal exited (e.g. user chose "No, exit" or closed it); mark offline and stop watching.
			offCtx, offCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = s.store.UpdateAgentFields(offCtx, agentID, func(a *store.Agent) {
				if a.Status == "stuck" {
					a.Status = "offline"
				}
			})
			offCancel()
			return
		}
		st := strings.ToLower(strings.TrimSpace(info.Status))
		if st == "idle" || st == "done" {
			if s.flushPendingWakes(agentID, ref, ctrl) {
				return
			}
		}
	}
}

// flushPendingWakes delivers each waiting message for agentID once and only once.
// Returns true when all pending wakes for agentID have been delivered or confirmed seen.
func (s *Server) flushPendingWakes(agentID, ref string, waker launcher.Waker) bool {
	s.wakeMu.Lock()
	queue := append([]pendingWake(nil), s.pendingWakes[agentID]...)
	s.wakeMu.Unlock()

	if len(queue) == 0 {
		s.clearStuckStateIfOnline(agentID)
		return true
	}

	var remaining []pendingWake
	for i, pw := range queue {
		if s.isWakeDelivered(pw.msg.ID) {
			continue
		}
		if state, err := s.broker.DeliveryState(agentID, pw.msg.ID); err == nil && (state == "seen_in_turn" || state == "completed") {
			s.markWakeDelivered(pw.msg.ID)
			if pw.scheduleID != "" {
				s.markScheduleDelivered(pw.scheduleID, "delivered after start recovery")
			}
			continue
		}

		framed := formatFramedMessage(pw.msg)
		sendCtx, cancel := context.WithTimeout(context.Background(), s.wakeTimeout())
		err := waker.Send(sendCtx, ref, framed)
		cancel()
		if err != nil {
			s.log.Info("wake.recovery_retry", "agent", agentID, "terminal", ref, "msg", pw.msg.ID, "err", err.Error())
			remaining = append(remaining, queue[i:]...)
			break
		}

		s.markWakeDelivered(pw.msg.ID)
		ackCtx, ackCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = s.broker.Ack(ackCtx, agentID, []string{pw.msg.ID}, "transport", nil)
		ackCancel()
		if pw.scheduleID != "" {
			s.markScheduleDelivered(pw.scheduleID, "delivered after start recovery")
		}
		s.log.Info("wake.recovered", "agent", agentID, "terminal", ref, "msg", pw.msg.ID)
	}

	s.wakeMu.Lock()
	if len(remaining) == 0 {
		// Preserve any newly-arrived messages that weren't in our snapshot.
		var fresh []pendingWake
		for _, cur := range s.pendingWakes[agentID] {
			if !s.wakeDelivered[cur.msg.ID] {
				fresh = append(fresh, cur)
			}
		}
		if len(fresh) == 0 {
			delete(s.pendingWakes, agentID)
		} else {
			s.pendingWakes[agentID] = fresh
			remaining = fresh
		}
	} else {
		s.pendingWakes[agentID] = remaining
	}
	s.wakeMu.Unlock()

	if len(remaining) == 0 {
		s.clearStuckStateIfOnline(agentID)
		return true
	}
	return false
}

func (s *Server) clearStuckStateIfOnline(agentID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = s.store.UpdateAgentFields(ctx, agentID, func(a *store.Agent) {
		if a.Status == "stuck" {
			a.Status = "online"
		}
	})
	stuckRef := "stuck:" + agentID
	if openItems, err := s.store.ListInbox("open"); err == nil {
		for _, it := range openItems {
			if it.RefID == stuckRef {
				_, _ = s.store.ResolveInboxItem(ctx, it.ID, "recovered")
			}
		}
	}
}
