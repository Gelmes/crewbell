package api

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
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

	// Redaction patterns for terminal screen captures and client transcripts.
	redactAssignRe  = regexp.MustCompile(`(?i)\b([A-Z0-9_.-]*(?:KEY|TOKEN|SECRET|PASSWORD|PASSWD|PWD|CREDENTIAL|AUTH|COOKIE|BEARER|PRIVATE)[A-Z0-9_.-]*)(["']?\s*[=:]\s*)("[^"\n]*"|'[^'\n]*'|[^\s"'` + "`" + `]+)`)
	redactPEMRe     = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)
	redactFlagRe    = regexp.MustCompile(`(?i)(--[a-z0-9-]*(?:password|passwd|token|secret|key)[a-z0-9-]*)\s+("[^"\n]*"|'[^'\n]*'|[^\s"'-][^\s"']*)`)
	redactURLRe     = regexp.MustCompile(`(://[^:/\s@]+:)[^@/\s]+@`)
	redactBearerRe  = regexp.MustCompile(`(?i)\b(Bearer|Authorization:\s*Basic)\s+[A-Za-z0-9._~+/=-]{12,}`)
	redactPrefixRe  = regexp.MustCompile(`\b(?:(?:sk|rk|pk)_(?:live|test)_[A-Za-z0-9]{8,}|whsec_[A-Za-z0-9]{8,}|glpat-[A-Za-z0-9_-]{12,}|npm_[A-Za-z0-9]{20,}|tok_[a-z0-9]+_g\d+_[0-9a-f]{12,}|sk-[A-Za-z0-9_-]{8,}|ghp_[A-Za-z0-9]{16,}|gho_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,}|AIza[A-Za-z0-9_-]{20,}|act\.[A-Za-z0-9_-]{12,}|xox[baprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,})\b`)
	redactHashRe    = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	redactLongTokRe = regexp.MustCompile(`\b[A-Za-z0-9+/=_-]{32,}\b`)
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

