package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

const defaultBlockedAlertDelay = 60 * time.Second

type blockedAgentState struct {
	terminalRef    string
	questionSig    string
	firstBlockedAt time.Time
	alertSent      bool
	inboxID        string
}

func isBlockedAlertRef(refID string) bool {
	return strings.HasPrefix(refID, "blocked:")
}

// isBlockedCardDisallowedResolution returns true when a caller attempts to
// approve or deny a blocked-terminal alert card (only dismiss is allowed;
// the terminal question itself must be answered on the PC).
func isBlockedCardDisallowedResolution(rawRes string) bool {
	s := strings.ToLower(strings.TrimSpace(rawRes))
	if s == "" || s == "dismiss" || s == "dismissed" {
		return false
	}
	return true
}

func (s *Server) blockedNow() time.Time {
	if s.blockedNowFn != nil {
		return s.blockedNowFn()
	}
	return time.Now()
}

func (s *Server) blockedDelay() time.Duration {
	if s.blockedAlertDelay > 0 {
		return s.blockedAlertDelay
	}
	return defaultBlockedAlertDelay
}

func blockedQuestionSignature(tool, cmd, rawScreen string) string {
	normCmd := strings.Join(strings.Fields(cmd), " ")
	if normCmd != "" {
		return tool + "\n" + normCmd
	}
	clean := ansiEscapeRe.ReplaceAllString(rawScreen, "")
	lines := strings.Split(strings.ReplaceAll(clean, "\r\n", "\n"), "\n")
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	return tool + "\n" + strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")
}

