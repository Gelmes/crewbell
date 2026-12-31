package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/crewbell/crewbell/internal/launcher"
)

const (
	defaultQuestionPassTTL         = 60 * time.Second
	defaultQuestionConfirmTimeout  = 6 * time.Second
	defaultQuestionHookWaitTimeout = 59 * time.Minute
	questionHistoryRetention       = 15 * time.Minute
	maxOpenQuestionsPerAgent       = 24
)

type questionHookDecision struct {
	Decision   string `json:"decision"`              // "allow" | "deny" | "passthrough" | "pending"
	Message    string `json:"message,omitempty"`     // optional reason for deny
	QuestionID string `json:"question_id,omitempty"` // returned with "pending" so the hook resumes the same question
}

type terminalQuestion struct {
	ID              string
	AgentID         string
	AgentName       string
	TerminalRef     string
	LaunchGen       int64
	Mode            string // "hook" (Claude PermissionRequest) | "keys" (Antigravity PreToolUse)
	Tool            string
	RawText         string
	RedactedText    string
	HasRedaction    bool
	HasUnsafeChars  bool
	ToolAllowed     bool
	ToolDenyReason  string
	RawDesc         string
	RedactedDesc    string
	ToolUseID       string
	CreatedAt       time.Time
	SeenBlocked     bool
	AlertSent       bool
	AlertClosed     bool
	AnsweredByPhone bool
	PhoneOption     string // "allow_once" | "deny"
	Resolved        bool
	ResolvedWhere   string // "pc" | "phone" | "timeout" | "restart"
	ResolvedAt      time.Time

	answerCh      chan questionHookDecision
	hookWriteErr  chan error
	postToolCh    chan struct{}
	postToolFired bool
	watchStarted  bool
	lastPollAt    time.Time
}

type questionPass struct {
	Token      string
	DeviceID   string
	QuestionID string
	IssuedAt   time.Time
	Used       bool
}

type clientQuestionOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type clientQuestionView struct {
	ID          string                 `json:"id"`
	HubID       string                 `json:"hub_id"`
	Tool        string                 `json:"tool"`
	Text        string                 `json:"text"`
	Description string                 `json:"description"`
	Options     []clientQuestionOption `json:"options"`
	Answerable  bool                   `json:"answerable"`
	Reason      string                 `json:"reason"`
	Pass        string                 `json:"pass"`
}

type questionManager struct {
	mu              sync.Mutex
	open            map[string][]*terminalQuestion // agent_id -> all unresolved questions/calls
	byID            map[string]*terminalQuestion   // question_id -> question (retained briefly for 409 answered)
	passes          map[string]*questionPass       // pass_token -> pass metadata
	agentLocks      map[string]*sync.Mutex         // agent_id -> serializes answer execution
	nowFn           func() time.Time
	passTTL         time.Duration
	confirmTimeout  time.Duration
	denyGraceWindow time.Duration
	hookWaitTimeout time.Duration
}

func newQuestionManager() *questionManager {
	return &questionManager{
		open:            make(map[string][]*terminalQuestion),
		byID:            make(map[string]*terminalQuestion),
		passes:          make(map[string]*questionPass),
		agentLocks:      make(map[string]*sync.Mutex),
		nowFn:           time.Now,
		passTTL:         defaultQuestionPassTTL,
		confirmTimeout:  defaultQuestionConfirmTimeout,
		denyGraceWindow: 400 * time.Millisecond,
		hookWaitTimeout: defaultQuestionHookWaitTimeout,
	}
}

func (qm *questionManager) now() time.Time {
	if qm.nowFn != nil {
		return qm.nowFn()
	}
	return time.Now()
}

func (qm *questionManager) lockAgent(agentID string) func() {
	qm.mu.Lock()
	m := qm.agentLocks[agentID]
	if m == nil {
		m = &sync.Mutex{}
		qm.agentLocks[agentID] = m
	}
	qm.mu.Unlock()
	m.Lock()
	return m.Unlock
}

func (qm *questionManager) pruneLocked(now time.Time) {
	cutoff := now.Add(-questionHistoryRetention)
	for id, q := range qm.byID {
		if q.Resolved && !q.ResolvedAt.IsZero() && q.ResolvedAt.Before(cutoff) {
			delete(qm.byID, id)
		}
	}
	for tok, p := range qm.passes {
		if p.IssuedAt.Before(cutoff) {
			delete(qm.passes, tok)
		}
	}
}

// register adds q to the agent's open list without discarding other still-open calls
// (so parallel tool calls in one reply are all preserved and matched individually).
func (qm *questionManager) register(q *terminalQuestion) {
	qm.mu.Lock()
	defer qm.mu.Unlock()
	now := qm.now()
	qm.pruneLocked(now)
	list := qm.open[q.AgentID]
	filtered := make([]*terminalQuestion, 0, len(list)+1)
	for _, existing := range list {
		if existing != nil && !existing.Resolved {
			filtered = append(filtered, existing)
		}
	}
	filtered = append(filtered, q)
	if len(filtered) > maxOpenQuestionsPerAgent {
		filtered = filtered[len(filtered)-maxOpenQuestionsPerAgent:]
	}
	qm.open[q.AgentID] = filtered
	qm.byID[q.ID] = q
}

func (qm *questionManager) getOpen(agentID string) []*terminalQuestion {
	qm.mu.Lock()
	defer qm.mu.Unlock()
	list := qm.open[agentID]
	out := make([]*terminalQuestion, 0, len(list))
	for _, q := range list {
		if q != nil && !q.Resolved {
			out = append(out, q)
		}
	}
	return out
}

func (qm *questionManager) getByID(id string) *terminalQuestion {
	qm.mu.Lock()
	defer qm.mu.Unlock()
	return qm.byID[id]
}

func (qm *questionManager) issuePass(deviceID, questionID string) string {
	qm.mu.Lock()
	defer qm.mu.Unlock()
	now := qm.now()
	qm.pruneLocked(now)
	tok := "qp_" + randomHex(16)
	qm.passes[tok] = &questionPass{
		Token:      tok,
		DeviceID:   deviceID,
		QuestionID: questionID,
		IssuedAt:   now,
	}
	return tok
}

func (qm *questionManager) markResolved(q *terminalQuestion, where string) bool {
	if q == nil {
		return false
	}
	qm.mu.Lock()
	defer qm.mu.Unlock()
	if q.Resolved {
		return false
	}
	q.Resolved = true
	q.ResolvedWhere = where
	q.ResolvedAt = qm.now()
	if list := qm.open[q.AgentID]; len(list) > 0 {
		kept := make([]*terminalQuestion, 0, len(list))
		for _, item := range list {
			if item != nil && item != q && !item.Resolved {
				kept = append(kept, item)
			}
		}
		if len(kept) == 0 {
			delete(qm.open, q.AgentID)
		} else {
			qm.open[q.AgentID] = kept
		}
	}
	return true
}