// extractScheduleID only trusts [Schedule cNN] when the sender is the hub's scheduler,
// never when an arbitrary agent writes "[Schedule c41]" in a message.
func extractScheduleID(msg delivery.Message) string {
	if msg.FromName != "scheduler" || msg.FromAgentID != "" {
		return ""
	}
	m := scheduleTagRe.FindStringSubmatch(strings.TrimSpace(msg.Text))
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

func isHighEntropyToken(tok string) bool {
	if len(tok) < 32 {
		return false
	}
	var hasLower, hasUpper, hasDigit bool
	for _, r := range tok {
		switch {
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= '0' && r <= '9':
			hasDigit = true
		}
	}
	// Require digits + letters so normal snake_case identifiers or dashed English phrases aren't mangled.
	return hasDigit && (hasLower || hasUpper)
}

// redactScreenSecrets strips API keys, tokens, passwords, Bearer/Basic headers, PEM private keys,
// URL credentials, and high-entropy secrets from terminal screens, client transcripts, and Inbox cards.
func redactScreenSecrets(s string) string {
	// Run Bearer/Basic, PEM, CLI flag, and URL credential redaction before generic key=value
	// assignment so "Authorization: Bearer <tok>" redacts the token rather than only "Bearer".
	s = redactBearerRe.ReplaceAllString(s, "${1} [REDACTED]")
	s = redactPEMRe.ReplaceAllString(s, "[REDACTED PRIVATE KEY]")
	s = redactFlagRe.ReplaceAllString(s, "${1} [REDACTED]")
	s = redactURLRe.ReplaceAllString(s, "${1}[REDACTED]@")
	s = redactAssignRe.ReplaceAllString(s, "${1}${2}[REDACTED]")
	s = redactPrefixRe.ReplaceAllString(s, "[REDACTED]")
	s = redactLongTokRe.ReplaceAllStringFunc(s, func(tok string) string {
		if redactHashRe.MatchString(tok) {
			return tok[:8] + "…" // commit or file hash: keep the prefix so it stays recognisable
		}
		for _, part := range strings.Split(tok, "/") { // judge file paths segment by segment
			if isHighEntropyToken(part) {
				return "[REDACTED]"
			}
		}
		return tok
	})
	return s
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
	out := redactScreenSecrets(strings.Join(lines, "\n"))
	if len(out) > 1200 {
		out = "…" + out[len(out)-1199:]
	}
	return out
}

func launchReadyKey(agentID string, gen int64) string {
	return fmt.Sprintf("%s:%d", agentID, gen)
}

func (s *Server) markLaunchReady(agentID string, gen int64) {
	if agentID == "" || gen <= 0 {
		return
	}
	s.wakeMu.Lock()
	s.launchReady[launchReadyKey(agentID, gen)] = true
	s.wakeMu.Unlock()
}

func (s *Server) isLaunchReady(agentID string, gen int64) bool {
	if agentID == "" || gen <= 0 {
		return false
	}
	s.wakeMu.Lock()
	ok := s.launchReady[launchReadyKey(agentID, gen)]
	s.wakeMu.Unlock()
	return ok
}

func (s *Server) currentAgentGen(agentID string) int64 {
	if a, err := s.store.GetAgent(agentID); err == nil {
		return a.ActiveGeneration
	}
	return 0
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

func (s *Server) trackScheduleMsg(msgID, schedID string) {
	if msgID == "" || schedID == "" {
		return
	}
	s.wakeMu.Lock()
	s.schedMsgMap[msgID] = schedID
	s.wakeMu.Unlock()
}

func (s *Server) onMessagesSeenInTurn(_ string, msgIDs []string) {
	s.wakeMu.Lock()
	var scheds []string
	for _, mid := range msgIDs {
		if sid, ok := s.schedMsgMap[mid]; ok && sid != "" {
			scheds = append(scheds, sid)
			delete(s.schedMsgMap, mid)
		}
	}
	s.wakeMu.Unlock()
	for _, sid := range scheds {
		s.markScheduleDelivered(sid, "")
	}
}

func (s *Server) settleSeenSchedulesForAgent(agentID string) {
	s.wakeMu.Lock()
	type pair struct {
		mid string
		sid string
	}
	var pairs []pair
	for mid, sid := range s.schedMsgMap {
		pairs = append(pairs, pair{mid: mid, sid: sid})
	}
	s.wakeMu.Unlock()
	for _, p := range pairs {
		if st, err := s.broker.DeliveryState(agentID, p.mid); err == nil && (st == "seen_in_turn" || st == "completed") {
			s.wakeMu.Lock()
			delete(s.schedMsgMap, p.mid)
			s.wakeMu.Unlock()
			s.markScheduleDelivered(p.sid, "")
		}
	}
}

// reconcileStaleSchedulesOnStartup clears leftover in-memory "waking"/"wake_failed" statuses
// from a previous hub process so they never stay stuck on "waking" after a restart.
func (s *Server) reconcileStaleSchedulesOnStartup() {
	if s.store == nil {
		return
	}
	list, err := s.store.ListSchedules("")
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, sc := range list {
		if sc.LastStatus == "waking" || sc.LastStatus == "wake_failed" {
			_, _ = s.store.UpdateSchedule(ctx, sc.ID, func(cur *store.Schedule) {
				if cur.LastStatus == "waking" || cur.LastStatus == "wake_failed" {
					cur.LastStatus = "interrupted"
					cur.LastNote = "hub restarted before delivery completed; message remains queued if pending"
				}
			})
		}
	}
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

func (s *Server) markScheduleQueued(schedID, note string) {
	if schedID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = s.store.UpdateSchedule(ctx, schedID, func(sc *store.Schedule) {
		if sc.LastStatus == "waking" || sc.LastStatus == "" {
			sc.LastStatus = "queued"
			sc.LastNote = note
		}
	})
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

func (s *Server) markScheduleSendUncertain(schedID, agentID string, sendErr error) {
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
		sc.LastStatus = "send_uncertain"
		sc.LastNote = fmt.Sprintf("send to %s failed with uncertain outcome (%s); not retrying automatically", label, sendErr.Error())
	})
}

func (s *Server) markScheduleDelivered(schedID, note string) {
	if schedID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = s.store.UpdateSchedule(ctx, schedID, func(sc *store.Schedule) {
		if sc.LastStatus == "waking" || sc.LastStatus == "wake_failed" || sc.LastStatus == "queued" || sc.LastStatus == "" {
			sc.LastStatus = "fired"
			sc.LastNote = note
		}
	})
}

func isSafeNotReadyError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, launcher.ErrSendUncertain) {
		return false
	}
	return errors.Is(err, launcher.ErrTerminalNotReady) ||
		errors.Is(err, launcher.ErrTerminalBlocked) ||
		errors.Is(err, context.DeadlineExceeded)
}