// SweepBlockedQuestions checks all live agent terminals. When any agent (Claude or
// Antigravity) has been continuously "blocked" at the same terminal question for at
// least blockedAlertDelay (default 1 minute), it creates one Inbox card (no buttons,
// secrets redacted) and one phone alert, replacing any open "Start stuck" card for
// that agent. If the question changes to a new one, the old card closes and a new
// 1-minute timer starts. Once the agent is no longer blocked, the card closes
// automatically without an FYI. Transient inspect/read errors leave existing state intact.
func (s *Server) SweepBlockedQuestions(ctx context.Context) {
	if s.store == nil {
		return
	}
	ctrl, hasCtrl := s.launcher.(launcher.Controller)
	if !hasCtrl {
		return
	}

	agents, err := s.store.ListAgents("")
	if err != nil {
		return
	}
	openItems, _ := s.store.ListInbox("open")
	openBlockedByAgent := make(map[string]store.InboxItem)
	openStuckByAgent := make(map[string][]store.InboxItem)
	for _, it := range openItems {
		if strings.HasPrefix(it.RefID, "blocked:") {
			aid := strings.TrimPrefix(it.RefID, "blocked:")
			openBlockedByAgent[aid] = it
		} else if strings.HasPrefix(it.RefID, "stuck:") {
			aid := strings.TrimPrefix(it.RefID, "stuck:")
			openStuckByAgent[aid] = append(openStuckByAgent[aid], it)
		}
	}

	now := s.blockedNow()
	delay := s.blockedDelay()
	seenAgents := make(map[string]bool, len(agents))

	for _, ag := range agents {
		seenAgents[ag.ID] = true
		ref := s.getTerminal(ag.ID)
		if ref == "" {
			s.blockedMu.Lock()
			delete(s.blockedSince, ag.ID)
			s.blockedMu.Unlock()
			if openCard, ok := openBlockedByAgent[ag.ID]; ok {
				_, _ = s.store.DismissInboxItem(ctx, openCard.ID, "Answered in terminal")
				s.log.Info("blocked_alert.closed", "agent", ag.ID, "item", openCard.ID)
			}
			continue
		}

		iCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		info, iErr := ctrl.Inspect(iCtx, ref)
		cancel()
		if iErr != nil {
			if errors.Is(iErr, launcher.ErrTerminalNotFound) {
				s.blockedMu.Lock()
				delete(s.blockedSince, ag.ID)
				s.blockedMu.Unlock()
				if openCard, ok := openBlockedByAgent[ag.ID]; ok {
					_, _ = s.store.DismissInboxItem(ctx, openCard.ID, "Terminal ended")
					s.log.Info("blocked_alert.closed", "agent", ag.ID, "item", openCard.ID)
				}
			}
			// Transient inspect error: leave existing card and timer untouched.
			continue
		}

		if !strings.EqualFold(info.Status, "blocked") {
			s.blockedMu.Lock()
			delete(s.blockedSince, ag.ID)
			s.blockedMu.Unlock()
			if openCard, ok := openBlockedByAgent[ag.ID]; ok {
				_, _ = s.store.DismissInboxItem(ctx, openCard.ID, "Answered in terminal")
				s.log.Info("blocked_alert.closed", "agent", ag.ID, "item", openCard.ID)
			}
			continue
		}

		// Agent terminal is currently blocked. Read the screen to identify the question.
		rCtx, rCancel := context.WithTimeout(ctx, 2*time.Second)
		rawScreen, rErr := ctrl.Read(rCtx, ref)
		rCancel()
		if rErr != nil {
			// Transient read error: leave existing card and timer untouched.
			continue
		}

		toolLabel, rawCmd := extractBlockedQuestionFromScreen(rawScreen)
		sig := blockedQuestionSignature(toolLabel, rawCmd, rawScreen)

		var supersededCardID string
		s.blockedMu.Lock()
		st := s.blockedSince[ag.ID]
		if st == nil || st.terminalRef != ref {
			st = &blockedAgentState{
				terminalRef:    ref,
				questionSig:    sig,
				firstBlockedAt: now,
			}
			s.blockedSince[ag.ID] = st
			if openCard, ok := openBlockedByAgent[ag.ID]; ok {
				st.alertSent = true
				st.inboxID = openCard.ID
			}
		} else if st.questionSig != sig {
			// A different question is now on screen: close the old card and start a new 1-minute timer.
			if openCard, ok := openBlockedByAgent[ag.ID]; ok {
				supersededCardID = openCard.ID
			}
			st = &blockedAgentState{
				terminalRef:    ref,
				questionSig:    sig,
				firstBlockedAt: now,
			}
			s.blockedSince[ag.ID] = st
		}
		shouldAlert := !st.alertSent && now.Sub(st.firstBlockedAt) >= delay
		if shouldAlert {
			st.alertSent = true
		}
		s.blockedMu.Unlock()

		if supersededCardID != "" {
			_, _ = s.store.DismissInboxItem(ctx, supersededCardID, "Answered in terminal")
			delete(openBlockedByAgent, ag.ID)
			s.log.Info("blocked_alert.superseded", "agent", ag.ID, "item", supersededCardID)
		}

		if !shouldAlert {
			continue
		}

		redactedCmd := redactScreenSecrets(strings.TrimSpace(rawCmd))

		agentName := strings.TrimSpace(ag.CanonicalName)
		if agentName == "" {
			agentName = ag.ID
		}
		space := strings.TrimSpace(ag.Space)
		if space == "" {
			space = "default"
		}

		// Replace any open "Start stuck" card for this agent so the owner sees only the real question.
		for _, stuckIt := range openStuckByAgent[ag.ID] {
			_, _ = s.store.DismissInboxItem(ctx, stuckIt.ID, "Replaced by terminal question alert")
		}

		var body strings.Builder
		if toolLabel == "terminal question" {
			body.WriteString(fmt.Sprintf("%s is waiting at a terminal question.\n\n", agentName))
		} else {
			body.WriteString(fmt.Sprintf("%s wants to use %s.\n\n", agentName, toolLabel))
		}
		if redactedCmd != "" {
			body.WriteString("Command:\n")
			body.WriteString(redactedCmd)
			body.WriteString("\n\n")
		} else {
			body.WriteString("Could not read the command from the terminal.\n\n")
		}
		if s.hasAnswerableHookQuestion(ag.ID) {
			body.WriteString("Open the chat or terminal to answer.")
		} else {
			body.WriteString("Answer this in the terminal.")
		}

		created, cErr := s.store.CreateInboxItem(ctx, store.InboxItem{
			Kind:    "permission",
			AgentID: ag.ID,
			Space:   space,
			RefID:   "blocked:" + ag.ID,
			Title:   fmt.Sprintf("%s needs an answer (%s)", agentName, toolLabel),
			Body:    body.String(),
			Options: nil, // No buttons, no keys
		})
		if cErr != nil {
			s.blockedMu.Lock()
			if cur := s.blockedSince[ag.ID]; cur != nil && cur.questionSig == sig {
				cur.alertSent = false
			}
			s.blockedMu.Unlock()
			continue
		}
		s.blockedMu.Lock()
		if cur := s.blockedSince[ag.ID]; cur != nil && cur.questionSig == sig {
			cur.inboxID = created.ID
		}
		s.blockedMu.Unlock()
		s.log.Info("blocked_alert.created", "agent", ag.ID, "item", created.ID, "tool", toolLabel, "has_command", redactedCmd != "")
	}

	// Close any orphaned blocked:<agentID> cards whose agent was retired/removed.
	for aid, openCard := range openBlockedByAgent {
		if !seenAgents[aid] {
			s.blockedMu.Lock()
			delete(s.blockedSince, aid)
			s.blockedMu.Unlock()
			_, _ = s.store.DismissInboxItem(ctx, openCard.ID, "Agent no longer running")
		}
	}
}

func stripBlockedBoxBorders(line string) string {
	s := strings.TrimSpace(line)
	s = strings.TrimLeft(s, "│┃║")
	s = strings.TrimRight(s, "│┃║")
	return strings.TrimSpace(s)
}