func (s *Server) routesQuestions() {
	// Agent hook endpoints (authenticated with agent launch token)
	s.mux.HandleFunc("POST /v1/agents/questions/wait", s.handleAgentQuestionWait)
	s.mux.HandleFunc("POST /v1/agents/questions/observe", s.handleAgentQuestionObserve)
	s.mux.HandleFunc("POST /v1/agents/questions/clear", s.handleAgentQuestionClear)

	// Phone client answer endpoint
	s.mux.HandleFunc("POST /v1/client/questions/{id}/answer", s.handleClientQuestionAnswer)
}

// validateAnswerableToolInput strictly allows ONLY Bash (Claude) and run_command (Antigravity),
// and ONLY when every field in tool_input is on a short known allowlist so nothing hidden
// (such as dangerouslyDisableSandbox or Edit/mail body fields) can ever be approved from the phone.
func validateAnswerableToolInput(mode, tool string, rawInput json.RawMessage) (cmdText, desc string, allowed bool, denyReason string) {
	t := strings.TrimSpace(tool)
	var m map[string]any
	if len(rawInput) > 0 {
		if err := json.Unmarshal(rawInput, &m); err != nil {
			return "", "", false, "Tool arguments could not be read; answer this in the terminal."
		}
	}

	// Never allow ExitPlanMode, AskUserQuestion, Edit, Write, or any non-shell tool.
	switch {
	case mode == "hook" && t == "Bash":
		if m == nil {
			return "", "", false, "Full command text is not available; answer this in the terminal."
		}
		for k := range m {
			switch k {
			case "command", "description", "timeout":
			default:
				cmd, _ := m["command"].(string)
				d, _ := m["description"].(string)
				return strings.TrimSpace(cmd), strings.TrimSpace(d), false,
					fmt.Sprintf("This command includes %q which is not shown here; answer this in the terminal.", k)
			}
		}
		cmd, _ := m["command"].(string)
		d, _ := m["description"].(string)
		if strings.TrimSpace(cmd) == "" {
			return "", strings.TrimSpace(d), false, "Full command text is not available; answer this in the terminal."
		}
		return strings.TrimSpace(cmd), strings.TrimSpace(d), true, ""

	case mode == "keys" && t == "run_command":
		if m == nil {
			return "", "", false, "Antigravity questions must be answered in the terminal."
		}
		cmd, _ := m["CommandLine"].(string)
		d, _ := m["toolSummary"].(string)
		// First version: Antigravity questions show alert + full command only (no buttons, no key sending).
		return strings.TrimSpace(cmd), strings.TrimSpace(d), false, "Antigravity questions must be answered in the terminal."

	default:
		// Non-shell tool (Edit, Write, ExitPlanMode, AskUserQuestion, MCP, etc.): display a short label, never buttons.
		label := ""
		if m != nil {
			for _, k := range []string{"file_path", "Path", "path", "command", "CommandLine", "url"} {
				if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
					label = strings.TrimSpace(v)
					break
				}
			}
		}
		return label, "", false, "Only shell commands can be answered from the phone; answer this in the terminal."
	}
}

func (s *Server) newTerminalQuestion(agentID string, launchGen int64, mode, tool string, rawInput json.RawMessage, toolUseID string) *terminalQuestion {
	agentName := agentID
	if a, err := s.store.GetAgent(agentID); err == nil && strings.TrimSpace(a.CanonicalName) != "" {
		agentName = a.CanonicalName
	}
	rawText, rawDesc, allowed, denyReason := validateAnswerableToolInput(mode, tool, rawInput)
	redText := redactScreenSecrets(rawText)
	redDesc := redactScreenSecrets(rawDesc)
	hasRedaction := (redText != rawText) || (redDesc != rawDesc)
	hasUnsafe := hasHiddenOrBidiRunes(rawText) || hasHiddenOrBidiRunes(rawDesc)
	q := &terminalQuestion{
		ID:             "q_" + randomHex(12),
		AgentID:        agentID,
		AgentName:      agentName,
		TerminalRef:    s.getTerminal(agentID),
		LaunchGen:      launchGen,
		Mode:           mode,
		Tool:           strings.TrimSpace(tool),
		RawText:        rawText,
		RedactedText:   redText,
		HasRedaction:   hasRedaction,
		HasUnsafeChars: hasUnsafe,
		ToolAllowed:    allowed,
		ToolDenyReason: denyReason,
		RawDesc:        rawDesc,
		RedactedDesc:   redDesc,
		ToolUseID:      strings.TrimSpace(toolUseID),
		CreatedAt:      s.questions.now(),
		postToolCh:     make(chan struct{}, 1),
	}
	if mode == "hook" {
		q.answerCh = make(chan questionHookDecision, 1)
		q.hookWriteErr = make(chan error, 1)
	}
	return q
}