// deliverOrRecover handles broker.OnDeliver for wakeable messages.
// Rules:
//   - Busy agents (launch already ready, or terminal status == "working") are NOT stuck:
//     leave status "online", no alert, message stays queued for Stop hook.
//   - Stuck starts (launch has NEVER been ready, or terminal blocked on startup):
//     alert the owner (redacted screen on card, no screen in push), mark agent "stuck",
//     mark schedule "wake_failed", and watch read-only until ready.
//   - Uncertain sends (failed while/after typing): NEVER retry automatically; alert the owner.
func (s *Server) lockAgentSend(agentID string) func() {
	s.wakeMu.Lock()
	if s.agentSendMu == nil {
		s.agentSendMu = make(map[string]*sync.Mutex)
	}
	mu, ok := s.agentSendMu[agentID]
	if !ok {
		mu = &sync.Mutex{}
		s.agentSendMu[agentID] = mu
	}
	s.wakeMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func formatIDList(ids []string) string {
	refs := make([]string, len(ids))
	for i, id := range ids {
		refs[i] = "cb:" + id
	}
	switch len(refs) {
	case 0:
		return ""
	case 1:
		return refs[0]
	case 2:
		return refs[0] + " and " + refs[1]
	default:
		return strings.Join(refs[:len(refs)-1], ", ") + ", and " + refs[len(refs)-1]
	}
}

func formatNudgeMessage(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return fmt.Sprintf("Please handle %s above.", formatIDList(ids))
}

func formatAlsoHandleMessage(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return fmt.Sprintf("Also handle %s above.", formatIDList(ids))
}

// buildNudge returns a short nudge naming every delivered_transport message
// currently waiting in session context for agentID, with wake messages first.
func (s *Server) buildNudge(ctx context.Context, agentID string, msg delivery.Message) (string, []string) {
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	waiting, err := s.broker.ListDeliveredTransport(qCtx, agentID)
	cancel()
	var wakeIDs, otherIDs []string
	seen := map[string]bool{}
	if err == nil {
		for _, w := range waiting {
			if w.ID == "" || seen[w.ID] {
				continue
			}
			seen[w.ID] = true
			if w.Wake {
				wakeIDs = append(wakeIDs, w.ID)
			} else {
				otherIDs = append(otherIDs, w.ID)
			}
		}
	}
	if msg.ID != "" && !seen[msg.ID] {
		if msg.Wake {
			wakeIDs = append([]string{msg.ID}, wakeIDs...)
		} else {
			otherIDs = append(otherIDs, msg.ID)
		}
	}
	ids := append(wakeIDs, otherIDs...)
	return formatNudgeMessage(ids), ids
}

// buildFullTextWake builds a single prompt containing every waiting queued/pushed
// message in full (wake messages first), plus "Also handle cb:... above." for any
// waiting delivered_transport messages already in session context.
func (s *Server) buildFullTextWake(ctx context.Context, agentID string, msg delivery.Message) (string, []string) {
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	waiting, err := s.broker.ListUnseen(qCtx, agentID)
	cancel()

	var wakeFull, otherFull []delivery.Message
	var dtIDs []string
	seen := map[string]bool{}
	if err == nil {
		for _, w := range waiting {
			if w.ID == "" || seen[w.ID] {
				continue
			}
			seen[w.ID] = true
			if w.ID != msg.ID {
				if st, _ := s.broker.DeliveryState(agentID, w.ID); st == "delivered_transport" {
					dtIDs = append(dtIDs, w.ID)
					continue
				}
			}
			if w.Wake {
				wakeFull = append(wakeFull, w)
			} else {
				otherFull = append(otherFull, w)
			}
		}
	}
	if msg.ID != "" && !seen[msg.ID] {
		if msg.Wake {
			wakeFull = append([]delivery.Message{msg}, wakeFull...)
		} else {
			otherFull = append(otherFull, msg)
		}
	}

	fullMsgs := append(wakeFull, otherFull...)
	var parts []string
	var coveredIDs []string
	for _, m := range fullMsgs {
		parts = append(parts, formatFramedMessage(m))
		if m.ID != "" {
			coveredIDs = append(coveredIDs, m.ID)
		}
	}
	if len(dtIDs) > 0 {
		parts = append(parts, formatAlsoHandleMessage(dtIDs))
		coveredIDs = append(coveredIDs, dtIDs...)
	}
	if len(parts) == 0 {
		return formatFramedMessage(msg), nil
	}
	return strings.Join(parts, "\n\n"), coveredIDs
}

// sendWithStateCheck waits for terminal readiness (when supported by ReadyWaker) and ALWAYS
// serializes check + send + markWakeDelivered per agent so concurrent wakes cannot double-type:
//   - seen_in_turn / completed -> skips typing completely (returns skipped=true, nil)
//   - delivered_transport      -> sends a short nudge naming every waiting delivered_transport cb:ID (wake first)
//   - queued / pushed / ""     -> sends every waiting queued/pushed message in full (wake first),
//     plus "Also handle ..." for any waiting delivered_transport IDs
var errAgentStopping = errors.New("agent is going to sleep")

// sendWithStateCheck checks delivery state under a per-agent lock right before typing,
// preventing duplicate wakes and choosing nudge vs full-text delivery accurately.
func (s *Server) sendWithStateCheck(ctx context.Context, agentID, ref string, msg delivery.Message, waker launcher.Waker) (skipped bool, nudgeOnly bool, nudgedIDs []string, err error) {
	if s.isWakeDelivered(msg.ID) {
		return true, false, nil, nil
	}
	if s.isAgentStopping(agentID) {
		return false, false, nil, errAgentStopping
	}
	if rw, ok := waker.(launcher.ReadyWaker); ok {
		for {
			readyState, rErr := rw.WaitReady(ctx, ref)
			if rErr != nil {
				return false, false, nil, rErr
			}
			unlock := s.lockAgentSend(agentID)
			if s.isAgentStopping(agentID) {
				unlock()
				return false, false, nil, errAgentStopping
			}
			if s.isWakeDelivered(msg.ID) {
				unlock()
				return true, false, nil, nil
			}
			state, _ := s.broker.DeliveryState(agentID, msg.ID)
			if state == "seen_in_turn" || state == "completed" {
				unlock()
				return true, false, nil, nil
			}
			nudgeOnly = false
			nudgedIDs = nil
			var textToSend string
			if state == "delivered_transport" {
				nudgeOnly = true
				textToSend, nudgedIDs = s.buildNudge(ctx, agentID, msg)
			} else {
				textToSend, nudgedIDs = s.buildFullTextWake(ctx, agentID, msg)
			}
			sErr := rw.SendReady(ctx, ref, readyState, textToSend)
			if sErr == nil {
				s.markWakeDelivered(msg.ID)
				for _, id := range nudgedIDs {
					s.markWakeDelivered(id)
				}
				unlock()
				return false, nudgeOnly, nudgedIDs, nil
			}
			unlock()
			// Safe transient refusal (e.g. hc exit 5 "nothing was typed" while terminal settles): retry while ctx allows.
			if errors.Is(sErr, launcher.ErrTerminalNotReady) && !errors.Is(sErr, launcher.ErrTerminalNotFound) && !errors.Is(sErr, launcher.ErrTerminalBlocked) {
				select {
				case <-ctx.Done():
					return false, nudgeOnly, nil, sErr
				case <-time.After(250 * time.Millisecond):
					continue
				}
			}
			return false, nudgeOnly, nil, sErr
		}
	}

	unlock := s.lockAgentSend(agentID)
	defer unlock()
	if s.isAgentStopping(agentID) {
		return false, false, nil, errAgentStopping
	}
	if s.isWakeDelivered(msg.ID) {
		return true, false, nil, nil
	}
	state, _ := s.broker.DeliveryState(agentID, msg.ID)
	if state == "seen_in_turn" || state == "completed" {
		return true, false, nil, nil
	}
	var textToSend string
	if state == "delivered_transport" {
		nudgeOnly = true
		textToSend, nudgedIDs = s.buildNudge(ctx, agentID, msg)
	} else {
		textToSend, nudgedIDs = s.buildFullTextWake(ctx, agentID, msg)
	}
	sErr := waker.Send(ctx, ref, textToSend)
	if sErr == nil {
		s.markWakeDelivered(msg.ID)
		for _, id := range nudgedIDs {
			s.markWakeDelivered(id)
		}
	}
	return false, nudgeOnly, nudgedIDs, sErr
}

func (s *Server) deliverOrRecover(agentID string, msg delivery.Message) {
	if s.isWakeDelivered(msg.ID) {
		return
	}
	schedID := extractScheduleID(msg)
	if schedID != "" {
		s.trackScheduleMsg(msg.ID, schedID)
	}

	waker, hasWaker := s.launcher.(launcher.Waker)
	ref := s.getTerminal(agentID)
	if ref == "" {
		ag, err := s.store.GetAgent(agentID)
		if err != nil {
			s.markScheduleQueued(schedID, "agent not found")
			return
		}
		if ag.Status == "held" {
			s.markScheduleQueued(schedID, "agent is held")
			return
		}
		if ag.Status == "online" {
			// If StartAgent or SleepAgent is currently in flight (e.g. MintLaunch already set
			// status='online' before launcher.Launch finished setting terminal_ref), wait for
			// it to release startMu, then re-read BOTH terminal_ref and the agent row.
			startMu := s.agentStartLock(agentID)
			startMu.Lock()
			startMu.Unlock()
			ref = s.getTerminal(agentID)
			if ref == "" {
				ag2, err2 := s.store.GetAgent(agentID)
				if err2 != nil {
					s.markScheduleQueued(schedID, "agent not found")
					return
				}
				ag = ag2
				if ag.Status == "held" {
					s.markScheduleQueued(schedID, "agent is held")
					return
				}
			}
		}
		if ref == "" && ag.Status == "online" {
			// If this online agent lost its terminal_ref (e.g. after a restart or transient error),
			// try adopting its live Herdr terminal by name before giving up.
			if finder, ok := s.launcher.(launcher.TerminalFinder); ok {
				findCtx, findCancel := context.WithTimeout(context.Background(), 2*time.Second)
				info, addr, fErr := finder.FindByName(findCtx, ag.CanonicalName)
				findCancel()
				if fErr == nil && addr != "" && verifyTerminalForAdoption(ag, info) == "" {
					s.setTerminal(ag.ID, addr)
					s.log.Info("wake.adopted_terminal", "agent", ag.ID, "terminal", addr, "msg", msg.ID)
					ref = addr
				}
			}
			if ref == "" {
				s.log.Info("wake.skipped_no_terminal", "agent", agentID, "msg", msg.ID, "status", ag.Status)
				s.markScheduleQueued(schedID, "agent is online without a terminal; queued for hook pull")
				return
			}
		}
		if ref == "" && ag.RetiredAt == 0 && (ag.RunStyle == "workday" || ag.RunStyle == "always-on" || ag.RunStyle == "wake-on-message" || ag.RunStyle == "one-shot") {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			res, startErr := s.StartAgent(ctx, agentID, false, false)
			cancel()
			if startErr != nil {
				s.log.Info("wake.start_error", "agent", agentID, "err", startErr.Error())
				s.handleStartOrWakeFailure(agentID, "", msg, schedID, startErr, false)
				return
			}
			if st, _ := res["status"].(string); st == "queued_cap" {
				s.markScheduleQueued(schedID, "live agent cap reached; queued for next slot")
				return
			}
			ref = s.getTerminal(agentID)
		}
	}
	if ref == "" || !hasWaker {
		s.markScheduleQueued(schedID, "queued for hook delivery (no terminal waker)")
		return
	}

	// If this agent is already stuck and being watched, queue without burning another full wake timeout.
	if s.hasRecoveryWatcher(agentID, ref) {
		s.enqueuePendingWake(agentID, pendingWake{msg: msg, scheduleID: schedID})
		if schedID != "" {
			s.markScheduleWakeFailed(schedID, agentID, fmt.Errorf("agent is still stuck on start screen"))
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), s.wakeTimeout())
	skipped, _, nudgedIDs, err := s.sendWithStateCheck(ctx, agentID, ref, msg, waker)
	cancel()
	if err == nil && !skipped {
		s.setAgentLiveState(context.Background(), agentID, "working", msg.Text, true)
	}
	if err != nil {
		if errors.Is(err, errAgentStopping) {
			// Agent started going to sleep while we held its old ref; re-enter deliverOrRecover
			// so it waits on StartAgent for the old terminal to stop and then wakes a fresh one.
			s.deliverOrRecover(agentID, msg)
			return
		}
		s.log.Info("wake.error", "agent", agentID, "terminal", ref, "err", err.Error())
		if errors.Is(err, launcher.ErrTerminalNotFound) {
			s.setTerminal(agentID, "")
			offCtx, offCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = s.store.UpdateAgentFields(offCtx, agentID, func(a *store.Agent) {
				if a.RetiredAt == 0 && (a.Status == "online" || a.Status == "stuck") {
					a.Status = "offline"
					a.Busy = false
				}
			})
			offCancel()
		}
		curGen := s.currentAgentGen(agentID)
		everReady := s.isLaunchReady(agentID, curGen)

		// Uncertain send (failed during/after hc send): NEVER retry automatically to avoid double execution.
		if !isSafeNotReadyError(err) {
			s.markWakeDelivered(msg.ID)
			s.handleUncertainSend(agentID, ref, msg, schedID, err)
			return
		}

		// Inspect terminal status if available to distinguish busy ("working") from stuck/blocked.
		termStatus := ""
		if !errors.Is(err, launcher.ErrTerminalNotFound) {
			if ctrl, ok := s.launcher.(launcher.Controller); ok {
				iCtx, iCancel := context.WithTimeout(context.Background(), 2*time.Second)
				if info, iErr := ctrl.Inspect(iCtx, ref); iErr == nil {
					termStatus = strings.ToLower(strings.TrimSpace(info.Status))
					if termStatus == "idle" || termStatus == "done" || launcher.IsShellStillRunningReady(termStatus, info.StatusMsg) {
						s.markLaunchReady(agentID, curGen)
						everReady = true
					}
				}
				iCancel()
			}
		}

		// Busy agent (launch was already ready, or terminal is actively working):
		// NOT stuck! Leave status online, send NO alert, let Stop hook deliver the queued message.
		if !errors.Is(err, launcher.ErrTerminalNotFound) && ((everReady && termStatus != "blocked") || termStatus == "working") {
			s.markScheduleQueued(schedID, "agent busy; queued for next turn")
			return
		}

		// Stuck start (launch has never been ready, blocked on startup screen, or terminal vanished).
		s.handleStartOrWakeFailure(agentID, ref, msg, schedID, err, everReady)
		return
	}

	s.markWakeDelivered(msg.ID)
	for _, id := range nudgedIDs {
		s.markWakeDelivered(id)
	}
	s.markLaunchReady(agentID, s.currentAgentGen(agentID))
	if schedID != "" {
		s.markScheduleDelivered(schedID, "")
	}
	s.clearStuckStateIfOnline(agentID)
	if skipped {
		s.log.Info("wake.skipped_already_seen", "agent", agentID, "terminal", ref, "msg", msg.ID)
	}
}

func (s *Server) handleUncertainSend(agentID, ref string, msg delivery.Message, schedID string, sendErr error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	agentLabel, agentSpace := s.agentLabelAndSpace(agentID)
	if schedID != "" {
		s.markScheduleSendUncertain(schedID, agentID, sendErr)
	}
	var bodyParts []string
	if schedID != "" {
		bodyParts = append(bodyParts, fmt.Sprintf("Delivery of schedule %s (message %s) to %s failed while sending.", schedID, msg.ID, agentLabel))
	} else {
		bodyParts = append(bodyParts, fmt.Sprintf("Delivery of message %s to %s failed while sending.", msg.ID, agentLabel))
	}
	bodyParts = append(bodyParts, fmt.Sprintf("Terminal: %s | Error: %s", ref, sendErr.Error()))
	bodyParts = append(bodyParts, "Because it is unknown whether the text was already typed, Crewbell will NOT retry automatically (to avoid double execution). Please check the agent and re-run manually if needed.")

	_, _ = s.store.CreateInboxItem(ctx, store.InboxItem{
		Kind:    "fyi",
		AgentID: agentID,
		Space:   agentSpace,
		RefID:   "uncertain:" + msg.ID,
		Title:   fmt.Sprintf("Send uncertain: %s", agentLabel),
		Body:    strings.Join(bodyParts, "\n\n"),
		Options: []string{"Dismiss"},
	})
}

func (s *Server) agentLabelAndSpace(agentID string) (string, string) {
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
	if agentName != agentID {
		return fmt.Sprintf("%s (%s)", agentName, agentID), agentSpace
	}
	return agentName, agentSpace
}

func (s *Server) handleStartOrWakeFailure(agentID, ref string, msg delivery.Message, schedID string, wakeErr error, launchWasEverReady bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	agentLabel, agentSpace := s.agentLabelAndSpace(agentID)

	// Capture terminal screen ONLY when this launch has never been ready, and redact secrets.
	screenText := ""
	if ref != "" && !launchWasEverReady {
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

	if schedID != "" {
		s.markScheduleWakeFailed(schedID, agentID, wakeErr)
	}

	// Queue waiting message for single-delivery once the agent is ready.
	s.enqueuePendingWake(agentID, pendingWake{msg: msg, scheduleID: schedID})

	// Send the owner an Inbox card + Web Push (deduped while an open stuck or resume_missing card exists for this agent).
	if isMissingConversationOutput(screenText) {
		return
	}
	stuckRef := "stuck:" + agentID
	blockedRef := "blocked:" + agentID
	alreadyOpen := false
	if openItems, err := s.store.ListInbox("open"); err == nil {
		for _, it := range openItems {
			if it.RefID == stuckRef || it.RefID == blockedRef || (it.Kind == "resume_missing" && it.AgentID == agentID) {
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
		if !launchWasEverReady {
			if screenText != "" {
				bodyParts = append(bodyParts, "Screen shows:\n"+screenText)
			} else {
				bodyParts = append(bodyParts, "Screen shows: (unavailable)")
			}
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
			if errors.Is(err, launcher.ErrTerminalNotFound) {
				s.setTerminal(agentID, "")
				offCtx, offCancel := context.WithTimeout(context.Background(), 3*time.Second)
				_, _ = s.store.UpdateAgentFields(offCtx, agentID, func(a *store.Agent) {
					if a.Status == "stuck" {
						a.Status = "offline"
					}
				})
				offCancel()
				return
			}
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
		if st == "idle" || st == "done" || launcher.IsShellStillRunningReady(st, info.StatusMsg) {
			s.markLaunchReady(agentID, s.currentAgentGen(agentID))
			if s.flushPendingWakes(agentID, ref, ctrl) {
				return
			}
		}
	}
}

// flushPendingWakes delivers each waiting message for agentID once and only once.
//   - If already seen_in_turn/completed -> skips completely.
//   - If already delivered_transport (e.g. SessionStart hook already injected the text) ->
//     sends only a short nudge ("Please handle cb:m123 above.") instead of re-typing the full text.
//   - If Send fails with an uncertain outcome -> NEVER retries; alerts the owner.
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
		state, _ := s.broker.DeliveryState(agentID, pw.msg.ID)
		if state == "seen_in_turn" || state == "completed" {
			s.markWakeDelivered(pw.msg.ID)
			if pw.scheduleID != "" {
				s.markScheduleDelivered(pw.scheduleID, "delivered after start recovery")
			}
			continue
		}

		sendCtx, cancel := context.WithTimeout(context.Background(), s.wakeTimeout())
		skipped, nudgeOnly, nudgedIDs, err := s.sendWithStateCheck(sendCtx, agentID, ref, pw.msg, waker)
		cancel()
		if err != nil {
			if !isSafeNotReadyError(err) {
				// Unknown whether text was already typed: do NOT retry; alert the owner and drop from retry queue.
				s.markWakeDelivered(pw.msg.ID)
				s.handleUncertainSend(agentID, ref, pw.msg, pw.scheduleID, err)
				continue
			}
			s.log.Info("wake.recovery_retry", "agent", agentID, "terminal", ref, "msg", pw.msg.ID, "err", err.Error())
			remaining = append(remaining, queue[i:]...)
			break
		}

		s.markWakeDelivered(pw.msg.ID)
		for _, id := range nudgedIDs {
			s.markWakeDelivered(id)
		}
		if !skipped && !nudgeOnly {
			ackCtx, ackCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = s.broker.Ack(ackCtx, agentID, []string{pw.msg.ID}, "transport", nil)
			ackCancel()
		}
		if pw.scheduleID != "" {
			s.markScheduleDelivered(pw.scheduleID, "delivered after start recovery")
		}
		s.log.Info("wake.recovered", "agent", agentID, "terminal", ref, "msg", pw.msg.ID, "nudge_only", nudgeOnly, "skipped", skipped)
	}

	s.wakeMu.Lock()
	if len(remaining) == 0 {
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

// RecoverStuckWakes scans sleeping/offline agents for waking messages left queued/pushed
// (for example, a message stranded on an older build or after a restart). On startup
// (isStartup=true) it performs one-time immediate recovery; on periodic ticks (isStartup=false)
// it waits a short grace period so it never races normal in-flight delivery.
// Safety invariants:
//   - Never touches agents with status="online" (owner-terminal sessions have no terminal_ref).
//   - Never runs while at max_live_agents or for agents already in wakeQueue / with an open cap/stuck card.
//   - Never resends messages already read (seen_in_turn/completed) or injected (delivered_transport).
//   - Caps retries at 3 attempts per message ID so a permanently failing start does not loop forever.
func (s *Server) RecoverStuckWakes(ctx context.Context, isStartup bool) int {
	if s.launcher == nil || !s.launcher.Available() || s.store == nil || s.broker == nil {
		return 0
	}
	if s.countLiveAgents() >= s.maxLiveAgents() {
		return 0
	}
	agents, err := s.store.ListAgents("")
	if err != nil {
		return 0
	}

	openCardRefs := make(map[string]bool)
	if openItems, err := s.store.ListInbox("open"); err == nil {
		for _, it := range openItems {
			if it.RefID != "" {
				openCardRefs[it.RefID] = true
			}
		}
	}

	now := time.Now()
	const periodicGrace = 15 * time.Second
	const maxRecoverAttempts = 3
	recovered := 0

	for _, a := range agents {
		if ctx.Err() != nil {
			break
		}
		if a.RetiredAt != 0 || a.Status == "held" || a.Status == "online" || a.Status == "stuck" {
			continue
		}
		if a.RunStyle != "workday" && a.RunStyle != "always-on" && a.RunStyle != "wake-on-message" && a.RunStyle != "one-shot" {
			continue
		}
		if s.isAgentStopping(a.ID) || s.isInWakeQueue(a.ID) {
			continue
		}
		if openCardRefs["cap:"+a.ID] || openCardRefs["stuck:"+a.ID] || openCardRefs["blocked:"+a.ID] {
			continue
		}
		if ref := s.getTerminal(a.ID); ref != "" {
			continue
		}

		msgs, err := s.broker.ListUnseen(ctx, a.ID)
		if err != nil || len(msgs) == 0 {
			continue
		}

		var sleepCutoff int64
		if a.Status == "sleeping" {
			if h, herr := s.store.LatestHandoff(a.ID); herr == nil && h.CreatedAt > 0 {
				sleepCutoff = h.CreatedAt
			}
		}

		var target *delivery.Message
		for i := range msgs {
			m := msgs[i]
			if !m.Wake || s.isWakeDelivered(m.ID) {
				continue
			}
			s.wakeMu.Lock()
			attempts := s.stuckRecoverAttempts[m.ID]
			s.wakeMu.Unlock()
			if attempts >= maxRecoverAttempts {
				continue
			}
			state, _ := s.broker.DeliveryState(a.ID, m.ID)
			// Only recover genuinely undelivered messages; never resend delivered_transport, seen_in_turn, or completed.
			if state != "queued" && state != "pushed" {
				continue
			}
			if !isStartup && m.Ts > 0 && now.Sub(time.Unix(m.Ts, 0)) < periodicGrace {
				continue
			}
			// Respect explicit sleep: do not wake a sleeping agent for messages that were already unread before it slept.
			if sleepCutoff > 0 && m.Ts > 0 && m.Ts < sleepCutoff {
				continue
			}
			msgCopy := m
			target = &msgCopy
			break
		}
		if target == nil {
			continue
		}

		s.wakeMu.Lock()
		s.stuckRecoverAttempts[target.ID]++
		s.wakeMu.Unlock()

		s.log.Info("wake.recover_stuck", "agent", a.ID, "msg", target.ID, "startup", isStartup, "prev_status", a.Status)
		recovered++
		go s.deliverOrRecover(a.ID, *target)
	}
	return recovered
}