func isBlockedBoxRuleLine(line string) bool {
	s := strings.TrimSpace(line)
	if s == "" {
		return false
	}
	for _, r := range s {
		switch r {
		case '─', '━', '═', '╌', '╍', '┄', '┅', '┈', '┉',
			'╭', '╮', '╰', '╯', '┌', '┐', '└', '┘', '├', '┤', '┬', '┴', '┼', '-', '=':
		default:
			return false
		}
	}
	return true
}

// extractBlockedQuestionFromScreen parses the tool name and command text from either
// an Antigravity permission prompt or a Claude Code permission prompt.
// Returns ("terminal question", "") when the command cannot be read reliably.
func extractBlockedQuestionFromScreen(rawScreen string) (tool string, command string) {
	clean := ansiEscapeRe.ReplaceAllString(rawScreen, "")
	lines := strings.Split(strings.ReplaceAll(clean, "\r\n", "\n"), "\n")
	if len(lines) > 60 {
		lines = lines[len(lines)-60:]
	}

	// 1. Antigravity box: "Requesting permission for:" ... "Run this command?"
	for i := len(lines) - 1; i >= 0; i-- {
		low := strings.ToLower(stripBlockedBoxBorders(lines[i]))
		if low == "run this command?" || strings.Contains(low, "run this command?") {
			var cmdLines []string
			for j := i - 1; j >= 0 && i-j <= 30; j-- {
				raw := strings.TrimSpace(lines[j])
				if isBlockedBoxRuleLine(raw) {
					if len(cmdLines) > 0 {
						break
					}
					continue
				}
				ln := stripBlockedBoxBorders(raw)
				if ln == "" {
					if len(cmdLines) > 0 {
						break
					}
					continue
				}
				lLow := strings.ToLower(ln)
				if lLow == "command" || lLow == "run command" || lLow == "run_command" ||
					strings.HasPrefix(lLow, "requesting permission") ||
					strings.HasPrefix(lLow, "permission required") ||
					strings.HasPrefix(lLow, "tool:") {
					break
				}
				cmdLines = append(cmdLines, ln)
			}
			for l, r := 0, len(cmdLines)-1; l < r; l, r = l+1, r-1 {
				cmdLines[l], cmdLines[r] = cmdLines[r], cmdLines[l]
			}
			return "run_command", strings.TrimSpace(strings.Join(cmdLines, "\n"))
		}
	}

	// 2. Claude Code box: "Bash command" / tool header ... "Do you want to proceed?"
	for i := len(lines) - 1; i >= 0; i-- {
		low := strings.ToLower(stripBlockedBoxBorders(lines[i]))
		if strings.Contains(low, "do you want to proceed") || strings.Contains(low, "do you want to allow") {
			detectedTool := "terminal question"
			var cmdLines []string
			stopIdx := i - 1
			for j := i - 1; j >= 0 && i-j <= 30; j-- {
				stopIdx = j
				raw := strings.TrimSpace(lines[j])
				if isBlockedBoxRuleLine(raw) {
					if len(cmdLines) > 0 {
						break
					}
					continue
				}
				ln := stripBlockedBoxBorders(raw)
				if ln == "" {
					if len(cmdLines) > 0 {
						cmdLines = append(cmdLines, "")
					}
					continue
				}
				if isBlockedBoxRuleLine(ln) {
					if len(cmdLines) > 0 {
						break
					}
					continue
				}
				lLow := strings.ToLower(ln)
				if lLow == "bash command" || strings.HasPrefix(lLow, "bash(") {
					detectedTool = "Bash"
					break
				}
				if strings.HasPrefix(lLow, "edit ") || lLow == "edit file" {
					detectedTool = "Edit"
					break
				}
				if strings.HasPrefix(lLow, "write ") || lLow == "write file" {
					detectedTool = "Write"
					break
				}
				cmdLines = append(cmdLines, ln)
			}
			// If a box rule line stopped the scan, peek up to 2 lines above it for the tool header.
			if detectedTool == "terminal question" {
				for k := stopIdx - 1; k >= 0 && stopIdx-k <= 2; k-- {
					lLow := strings.ToLower(stripBlockedBoxBorders(lines[k]))
					if lLow == "bash command" || strings.HasPrefix(lLow, "bash(") {
						detectedTool = "Bash"
						break
					}
					if strings.HasPrefix(lLow, "edit ") || lLow == "edit file" {
						detectedTool = "Edit"
						break
					}
					if strings.HasPrefix(lLow, "write ") || lLow == "write file" {
						detectedTool = "Write"
						break
					}
				}
			}
			for l, r := 0, len(cmdLines)-1; l < r; l, r = l+1, r-1 {
				cmdLines[l], cmdLines[r] = cmdLines[r], cmdLines[l]
			}
			return detectedTool, strings.TrimSpace(strings.Join(cmdLines, "\n"))
		}
	}

	return "terminal question", ""
}