// handleAgentQuestionWait is called by Claude Code's PermissionRequest hook.
// It supports repeated short waits (e.g. 25s) using the same question_id so Node fetch's
// 300s default headersTimeout never drops a long-waiting question (up to 1 hour).
// Timeout or error NEVER returns allow.
func (s *Server) handleAgentQuestionWait(w http.ResponseWriter, r *http.Request) {
	l, ok := s.authLaunch(w, r)
	if !ok {
		return
	}
	var body struct {
		QuestionID string          `json:"question_id"`
		WaitMS     int             `json:"wait_ms"`
		Tool       string          `json:"tool"`
		ToolUseID  string          `json:"tool_use_id"`
		ToolInput  json.RawMessage `json:"tool_input"`
		// Explicitly ignore permission_suggestions even if sent.
	}
	if err := readJSON(r, &body); err != nil {
		writeJSON(w, http.StatusOK, questionHookDecision{Decision: "passthrough"})
		return
	}

	var q *terminalQuestion
	if qid := strings.TrimSpace(body.QuestionID); qid != "" {
		existing := s.questions.getByID(qid)
		if existing == nil || existing.AgentID != l.AgentID || existing.LaunchGen != l.Generation {
			writeJSON(w, http.StatusOK, questionHookDecision{Decision: "passthrough"})
			return
		}
		s.questions.mu.Lock()
		resolved := existing.Resolved
		existing.lastPollAt = time.Now()
		s.questions.mu.Unlock()
		if resolved {
			// Drain any pending phone decision that arrived right between polls.
			select {
			case dec := <-existing.answerCh:
				if dec.Decision != "allow" && dec.Decision != "deny" {
					dec = questionHookDecision{Decision: "passthrough"}
				}
				dec.QuestionID = existing.ID
				raw, _ := json.Marshal(dec)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, wErr := w.Write(raw)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				select {
				case existing.hookWriteErr <- wErr:
				default:
				}
				return
			default:
				writeJSON(w, http.StatusOK, questionHookDecision{Decision: "passthrough"})
				return
			}
		}
		q = existing
	} else {
		q = s.newTerminalQuestion(l.AgentID, l.Generation, "hook", body.Tool, body.ToolInput, body.ToolUseID)
		q.lastPollAt = time.Now()
		s.questions.register(q)
		s.log.Info("question.open", "id", q.ID, "agent", q.AgentID, "mode", q.Mode, "tool", q.Tool,
			"allowed", q.ToolAllowed, "redacted", q.HasRedaction)
	}

	// Start a single background watcher per question (runs for the full question lifetime across polls).
	s.questions.mu.Lock()
	startWatch := !q.watchStarted
	if startWatch {
		q.watchStarted = true
	}
	s.questions.mu.Unlock()
	if startWatch {
		go s.watchHookQuestion(q)
	}

	waitDur := 25 * time.Second
	if body.WaitMS > 0 {
		waitDur = time.Duration(body.WaitMS) * time.Millisecond
		if waitDur > 30*time.Second {
			waitDur = 30 * time.Second
		}
	} else if s.questions.hookWaitTimeout < waitDur {
		waitDur = s.questions.hookWaitTimeout
	}

	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case dec := <-q.answerCh:
		if r.Context().Err() != nil {
			select {
			case q.hookWriteErr <- r.Context().Err():
			default:
			}
			return
		}
		if dec.Decision != "allow" && dec.Decision != "deny" {
			dec = questionHookDecision{Decision: "passthrough"}
		}
		dec.QuestionID = q.ID
		raw, _ := json.Marshal(dec)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, wErr := w.Write(raw)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case q.hookWriteErr <- wErr:
		default:
		}
	case <-r.Context().Done():
		// Hook was cancelled (e.g. answered on PC or Claude closed it).
		select {
		case q.hookWriteErr <- r.Context().Err():
		default:
		}
		s.questions.mu.Lock()
		byPhone := q.AnsweredByPhone
		s.questions.mu.Unlock()
		if !byPhone {
			if s.questions.markResolved(q, "pc") {
				s.closeQuestionAlert(q)
			}
		}
	case <-timer.C:
		// If total age exceeded hookWaitTimeout, expire cleanly; otherwise tell the hook to resume the same question_id.
		if time.Since(q.CreatedAt) >= s.questions.hookWaitTimeout {
			if s.questions.markResolved(q, "timeout") {
				s.closeQuestionAlert(q)
			}
			writeJSON(w, http.StatusOK, questionHookDecision{Decision: "passthrough", QuestionID: q.ID})
			return
		}
		writeJSON(w, http.StatusOK, questionHookDecision{Decision: "pending", QuestionID: q.ID})
	}
}

func (s *Server) watchHookQuestion(q *terminalQuestion) {
	time.Sleep(250 * time.Millisecond)
	ctrl, hasCtrl := s.launcher.(launcher.Controller)
	ticker := time.NewTicker(1200 * time.Millisecond)
	defer ticker.Stop()

	for {
		s.questions.mu.Lock()
		resolved := q.Resolved
		seenBlocked := q.SeenBlocked
		byPhone := q.AnsweredByPhone
		ref := q.TerminalRef
		lastPoll := q.lastPollAt
		created := q.CreatedAt
		s.questions.mu.Unlock()
		if resolved {
			return
		}
		if time.Since(created) >= s.questions.hookWaitTimeout || (!lastPoll.IsZero() && time.Since(lastPoll) > 45*time.Second) {
			if !byPhone {
				if s.questions.markResolved(q, "timeout") {
					s.closeQuestionAlert(q)
				}
			}
			return
		}
		if hasCtrl && ref != "" {
			iCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			info, err := ctrl.Inspect(iCtx, ref)
			cancel()
			if err == nil {
				if strings.EqualFold(info.Status, "blocked") {
					s.ensureQuestionAlert(q)
				} else if seenBlocked && !byPhone {
					if s.questions.markResolved(q, "pc") {
						s.closeQuestionAlert(q)
						select {
						case q.answerCh <- questionHookDecision{Decision: "passthrough"}:
						default:
						}
					}
					return
				}
			}
		}
		<-ticker.C
	}
}

// handleAgentQuestionObserve is called by Antigravity's PreToolUse hook.
// It returns immediately (never blocking tool execution) and records the tool call
// in the agent's open list so parallel commands are matched individually to the screen box.
func (s *Server) handleAgentQuestionObserve(w http.ResponseWriter, r *http.Request) {
	l, ok := s.authLaunch(w, r)
	if !ok {
		return
	}
	var body struct {
		Tool      string          `json:"tool"`
		ToolUseID string          `json:"tool_use_id"`
		ToolInput json.RawMessage `json:"tool_input"`
	}
	if err := readJSON(r, &body); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	q := s.newTerminalQuestion(l.AgentID, l.Generation, "keys", body.Tool, body.ToolInput, body.ToolUseID)
	s.questions.register(q)
	go s.watchObservedQuestion(q)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": q.ID})
}

func (s *Server) watchObservedQuestion(q *terminalQuestion) {
	time.Sleep(800 * time.Millisecond)
	ctrl, hasCtrl := s.launcher.(launcher.Controller)
	if !hasCtrl || q.TerminalRef == "" {
		return
	}
	ticker := time.NewTicker(1500 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.Now().Add(s.questions.hookWaitTimeout)
	for time.Now().Before(deadline) {
		s.questions.mu.Lock()
		resolved := q.Resolved
		seenBlocked := q.SeenBlocked
		byPhone := q.AnsweredByPhone
		s.questions.mu.Unlock()
		if resolved {
			return
		}
		iCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		info, err := ctrl.Inspect(iCtx, q.TerminalRef)
		cancel()
		if err == nil && strings.EqualFold(info.Status, "blocked") {
			// Always send the alert when stopped at a question, even without a command match or for non-run_command tools.
			s.ensureQuestionAlert(q)
		} else if seenBlocked && !byPhone {
			if s.questions.markResolved(q, "pc") {
				s.closeQuestionAlert(q)
			}
			return
		} else if !seenBlocked {
			// Tool ran without blocking; stop watching this call.
			return
		}
		<-ticker.C
	}
}

// handleAgentQuestionClear is called by PostToolUse hooks.
// It matches ONLY the finished call (by tool_use_id, or by exact tool+command when
// tool_use_id was omitted), signals proof of execution for phone-allow confirmation,
// and resolves PC-answered questions without clobbering phone-answered attribution.
func (s *Server) handleAgentQuestionClear(w http.ResponseWriter, r *http.Request) {
	l, ok := s.authLaunch(w, r)
	if !ok {
		return
	}
	var body struct {
		Tool      string          `json:"tool"`
		ToolUseID string          `json:"tool_use_id"`
		ToolInput json.RawMessage `json:"tool_input"`
	}
	_ = readJSON(r, &body)
	postID := strings.TrimSpace(body.ToolUseID)
	postTool := strings.TrimSpace(body.Tool)
	postCmd, _, _, _ := validateAnswerableToolInput("hook", postTool, body.ToolInput)
	if postCmd == "" {
		postCmd, _, _, _ = validateAnswerableToolInput("keys", postTool, body.ToolInput)
	}

	openList := s.questions.getOpen(l.AgentID)
	for _, q := range openList {
		if !postToolMatchesQuestion(q, postID, postTool, postCmd) {
			continue
		}
		s.questions.mu.Lock()
		q.postToolFired = true
		byPhone := q.AnsweredByPhone
		s.questions.mu.Unlock()

		select {
		case q.postToolCh <- struct{}{}:
		default:
		}

		// Preserve "phone" attribution if the phone already initiated the answer.
		where := "pc"
		if byPhone {
			where = "phone"
		}
		if s.questions.markResolved(q, where) {
			s.closeQuestionAlert(q)
			if q.answerCh != nil && !byPhone {
				select {
				case q.answerCh <- questionHookDecision{Decision: "passthrough"}:
				default:
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func postToolMatchesQuestion(q *terminalQuestion, postID, postTool, postCmd string) bool {
	if q == nil {
		return false
	}
	// If both carry tool_use_id, require exact id match.
	if q.ToolUseID != "" && postID != "" {
		return q.ToolUseID == postID
	}
	// If question had a tool_use_id but PostToolUse omitted it (or vice versa):
	// never let an unrelated tool clear it — require exact tool + exact command match.
	if postTool == "" || !strings.EqualFold(postTool, q.Tool) {
		return false
	}
	if q.RawText != "" && postCmd != "" {
		return exactCommandEqual(postCmd, q.RawText)
	}
	// If neither has command text and tool_use_id wasn't matched, don't guess.
	return q.ToolUseID == "" && postID == "" && q.RawText == "" && postCmd == ""
}

// hasActiveQuestionAlertForAgent reports whether an unresolved terminalQuestion
// for agentID has already sent a Web Push alert that has not yet been closed.
func (s *Server) hasActiveQuestionAlertForAgent(agentID string) bool {
	if s.questions == nil || agentID == "" {
		return false
	}
	s.questions.mu.Lock()
	defer s.questions.mu.Unlock()
	for _, q := range s.questions.open[agentID] {
		if q != nil && !q.Resolved && q.AlertSent && !q.AlertClosed {
			return true
		}
	}
	return false
}

func (s *Server) ensureQuestionAlert(q *terminalQuestion) {
	if q == nil {
		return
	}
	// If SweepBlockedQuestions already opened a blocked:<agentID> Inbox card (which
	// sent its own Web Push alert), don't send a duplicate alert for the same question.
	if s.store != nil {
		if openItems, err := s.store.ListInbox("open"); err == nil {
			blockedRef := "blocked:" + q.AgentID
			for _, it := range openItems {
				if it.RefID == blockedRef {
					s.questions.mu.Lock()
					q.SeenBlocked = true
					s.questions.mu.Unlock()
					return
				}
			}
		}
	}
	s.questions.mu.Lock()
	q.SeenBlocked = true
	shouldAlert := !q.AlertSent && !q.Resolved
	if shouldAlert {
		q.AlertSent = true
	}
	s.questions.mu.Unlock()
	if shouldAlert {
		s.dispatchQuestionPush(q, false)
	}
}

func (s *Server) closeQuestionAlert(q *terminalQuestion) {
	if q == nil {
		return
	}
	s.questions.mu.Lock()
	shouldClose := q.AlertSent && !q.AlertClosed
	if shouldClose {
		q.AlertClosed = true
	}
	s.questions.mu.Unlock()
	if shouldClose {
		s.dispatchQuestionPush(q, true)
	}
}

// buildClientQuestionView evaluates all open questions for agentID against live
// terminal status and screen, picking ONLY a unique exact match to the question box.
func (s *Server) buildClientQuestionView(agentID, deviceID string, canAnswer bool, termStatus, rawScreen string) *clientQuestionView {
	openList := s.questions.getOpen(agentID)
	if len(openList) == 0 {
		return nil
	}

	// Filter out stale questions from previous launches or terminals.
	var curGen int64
	if ag, err := s.store.GetAgent(agentID); err == nil {
		curGen = ag.ActiveGeneration
	}
	curRef := s.getTerminal(agentID)
	var live []*terminalQuestion
	for _, q := range openList {
		if (curGen > 0 && q.LaunchGen != curGen) || (q.TerminalRef != "" && curRef != q.TerminalRef) {
			if s.questions.markResolved(q, "restart") {
				s.closeQuestionAlert(q)
			}
			continue
		}
		live = append(live, q)
	}
	if len(live) == 0 {
		return nil
	}

	isBlocked := strings.EqualFold(strings.TrimSpace(termStatus), "blocked")

	// Separate hook (Claude) and keys (Antigravity) open calls.
	var hookQs, keysQs []*terminalQuestion
	for _, q := range live {
		if q.Mode == "hook" {
			hookQs = append(hookQs, q)
		} else {
			keysQs = append(keysQs, q)
		}
	}

	if len(hookQs) > 0 {
		return s.buildClaudeQuestionView(hookQs, deviceID, canAnswer, isBlocked, rawScreen)
	}
	if len(keysQs) > 0 {
		return s.buildAntigravityQuestionView(keysQs, deviceID, canAnswer, isBlocked, rawScreen)
	}
	return nil
}

func (s *Server) buildClaudeQuestionView(hookQs []*terminalQuestion, deviceID string, canAnswer, isBlocked bool, rawScreen string) *clientQuestionView {
	// Clear any hook questions that were previously seen blocked and are now unblocked on PC.
	var active []*terminalQuestion
	for _, q := range hookQs {
		s.questions.mu.Lock()
		seenBlocked := q.SeenBlocked
		byPhone := q.AnsweredByPhone
		s.questions.mu.Unlock()
		if seenBlocked && !isBlocked && !byPhone {
			if s.questions.markResolved(q, "pc") {
				s.closeQuestionAlert(q)
			}
			continue
		}
		active = append(active, q)
	}
	if len(active) == 0 {
		return nil
	}

	// If not blocked yet, show the latest question as not answerable while waiting for screen.
	if !isBlocked {
		q := active[len(active)-1]
		return s.unanswerableView(q, "Terminal is not waiting at a question; answer this in the terminal.")
	}

	// Always send the alert whenever Claude is stopped at a question (even for non-Bash tools).
	s.ensureQuestionAlert(active[len(active)-1])

	box, boxOK, boxReason := parseClaudePermissionBox(rawScreen)
	if !boxOK {
		return s.unanswerableView(active[len(active)-1], boxReason)
	}

	// Match ALL open hook calls against the parsed box; require a UNIQUE exact match.
	var matches []*terminalQuestion
	for _, q := range active {
		if !q.ToolAllowed {
			continue
		}
		if box.Truncated {
			continue
		}
		if boxContainsExactCommand(box.Command, q.RawText) {
			matches = append(matches, q)
		}
	}
	if len(matches) == 0 {
		q := active[len(active)-1]
		if !q.ToolAllowed {
			return s.unanswerableView(q, q.ToolDenyReason)
		}
		if box.Truncated {
			return s.unanswerableView(q, "The command is cut off on the terminal screen; answer this in the terminal.")
		}
		return s.unanswerableView(q, "The command on the terminal screen does not match; answer this in the terminal.")
	}
	if len(matches) > 1 {
		return s.unanswerableView(matches[len(matches)-1], "Multiple matching commands are waiting; answer this in the terminal.")
	}
	return s.finalizeQuestionView(matches[0], deviceID, canAnswer)
}

func (s *Server) buildAntigravityQuestionView(keysQs []*terminalQuestion, deviceID string, canAnswer, isBlocked bool, rawScreen string) *clientQuestionView {
	if !isBlocked {
		for _, q := range keysQs {
			s.questions.mu.Lock()
			seenBlocked := q.SeenBlocked
			byPhone := q.AnsweredByPhone
			s.questions.mu.Unlock()
			if seenBlocked && !byPhone {
				if s.questions.markResolved(q, "pc") {
					s.closeQuestionAlert(q)
				}
			}
		}
		return nil
	}

	latest := keysQs[len(keysQs)-1]
	// Always send the alert whenever Antigravity is stopped at a question (also without a match and for other tools).
	s.ensureQuestionAlert(latest)
	unknownView := func(reason string) *clientQuestionView {
		// Never show a possibly-wrong command when we cannot identify the exact command in the box.
		return &clientQuestionView{
			ID:          latest.ID,
			HubID:       s.hubID(),
			Tool:        latest.Tool,
			Text:        "",
			Description: "",
			Options:     []clientQuestionOption{},
			Answerable:  false,
			Reason:      reason,
		}
	}

	box, boxOK, boxReason := parseAntigravityQuestionBox(rawScreen)
	if !boxOK {
		return unknownView(boxReason)
	}
	if box.Truncated {
		return unknownView("The command is cut off on the terminal screen; answer this in the terminal.")
	}

	// Match ALL open PreToolUse calls against the exact command inside the question box.
	var matches []*terminalQuestion
	for _, q := range keysQs {
		if q.RawText != "" && exactCommandEqual(box.Command, q.RawText) {
			matches = append(matches, q)
		}
	}
	if len(matches) == 0 {
		return unknownView("Could not match the command on the terminal screen; answer this in the terminal.")
	}
	if len(matches) > 1 {
		return unknownView("Multiple matching commands are waiting; answer this in the terminal.")
	}

	q := matches[0]
	s.questions.mu.Lock()
	q.SeenBlocked = true
	shouldAlert := !q.AlertSent && !q.Resolved
	if shouldAlert {
		q.AlertSent = true
	}
	s.questions.mu.Unlock()
	if shouldAlert {
		s.dispatchQuestionPush(q, false)
	}

	// First version: Antigravity shows alert + exact command with "Answer this in the terminal" (no buttons).
	return s.unanswerableView(q, "Antigravity questions must be answered in the terminal.")
}

func (s *Server) unanswerableView(q *terminalQuestion, reason string) *clientQuestionView {
	return &clientQuestionView{
		ID:          q.ID,
		HubID:       s.hubID(),
		Tool:        q.Tool,
		Text:        q.RedactedText,
		Description: q.RedactedDesc,
		Options:     []clientQuestionOption{},
		Answerable:  false,
		Reason:      reason,
	}
}

func (s *Server) finalizeQuestionView(q *terminalQuestion, deviceID string, canAnswer bool) *clientQuestionView {
	if !q.ToolAllowed {
		return s.unanswerableView(q, q.ToolDenyReason)
	}
	if strings.TrimSpace(q.RawText) == "" {
		return s.unanswerableView(q, "Full command text is not available; answer this in the terminal.")
	}
	if q.HasRedaction {
		return s.unanswerableView(q, "A secret in this command was hidden; answer this in the terminal.")
	}
	if q.HasUnsafeChars {
		return s.unanswerableView(q, "This command contains invisible or direction-changing characters; answer this in the terminal.")
	}

	s.questions.mu.Lock()
	q.SeenBlocked = true
	shouldAlert := !q.AlertSent && !q.Resolved
	if shouldAlert {
		q.AlertSent = true
	}
	s.questions.mu.Unlock()
	if shouldAlert {
		s.dispatchQuestionPush(q, false)
	}

	if !canAnswer {
		return s.unanswerableView(q, "Answering questions from this phone is turned off in Devices.")
	}

	return &clientQuestionView{
		ID:          q.ID,
		HubID:       s.hubID(),
		Tool:        q.Tool,
		Text:        q.RedactedText,
		Description: q.RedactedDesc,
		Options: []clientQuestionOption{
			{ID: "allow_once", Label: "Yes"},
			{ID: "deny", Label: "No"},
		},
		Answerable: true,
		Pass:       s.questions.issuePass(deviceID, q.ID),
	}
}

// handleClientQuestionAnswer handles POST /v1/client/questions/{id}/answer.
func (s *Server) handleClientQuestionAnswer(w http.ResponseWriter, r *http.Request) {
	dev, isOwner, ok := s.requireClient(w, r, "questions:answer")
	if !ok {
		return
	}
	var body struct {
		HubID  string `json:"hub_id"`
		Option string `json:"option"`
		Pass   string `json:"pass"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body: only hub_id, option, and pass are accepted")
		return
	}
	if strings.TrimSpace(body.HubID) == "" || strings.TrimSpace(body.HubID) != s.hubID() {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "This answer was meant for another hub.",
			"state": "other_hub",
		})
		return
	}
	opt := strings.TrimSpace(body.Option)
	if opt != "allow_once" && opt != "deny" {
		writeErr(w, http.StatusBadRequest, "only allow_once and deny options are accepted")
		return
	}
	passTok := strings.TrimSpace(body.Pass)
	if passTok == "" {
		writeErr(w, http.StatusBadRequest, "pass is required")
		return
	}

	qID := r.PathValue("id")
	deviceID := dev.ID
	if isOwner {
		deviceID = "owner"
	}

	// Validate pass token first (410 Gone if expired).
	s.questions.mu.Lock()
	p := s.questions.passes[passTok]
	now := s.questions.now()
	if p == nil || p.DeviceID != deviceID || p.QuestionID != qID {
		s.questions.mu.Unlock()
		if q := s.questions.getByID(qID); q != nil && q.Resolved && (q.ResolvedWhere == "pc" || q.ResolvedWhere == "phone") {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": fmt.Sprintf("Already answered %s.", formatResolvedWhere(q.ResolvedWhere)),
				"state": "answered",
				"where": formatResolvedWhere(q.ResolvedWhere),
			})
			return
		}
		writeJSON(w, http.StatusGone, map[string]any{
			"error": "Pass is missing or expired; reload the question.",
			"state": "expired",
		})
		return
	}
	if now.Sub(p.IssuedAt) > s.questions.passTTL {
		s.questions.mu.Unlock()
		writeJSON(w, http.StatusGone, map[string]any{
			"error": "Pass is older than 60 seconds; reload the question.",
			"state": "expired",
		})
		return
	}
	s.questions.mu.Unlock()

	q := s.questions.getByID(qID)
	if q == nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "This question changed.",
			"state": "changed",
		})
		return
	}

	// Serialize answers per agent so two taps cannot both run.
	unlock := s.questions.lockAgent(q.AgentID)
	defer unlock()

	// Re-check resolution state under agent lock.
	s.questions.mu.Lock()
	resolved := q.Resolved
	where := q.ResolvedWhere
	passUsed := p.Used
	byPhone := q.AnsweredByPhone
	s.questions.mu.Unlock()
	if resolved {
		if where == "pc" || where == "phone" {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": fmt.Sprintf("Already answered %s.", formatResolvedWhere(where)),
				"state": "answered",
				"where": formatResolvedWhere(where),
			})
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "This question changed.",
			"state": "changed",
		})
		return
	}
	if passUsed || byPhone {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "Already answered on the phone.",
			"state": "answered",
			"where": "on the phone",
		})
		return
	}

	// Re-check agent launch generation and terminal ref.
	if ag, err := s.store.GetAgent(q.AgentID); err != nil || ag.ActiveGeneration != q.LaunchGen {
		s.questions.markResolved(q, "restart")
		s.closeQuestionAlert(q)
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "This question changed (agent restarted).",
			"state": "changed",
		})
		return
	}
	curRef := s.getTerminal(q.AgentID)
	if q.TerminalRef == "" || curRef != q.TerminalRef {
		s.questions.markResolved(q, "restart")
		s.closeQuestionAlert(q)
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "This question changed.",
			"state": "changed",
		})
		return
	}
	if q.Mode != "hook" || !q.ToolAllowed || q.HasRedaction || q.HasUnsafeChars || strings.TrimSpace(q.RawText) == "" {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "This question cannot be answered from the phone.",
			"state": "changed",
		})
		return
	}

	// Re-read terminal status & screen right before answering.
	ctrl, hasCtrl := s.launcher.(launcher.Controller)
	if !hasCtrl {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": "Cannot verify terminal screen; answer in the terminal.",
			"state": "unsure",
		})
		return
	}
	checkCtx, checkCancel := context.WithTimeout(r.Context(), 2*time.Second)
	info, iErr := ctrl.Inspect(checkCtx, q.TerminalRef)
	rawScreen, rErr := ctrl.Read(checkCtx, q.TerminalRef)
	checkCancel()
	if iErr != nil || rErr != nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "This question changed (terminal unreachable).",
			"state": "changed",
		})
		return
	}
	if !strings.EqualFold(info.Status, "blocked") {
		if s.questions.markResolved(q, "pc") {
			s.closeQuestionAlert(q)
			if q.answerCh != nil {
				select {
				case q.answerCh <- questionHookDecision{Decision: "passthrough"}:
				default:
				}
			}
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "Already answered on the PC.",
			"state": "answered",
			"where": "on the PC",
		})
		return
	}

	box, boxOK, _ := parseClaudePermissionBox(rawScreen)
	if !boxOK || box.Truncated || !boxContainsExactCommand(box.Command, q.RawText) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "This question changed.",
			"state": "changed",
		})
		return
	}

	// Mark pass consumed and phone ownership BEFORE sending the answer so a concurrent
	// PostToolUse attributes resolution to "phone" and a second tap cannot re-run.
	s.questions.mu.Lock()
	p.Used = true
	q.AnsweredByPhone = true
	q.PhoneOption = opt
	s.questions.mu.Unlock()

	// Deliver the answer strictly through Claude's PermissionRequest hook (never terminal keys).
	// Include the unique per-question ID in the deny message so only THIS refusal can prove denial.
	hookDec := questionHookDecision{Decision: "deny", Message: fmt.Sprintf("Denied from phone [%s]", q.ID)}
	if opt == "allow_once" {
		hookDec = questionHookDecision{Decision: "allow"}
	}
	select {
	case q.answerCh <- hookDec:
	default:
		s.questions.markResolved(q, "pc")
		s.closeQuestionAlert(q)
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "Already answered on the PC.",
			"state": "answered",
			"where": "on the PC",
		})
		return
	}
	// Wait briefly for the hook HTTP response to flush; if hook context was already cancelled, PC answered first.
	select {
	case wErr := <-q.hookWriteErr:
		if wErr != nil {
			s.questions.markResolved(q, "pc")
			s.closeQuestionAlert(q)
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": "Already answered on the PC.",
				"state": "answered",
				"where": "on the PC",
			})
			return
		}
	case <-time.After(2 * time.Second):
		s.questions.markResolved(q, "phone")
		s.closeQuestionAlert(q)
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": "Can't tell whether it worked: check the terminal.",
			"state": "unsure",
		})
		return
	}

	// Proof of outcome:
	//   - 200: confirmed (PostToolUse / PostToolUseFailure for allow; unique deny code + no PostToolUse for deny)
	//   - 202 state="sent": allow_once sent cleanly and terminal is actively "working" (slow command still running)
	//   - 409 state="answered": PC's answer won
	//   - 502 state="unsure": no proof
	result := s.confirmQuestionOutcome(q, opt, ctrl)
	if result == "pc_won" {
		s.questions.markResolved(q, "pc")
		s.closeQuestionAlert(q)
		s.log.Info("question.answer", "id", q.ID, "device", deviceID, "device_name", dev.Name, "agent", q.AgentID,
			"tool", q.Tool, "option", opt, "result", "pc_won", "command", truncateRunes(q.RedactedText, 200))
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "Already answered on the PC.",
			"state": "answered",
			"where": "on the PC",
		})
		return
	}

	s.questions.markResolved(q, "phone")
	s.closeQuestionAlert(q)

	if result == "sent" {
		s.log.Info("question.answer", "id", q.ID, "device", deviceID, "device_name", dev.Name, "agent", q.AgentID,
			"tool", q.Tool, "option", opt, "result", "sent", "command", truncateRunes(q.RedactedText, 200))
		writeJSON(w, http.StatusAccepted, map[string]any{
			"ok":     true,
			"state":  "sent",
			"id":     q.ID,
			"option": opt,
		})
		return
	}

	if result != "ok" {
		s.log.Warn("question.answer", "id", q.ID, "device", deviceID, "device_name", dev.Name, "agent", q.AgentID,
			"tool", q.Tool, "option", opt, "result", "unsure", "command", truncateRunes(q.RedactedText, 200))
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": "Can't tell whether it worked: check the terminal.",
			"state": "unsure",
		})
		return
	}

	s.log.Info("question.answer", "id", q.ID, "device", deviceID, "device_name", dev.Name, "agent", q.AgentID,
		"tool", q.Tool, "option", opt, "result", "ok", "command", truncateRunes(q.RedactedText, 200))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"id":     q.ID,
		"option": opt,
	})
}

// confirmQuestionOutcome waits for concrete proof of the chosen outcome:
//   - allow_once: "ok" once PostToolUse / PostToolUseFailure arrives for this call;
//     if timeout elapses while terminal is actively "working", returns "sent";
//     otherwise returns "unsure".
//   - deny: "ok" once the unique per-question deny code ("Denied from phone [<q.ID>]")
//     appears on screen and no PostToolUse fires (works even when a second command immediately blocks);
//     if PostToolUse fires, returns "pc_won"; otherwise returns "unsure".
func (s *Server) confirmQuestionOutcome(q *terminalQuestion, opt string, ctrl launcher.Controller) string {
	deadline := time.Now().Add(s.questions.confirmTimeout)

	if opt == "allow_once" {
		s.questions.mu.Lock()
		fired := q.postToolFired
		s.questions.mu.Unlock()
		if fired {
			return "ok"
		}
		timer := time.NewTimer(s.questions.confirmTimeout)
		defer timer.Stop()
		select {
		case <-q.postToolCh:
			return "ok"
		case <-timer.C:
			// Slow command still running? Check if terminal is actively "working".
			cCtx, cCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			cInfo, cErr := ctrl.Inspect(cCtx, q.TerminalRef)
			cCancel()
			if cErr == nil && strings.EqualFold(cInfo.Status, "working") {
				return "sent"
			}
			return "unsure"
		}
	}

	// opt == "deny":
	for time.Now().Before(deadline) {
		s.questions.mu.Lock()
		fired := q.postToolFired
		s.questions.mu.Unlock()
		if fired {
			// Command ran despite our deny -> PC's Yes won!
			return "pc_won"
		}

		cCtx, cCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		screen, rErr := ctrl.Read(cCtx, q.TerminalRef)
		cCancel()

		if rErr == nil && screenProvesDenial(q, screen) {
			// Unique per-question deny code appeared on screen; give PostToolUse a brief grace window.
			if s.questions.denyGraceWindow > 0 {
				select {
				case <-q.postToolCh:
					return "pc_won"
				case <-time.After(s.questions.denyGraceWindow):
				}
			}
			s.questions.mu.Lock()
			fired = q.postToolFired
			s.questions.mu.Unlock()
			if fired {
				return "pc_won"
			}
			return "ok"
		}
		time.Sleep(150 * time.Millisecond)
	}
	return "unsure"
}

func screenProvesDenial(q *terminalQuestion, rawScreen string) bool {
	if q == nil || q.ID == "" {
		return false
	}
	tail := collapseSpacesPreserveCase(lastLines(stripANSI(rawScreen), 60))
	// Must contain BOTH "Denied from phone" AND this exact question's unique ID.
	return strings.Contains(tail, fmt.Sprintf("Denied from phone [%s]", q.ID))
}

func formatResolvedWhere(where string) string {
	switch where {
	case "pc":
		return "on the PC"
	case "phone":
		return "on the phone"
	default:
		return where
	}
}

// hasHiddenOrBidiRunes reports whether s contains any invisible, direction-changing,
// control, or non-ASCII whitespace character (only ASCII space ' ', '\t', '\n', '\r'
// are permitted as whitespace).
func hasHiddenOrBidiRunes(s string) bool {
	for _, r := range s {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			continue
		}
		if unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || unicode.IsControl(r) {
			return true
		}
		// Combining grapheme joiner (U+034F), Hangul/Braille blank fillers, variation selectors, tags
		if r == 0x034F ||
			r == 0x115F || r == 0x1160 || r == 0x17B4 || r == 0x17B5 || r == 0x180E ||
			r == 0x2800 || r == 0x3164 || r == 0xFFA0 ||
			(r >= 0xFE00 && r <= 0xFE0F) ||
			(r >= 0xE0000 && r <= 0xE007F) ||
			(r >= 0xE0100 && r <= 0xE01EF) {
			return true
		}
	}
	return false
}

func stripANSI(s string) string {
	return ansiEscapeRe.ReplaceAllString(s, "")
}

func lastLines(s string, maxLines int) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}

// collapseSpacesPreserveCase collapses runs of whitespace to single spaces while
// preserving exact case and every single character of the command.
func collapseSpacesPreserveCase(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func exactCommandEqual(boxCmd, rawCmd string) bool {
	a := collapseSpacesPreserveCase(boxCmd)
	b := collapseSpacesPreserveCase(rawCmd)
	return a != "" && b != "" && a == b
}

func boxContainsExactCommand(boxText, rawCmd string) bool {
	a := collapseSpacesPreserveCase(boxText)
	b := collapseSpacesPreserveCase(rawCmd)
	return a != "" && b != "" && strings.Contains(a, b)
}

func stripBoxBorders(line string) string {
	s := strings.TrimSpace(line)
	s = strings.TrimLeft(s, "│┃║")
	s = strings.TrimRight(s, "│┃║")
	return strings.TrimSpace(s)
}

func isBoxRuleLine(line string) bool {
	s := strings.TrimSpace(line)
	if s == "" {
		return false
	}
	for _, r := range s {
		switch r {
		case '─', '━', '═', '╭', '╮', '╰', '╯', '┌', '┐', '└', '┘', '├', '┤', '┬', '┴', '┼', '-', '=':
		default:
			return false
		}
	}
	return true
}

func hasTruncationMarker(boxText string) bool {
	if strings.Contains(boxText, "…") {
		return true
	}
	lower := strings.ToLower(boxText)
	if strings.Contains(lower, "... (+") || strings.Contains(lower, "more lines)") || strings.Contains(lower, "(truncated)") {
		return true
	}
	return false
}

var numberedOptionRe = regexp.MustCompile(`^(?:[❯>]\s*)?(\d+)[.)]\s*(.+)$`)

type claudePermissionBox struct {
	Command   string
	Truncated bool
}

// parseClaudePermissionBox parses Claude Code's permission prompt strictly into:
//   - command area ABOVE "Do you want to proceed?"
//   - numbered Yes/No options strictly BELOW "Do you want to proceed?"
func parseClaudePermissionBox(rawScreen string) (claudePermissionBox, bool, string) {
	clean := stripANSI(rawScreen)
	lines := strings.Split(strings.ReplaceAll(clean, "\r\n", "\n"), "\n")
	if len(lines) > 60 {
		lines = lines[len(lines)-60:]
	}
	qIdx := -1
	for i := len(lines) - 1; i >= 0; i-- {
		low := strings.ToLower(stripBoxBorders(lines[i]))
		if strings.Contains(low, "do you want to proceed") || strings.Contains(low, "do you want to allow") {
			qIdx = i
			break
		}
	}
	if qIdx < 0 {
		return claudePermissionBox{}, false, "Terminal layout not recognized; answer this in the terminal."
	}

	// Verify Yes and No options appear strictly BELOW the question line.
	hasYes, hasNo := false, false
	for i := qIdx + 1; i < len(lines); i++ {
		ln := stripBoxBorders(lines[i])
		if isBoxRuleLine(ln) {
			break
		}
		if m := numberedOptionRe.FindStringSubmatch(ln); len(m) == 3 {
			optLow := strings.ToLower(strings.TrimSpace(m[2]))
			if optLow == "yes" || strings.HasPrefix(optLow, "yes,") || strings.HasPrefix(optLow, "yes ") {
				hasYes = true
			}
			if optLow == "no" || strings.HasPrefix(optLow, "no,") || strings.HasPrefix(optLow, "no ") {
				hasNo = true
			}
		}
	}
	if !hasYes || !hasNo {
		return claudePermissionBox{}, false, "Terminal layout not recognized; answer this in the terminal."
	}

	// Extract command box lines strictly ABOVE the question line.
	var cmdLines []string
	for i := qIdx - 1; i >= 0 && qIdx-i <= 30; i-- {
		raw := strings.TrimSpace(lines[i])
		if isBoxRuleLine(raw) {
			if len(cmdLines) > 0 {
				break
			}
			continue
		}
		ln := stripBoxBorders(raw)
		if ln == "" {
			if len(cmdLines) > 0 {
				cmdLines = append(cmdLines, "")
			}
			continue
		}
		low := strings.ToLower(ln)
		if low == "bash command" || strings.HasPrefix(low, "bash(") {
			break
		}
		cmdLines = append(cmdLines, ln)
	}
	// Reverse cmdLines back to top-to-bottom order.
	for l, r := 0, len(cmdLines)-1; l < r; l, r = l+1, r-1 {
		cmdLines[l], cmdLines[r] = cmdLines[r], cmdLines[l]
	}
	cmdText := strings.TrimSpace(strings.Join(cmdLines, "\n"))
	if cmdText == "" {
		return claudePermissionBox{}, false, "Command not visible in terminal prompt; answer this in the terminal."
	}
	return claudePermissionBox{
		Command:   cmdText,
		Truncated: hasTruncationMarker(cmdText),
	}, true, ""
}

type antigravityQuestionBox struct {
	Command   string
	AllowKey  string // exact numbered key for "Yes, run command" (never Enter)
	DenyKey   string // exact numbered key for "No, cancel" (never Enter)
	Truncated bool
}

// parseAntigravityQuestionBox parses Antigravity's permission prompt strictly into:
//   - command text inside the question box ABOVE "Run this command?"
//   - numbered lines strictly BELOW "Run this command?", accepting ONLY exact
//     "Yes, run command" and "No, cancel" (never Enter, never guessing from command text).
func parseAntigravityQuestionBox(rawScreen string) (antigravityQuestionBox, bool, string) {
	clean := stripANSI(rawScreen)
	lines := strings.Split(strings.ReplaceAll(clean, "\r\n", "\n"), "\n")
	if len(lines) > 60 {
		lines = lines[len(lines)-60:]
	}
	qIdx := -1
	for i := len(lines) - 1; i >= 0; i-- {
		low := strings.ToLower(stripBoxBorders(lines[i]))
		if low == "run this command?" || strings.Contains(low, "run this command?") {
			qIdx = i
			break
		}
	}
	if qIdx < 0 {
		return antigravityQuestionBox{}, false, "Terminal layout not recognized; answer this in the terminal."
	}

	// Read numbered lines strictly BELOW "Run this command?".
	var allowKey, denyKey string
	for i := qIdx + 1; i < len(lines); i++ {
		raw := strings.TrimSpace(lines[i])
		if isBoxRuleLine(raw) {
			break
		}
		ln := stripBoxBorders(raw)
		if m := numberedOptionRe.FindStringSubmatch(ln); len(m) == 3 {
			num := m[1]
			label := strings.TrimSpace(m[2])
			switch label {
			case "Yes, run command":
				allowKey = num
			case "No, cancel":
				denyKey = num
			}
		}
	}
	if allowKey == "" || denyKey == "" {
		return antigravityQuestionBox{}, false, "Terminal options not recognized; answer this in the terminal."
	}

	// Extract command text from the question box ABOVE "Run this command?".
	var cmdLines []string
	for i := qIdx - 1; i >= 0 && qIdx-i <= 30; i-- {
		raw := strings.TrimSpace(lines[i])
		if isBoxRuleLine(raw) {
			if len(cmdLines) > 0 {
				break
			}
			continue
		}
		ln := stripBoxBorders(raw)
		if ln == "" {
			if len(cmdLines) > 0 {
				break
			}
			continue
		}
		low := strings.ToLower(ln)
		if low == "command" || low == "run command" || low == "run_command" ||
			strings.HasPrefix(low, "requesting permission") ||
			strings.HasPrefix(low, "permission required") ||
			strings.HasPrefix(low, "tool:") {
			break
		}
		cmdLines = append(cmdLines, ln)
	}
	for l, r := 0, len(cmdLines)-1; l < r; l, r = l+1, r-1 {
		cmdLines[l], cmdLines[r] = cmdLines[r], cmdLines[l]
	}
	cmdText := strings.TrimSpace(strings.Join(cmdLines, "\n"))
	if cmdText == "" {
		return antigravityQuestionBox{}, false, "Command not visible in terminal prompt; answer this in the terminal."
	}
	return antigravityQuestionBox{
		Command:   cmdText,
		AllowKey:  allowKey,
		DenyKey:   denyKey,
		Truncated: hasTruncationMarker(cmdText),
	}, true, ""
}
