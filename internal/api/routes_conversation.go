package api

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/store"
)

const (
	defaultConvLimit     = 50
	maxConvLimit         = 50
	maxConvResponseBytes = 200 * 1024
	maxConvLineBytes     = 1 << 20 // 1 MB cap per JSONL line
)

type convItem struct {
	ID      string `json:"id"`
	Ts      int64  `json:"ts"`
	Kind    string `json:"kind"` // text | tool | message | session
	Role    string `json:"role,omitempty"`
	Who     string `json:"who,omitempty"`
	Text    string `json:"text"`
	seq     int    // internal tie-breaker for chronological ordering
	session string // internal session id for cursor reset detection
}

type convCursor struct {
	A  string `json:"a"`  // agent id
	S  string `json:"s"`  // session id at cursor
	ID string `json:"id"` // item id at cursor
	Ts int64  `json:"ts"` // unix ts at cursor
}

func encodeConvCursor(c convCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeConvCursor(raw string) (convCursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return convCursor{}, errors.New("invalid cursor")
	}
	var c convCursor
	if err := json.Unmarshal(b, &c); err != nil || c.A == "" || c.ID == "" {
		return convCursor{}, errors.New("invalid cursor")
	}
	return c, nil
}

func claudeProjectsDir() string {
	if env := strings.TrimSpace(os.Getenv("CREWBELL_CLAUDE_PROJECTS_DIR")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".claude", "projects")
}

// validateClaudeTranscriptPath verifies that rawPath is strictly inside Claude's projects
// folder (after resolving symlinks) and its filename matches <sessionID>.jsonl.
func validateClaudeTranscriptPath(rawPath, sessionID string) (string, bool) {
	rawPath = strings.TrimSpace(rawPath)
	sessionID = strings.TrimSpace(sessionID)
	if rawPath == "" || sessionID == "" {
		return "", false
	}
	if strings.ContainsAny(sessionID, `/\`) || strings.Contains(sessionID, "..") {
		return "", false
	}
	baseDir := claudeProjectsDir()
	if baseDir == "" {
		return "", false
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", false
	}
	if evalBase, err := filepath.EvalSymlinks(absBase); err == nil {
		absBase = evalBase
	}
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return "", false
	}
	if evalPath, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = evalPath
	} else {
		// File may not exist yet; resolve parent directory to catch symlink escapes.
		parent := filepath.Dir(absPath)
		if evalParent, pErr := filepath.EvalSymlinks(parent); pErr == nil {
			absPath = filepath.Join(evalParent, filepath.Base(absPath))
		}
	}
	rel, err := filepath.Rel(absBase, absPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	wantBase := sessionID + ".jsonl"
	if !strings.EqualFold(filepath.Base(absPath), wantBase) {
		return "", false
	}
	return absPath, true
}

func findClaudeSessionFile(projDir, sessionID string) (string, bool) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || strings.ContainsAny(sessionID, `/\`) || strings.Contains(sessionID, "..") {
		return "", false
	}
	if projDir != "" {
		cand := filepath.Join(projDir, sessionID+".jsonl")
		if valid, ok := validateClaudeTranscriptPath(cand, sessionID); ok {
			if st, err := os.Stat(valid); err == nil && !st.IsDir() {
				return valid, true
			}
		}
	}
	baseDir := claudeProjectsDir()
	if baseDir == "" {
		return "", false
	}
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return "", false
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		cand := filepath.Join(baseDir, e.Name(), sessionID+".jsonl")
		if valid, ok := validateClaudeTranscriptPath(cand, sessionID); ok {
			if st, err := os.Stat(valid); err == nil && !st.IsDir() {
				return valid, true
			}
		}
	}
	return "", false
}

// handleClientConversation serves GET /v1/client/sessions/{id}/conversation.
// Merges the agent's Claude JSONL session(s) and Crewbell DB messages into one
// deduplicated, secret-filtered, cursor-paginated chronological list.
func (s *Server) handleClientConversation(w http.ResponseWriter, r *http.Request) {
	dev, isOwner, ok := s.requireClient(w, r, "agents:read")
	if !ok {
		return
	}
	id := r.PathValue("id")
	ag, err := s.store.GetAgent(id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && ag.RetiredAt != 0) {
		writeJSON(w, http.StatusConflict, map[string]any{"state": "gone", "error": "agent not found"})
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !isOwner && !dev.HasCapability("conversation:read") {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"state": "permission_off",
			"error": "The full conversation is off for this phone. Turn it on at the PC: Crewbell › Devices",
		})
		return
	}
	if ag.PrivateConversation {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"state": "private",
			"error": "This agent's conversation is private",
		})
		return
	}
	if !strings.EqualFold(strings.TrimSpace(ag.CLIKind), "claude") {
		writeJSON(w, http.StatusConflict, map[string]any{
			"state": "unsupported",
			"error": "Full conversation is only available for Claude agents",
		})
		return
	}

	limit := defaultConvLimit
	if qLim := strings.TrimSpace(r.URL.Query().Get("limit")); qLim != "" {
		if n, err := strconv.Atoi(qLim); err == nil && n > 0 {
			if n > maxConvLimit {
				n = maxConvLimit
			}
			limit = n
		}
	}
	beforeRaw := strings.TrimSpace(r.URL.Query().Get("before"))
	afterRaw := strings.TrimSpace(r.URL.Query().Get("after"))
	if beforeRaw != "" && afterRaw != "" {
		writeErr(w, http.StatusBadRequest, "specify either before or after, not both")
		return
	}
	var beforeCur, afterCur convCursor
	if beforeRaw != "" {
		beforeCur, err = decodeConvCursor(beforeRaw)
		if err != nil || beforeCur.A != ag.ID {
			writeErr(w, http.StatusBadRequest, "cursor does not belong to this agent")
			return
		}
	}
	if afterRaw != "" {
		afterCur, err = decodeConvCursor(afterRaw)
		if err != nil || afterCur.A != ag.ID {
			writeErr(w, http.StatusBadRequest, "cursor does not belong to this agent")
			return
		}
	}

	// Audit log: record which phone read which agent, NEVER any message text.
	s.log.Info("conversation.read", "device", dev.ID, "agent", ag.ID)

	items, currentSess := s.buildAgentConversation(ag)

	// If polling with `after` and a new Claude session started since the cursor, tell the phone to reset.
	if afterRaw != "" && afterCur.S != "" && currentSess != "" && afterCur.S != currentSess {
		writeJSON(w, http.StatusOK, map[string]any{"reset": true})
		return
	}

	if afterRaw != "" {
		idx := findCursorIndex(items, afterCur)
		var newer []convItem
		if idx >= 0 {
			newer = items[idx+1:]
		} else {
			// Cursor item not found; take everything strictly after its timestamp.
			for _, it := range items {
				if it.Ts > afterCur.Ts {
					newer = append(newer, it)
				}
			}
		}
		page, more := sliceForwardWithBudget(newer, limit, maxConvResponseBytes)
		nextAfter := afterRaw
		if len(page) > 0 {
			last := page[len(page)-1]
			nextAfter = encodeConvCursor(convCursor{A: ag.ID, S: currentSess, ID: last.ID, Ts: last.Ts})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"items": nonNil(page),
			"after": nextAfter,
			"more":  more,
		})
		return
	}

	if beforeRaw != "" {
		idx := findCursorIndex(items, beforeCur)
		var older []convItem
		if idx >= 0 {
			older = items[:idx]
		} else {
			for _, it := range items {
				if it.Ts < beforeCur.Ts {
					older = append(older, it)
				}
			}
		}
		page, beginning := sliceBackwardWithBudget(older, limit, maxConvResponseBytes)
		nextBefore := ""
		if len(page) > 0 {
			first := page[0]
			nextBefore = encodeConvCursor(convCursor{A: ag.ID, S: currentSess, ID: first.ID, Ts: first.Ts})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"items":     nonNil(page),
			"before":    nextBefore,
			"beginning": beginning,
		})
		return
	}

	// Default: newest page.
	page, beginning := sliceBackwardWithBudget(items, limit, maxConvResponseBytes)
	resp := map[string]any{
		"items":     nonNil(page),
		"beginning": beginning,
	}
	if len(page) > 0 {
		first := page[0]
		last := page[len(page)-1]
		resp["before"] = encodeConvCursor(convCursor{A: ag.ID, S: currentSess, ID: first.ID, Ts: first.Ts})
		resp["after"] = encodeConvCursor(convCursor{A: ag.ID, S: currentSess, ID: last.ID, Ts: last.Ts})
	} else {
		resp["before"] = ""
		resp["after"] = ""
	}
	writeJSON(w, http.StatusOK, resp)
}

func findCursorIndex(items []convItem, c convCursor) int {
	for i, it := range items {
		if it.ID == c.ID {
			return i
		}
	}
	return -1
}

func estimateConvItemBytes(it convItem) int {
	b, _ := json.Marshal(it)
	return len(b) + 2
}

func sliceBackwardWithBudget(items []convItem, limit, maxBytes int) ([]convItem, bool) {
	if len(items) == 0 {
		return nil, true
	}
	start := len(items)
	used := 0
	count := 0
	for start > 0 && count < limit {
		sz := estimateConvItemBytes(items[start-1])
		if count > 0 && used+sz > maxBytes {
			break
		}
		start--
		used += sz
		count++
	}
	return items[start:], start == 0
}

func sliceForwardWithBudget(items []convItem, limit, maxBytes int) ([]convItem, bool) {
	if len(items) == 0 {
		return nil, false
	}
	end := 0
	used := 0
	for end < len(items) && end < limit {
		sz := estimateConvItemBytes(items[end])
		if end > 0 && used+sz > maxBytes {
			break
		}
		used += sz
		end++
	}
	return items[:end], end < len(items)
}

type convSessionRef struct {
	SessionID string
	CreatedAt int64
}

func (s *Server) buildAgentConversation(ag store.Agent) ([]convItem, string) {
	// 1. Load Crewbell DB messages for this agent so we know every known message ID.
	dbMsgs, _ := s.store.ListAgentMessages(ag.ID, 2000)
	knownMsgIDs := make(map[string]bool, len(dbMsgs))
	for _, m := range dbMsgs {
		knownMsgIDs[m.ID] = true
	}

	// Map agent IDs -> canonical names for outgoing "who" labels.
	agentNames := map[string]string{}
	if allAg, err := s.store.ListAgents(""); err == nil {
		for _, a := range allAg {
			agentNames[a.ID] = a.CanonicalName
		}
	}

	// 2. Gather ordered sessions (handoffs oldest-first + current LastConversationID).
	var sessions []convSessionRef
	seenSess := map[string]bool{}
	if handoffs, err := s.store.ListAgentHandoffs(ag.ID); err == nil {
		for _, h := range handoffs {
			sid := normalizeConversationID(h.SessionID)
			if sid != "" && !seenSess[sid] {
				seenSess[sid] = true
				sessions = append(sessions, convSessionRef{SessionID: sid, CreatedAt: h.CreatedAt})
			}
		}
	}
	curSess := normalizeConversationID(ag.LastConversationID)
	if curSess != "" && !seenSess[curSess] {
		seenSess[curSess] = true
		sessions = append(sessions, convSessionRef{SessionID: curSess, CreatedAt: ag.LastActivityAt})
	}
	if curSess == "" && len(sessions) > 0 {
		curSess = sessions[len(sessions)-1].SessionID
	}

	// Determine the agent's validated Claude project directory (if available).
	projDir := ""
	if ag.LastTranscriptPath != "" && curSess != "" {
		if valid, ok := validateClaudeTranscriptPath(ag.LastTranscriptPath, curSess); ok {
			projDir = filepath.Dir(valid)
		}
	}

	var all []convItem
	seq := 0
	for idx, sr := range sessions {
		var path string
		var found bool
		if sr.SessionID == curSess && ag.LastTranscriptPath != "" {
			if valid, ok := validateClaudeTranscriptPath(ag.LastTranscriptPath, sr.SessionID); ok {
				if st, err := os.Stat(valid); err == nil && !st.IsDir() {
					path, found = valid, true
				}
			}
		}
		if !found {
			path, found = findClaudeSessionFile(projDir, sr.SessionID)
			if found && projDir == "" {
				projDir = filepath.Dir(path)
			}
		}
		if !found {
			if len(sessions) > 1 || idx < len(sessions)-1 {
				seq++
				all = append(all, convItem{
					ID:      "sess-missing:" + sr.SessionID,
					Ts:      sr.CreatedAt,
					Kind:    "session",
					Text:    "This part is no longer on the PC",
					seq:     seq,
					session: sr.SessionID,
				})
			}
			continue
		}
		parsed := parseClaudeSessionFile(path, sr.SessionID, knownMsgIDs)
		if idx > 0 {
			markTs := sr.CreatedAt
			if len(parsed) > 0 && parsed[0].Ts > 0 {
				markTs = parsed[0].Ts
			}
			seq++
			all = append(all, convItem{
				ID:      "sess:" + sr.SessionID,
				Ts:      markTs,
				Kind:    "session",
				Text:    "New session",
				seq:     seq,
				session: sr.SessionID,
			})
		}
		for _, it := range parsed {
			seq++
			it.seq = seq
			all = append(all, it)
		}
	}

	// 3. Add Crewbell DB messages (the authoritative copy for Crewbell messages).
	for _, m := range dbMsgs {
		role := "user"
		who := strings.TrimSpace(m.FromName)
		if m.FromAgentID == ag.ID {
			role = "assistant"
			if m.ToKind == "user" {
				who = "user"
			} else if m.ToKind == "agent" {
				if name, ok := agentNames[m.ToRef]; ok && name != "" {
					who = name
				} else {
					who = m.ToRef
				}
			} else {
				who = m.ToRef
			}
		}
		seq++
		all = append(all, convItem{
			ID:      m.ID,
			Ts:      m.Ts,
			Kind:    "message",
			Role:    role,
			Who:     who,
			Text:    redactScreenSecrets(strings.TrimSpace(m.Text)),
			seq:     seq,
			session: curSess,
		})
	}

	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Ts != all[j].Ts {
			return all[i].Ts < all[j].Ts
		}
		return all[i].seq < all[j].seq
	})
	return all, curSess
}

// --- Claude JSONL streaming parser ---

type claudeRawEntry struct {
	Type        string          `json:"type"`
	UUID        string          `json:"uuid"`
	Timestamp   string          `json:"timestamp"`
	IsMeta      bool            `json:"isMeta"`
	IsSidechain bool            `json:"isSidechain"`
	Message     json.RawMessage `json:"message"`
}

type claudeMsgEnvelope struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type claudeContentBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	ToolUseID string          `json:"tool_use_id"`
	Name      string          `json:"name"`
	Text      string          `json:"text"`
	Input     json.RawMessage `json:"input"`
	Content   json.RawMessage `json:"content"`
}

type parsedDraftItem struct {
	item      convItem
	isSendMsg bool
	toolUseID string
}

var (
	sentMsgResultRe    = regexp.MustCompile(`Sent\s*\((m\d+)\)`)
	crewbellMsgStartRe = regexp.MustCompile(`(?m)^\[Crewbell\]\s+[^\n]*\bcb:(m\d+)\b[^\n]*$`)
	systemTagStripRes  = []*regexp.Regexp{
		regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`),
		regexp.MustCompile(`(?s)<local-command-caveat>.*?</local-command-caveat>`),
		regexp.MustCompile(`(?s)<command-name>.*?</command-name>`),
		regexp.MustCompile(`(?s)<command-message>.*?</command-message>`),
		regexp.MustCompile(`(?s)<command-args>.*?</command-args>`),
		regexp.MustCompile(`(?s)<local-command-stdout>.*?</local-command-stdout>`),
		regexp.MustCompile(`(?s)<task-notification>.*?</task-notification>`),
	}
)

func stripSystemTags(s string) string {
	for _, re := range systemTagStripRes {
		s = re.ReplaceAllString(s, "")
	}
	return s
}

// readLineCapped reads a single line up to maxBytes. If the line is longer than maxBytes,
// it drains until '\n' without allocating the full line in memory and returns tooLong=true.
func readLineCapped(br *bufio.Reader, maxBytes int) (line []byte, tooLong bool, err error) {
	for {
		frag, isPrefix, rErr := br.ReadLine()
		if len(frag) > 0 {
			if !tooLong {
				if len(line)+len(frag) > maxBytes {
					tooLong = true
					// Keep only the first 512 bytes for safe type sniffing.
					if len(line) > 512 {
						line = line[:512]
					}
				} else {
					line = append(line, frag...)
				}
			}
		}
		if rErr != nil {
			return line, tooLong, rErr
		}
		if !isPrefix {
			return line, tooLong, nil
		}
	}
}

func parseClaudeSessionFile(path, sessionID string, knownMsgIDs map[string]bool) []convItem {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 64*1024)
	sentToolUseMsgID := map[string]string{}
	var drafts []parsedDraftItem
	var lastTs int64
	lineNo := 0

	for {
		line, tooLong, rErr := readLineCapped(br, maxConvLineBytes)
		if len(line) > 0 || tooLong {
			lineNo++
			if tooLong {
				// Emit placeholder only if this was a user/assistant text line (not a giant tool_result).
				snip := string(line)
				if !strings.Contains(snip, `"tool_result"`) {
					role := ""
					if strings.Contains(snip, `"type":"user"`) || strings.Contains(snip, `"type": "user"`) {
						role = "user"
					} else if strings.Contains(snip, `"type":"assistant"`) || strings.Contains(snip, `"type": "assistant"`) {
						role = "assistant"
					}
					if role != "" {
						drafts = append(drafts, parsedDraftItem{
							item: convItem{
								ID:      fmt.Sprintf("c:%s:L%d:0", sessionID, lineNo),
								Ts:      lastTs,
								Kind:    "text",
								Role:    role,
								Text:    "Message too long to show here",
								session: sessionID,
							},
						})
					}
				}
			} else {
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 && trimmed[0] == '{' {
					var entry claudeRawEntry
					if json.Unmarshal(trimmed, &entry) == nil {
						ts := parseClaudeTimestamp(entry.Timestamp)
						if ts > 0 {
							lastTs = ts
						} else {
							ts = lastTs
						}
						if !entry.IsMeta && !entry.IsSidechain && (entry.Type == "user" || entry.Type == "assistant") {
							entryKey := entry.UUID
							if entryKey == "" {
								entryKey = fmt.Sprintf("L%d", lineNo)
							}
							var env claudeMsgEnvelope
							if json.Unmarshal(entry.Message, &env) == nil && len(env.Content) > 0 {
								extractClaudeMessageBlocks(sessionID, entryKey, entry.Type, ts, env.Content, knownMsgIDs, sentToolUseMsgID, &drafts)
							}
						}
					}
				}
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			break
		}
	}

	out := make([]convItem, 0, len(drafts))
	for _, d := range drafts {
		if d.isSendMsg {
			if msgID, ok := sentToolUseMsgID[d.toolUseID]; ok && knownMsgIDs[msgID] {
				continue // DB copy is shown instead; drop duplicate send_message tool line.
			}
		}
		out = append(out, d.item)
	}
	return out
}

func parseClaudeTimestamp(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.Unix()
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.Unix()
	}
	return 0
}

func extractClaudeMessageBlocks(
	sessionID, entryKey, entryType string,
	ts int64,
	rawContent json.RawMessage,
	knownMsgIDs map[string]bool,
	sentToolUseMsgID map[string]string,
	drafts *[]parsedDraftItem,
) {
	trimmed := bytes.TrimSpace(rawContent)
	if len(trimmed) == 0 {
		return
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			emitClaudeText(sessionID, entryKey, 0, entryType, ts, s, knownMsgIDs, drafts)
		}
		return
	}
	if trimmed[0] != '[' {
		return
	}
	var blocks []claudeContentBlock
	if json.Unmarshal(trimmed, &blocks) != nil {
		return
	}
	for idx, blk := range blocks {
		switch blk.Type {
		case "text":
			emitClaudeText(sessionID, entryKey, idx, entryType, ts, blk.Text, knownMsgIDs, drafts)
		case "tool_use":
			if entryType != "assistant" {
				continue
			}
			isSend := isCrewbellSendMessageTool(blk.Name)
			*drafts = append(*drafts, parsedDraftItem{
				item: convItem{
					ID:      fmt.Sprintf("c:%s:%s:%d", sessionID, entryKey, idx),
					Ts:      ts,
					Kind:    "tool",
					Role:    "assistant",
					Text:    formatToolSummary(blk.Name, blk.Input),
					session: sessionID,
				},
				isSendMsg: isSend,
				toolUseID: blk.ID,
			})
		case "tool_result":
			// Never send tool output! Only inspect for "Sent (m123)" to deduplicate send_message calls.
			if blk.ToolUseID != "" && len(blk.Content) > 0 {
				if msgID := extractSentMsgID(blk.Content); msgID != "" {
					sentToolUseMsgID[blk.ToolUseID] = msgID
				}
			}
			// thinking, redacted_thinking, image, etc. are never sent.
		}
	}
}

func extractSentMsgID(raw json.RawMessage) string {
	// Keep scan tiny: Sent (m123) is always near the start.
	if len(raw) > 2048 {
		raw = raw[:2048]
	}
	if m := sentMsgResultRe.FindSubmatch(raw); len(m) == 2 {
		return string(m[1])
	}
	return ""
}

func isCrewbellSendMessageTool(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	return low == "send_message" || strings.HasSuffix(low, "__send_message")
}

func emitClaudeText(
	sessionID, entryKey string,
	blockIdx int,
	entryType string,
	ts int64,
	rawText string,
	knownMsgIDs map[string]bool,
	drafts *[]parsedDraftItem,
) {
	cleaned := strings.TrimSpace(stripSystemTags(rawText))
	if cleaned == "" {
		return
	}
	if entryType == "user" {
		cleaned = stripKnownCrewbellMessages(cleaned, knownMsgIDs)
		if cleaned == "" {
			return
		}
	}
	cleaned = redactScreenSecrets(cleaned)
	*drafts = append(*drafts, parsedDraftItem{
		item: convItem{
			ID:      fmt.Sprintf("c:%s:%s:%d", sessionID, entryKey, blockIdx),
			Ts:      ts,
			Kind:    "text",
			Role:    entryType,
			Text:    cleaned,
			session: sessionID,
		},
	})
}

// stripKnownCrewbellMessages removes any [Crewbell] <name> · cb:<id> blocks whose id is
// already in knownMsgIDs (including grouped multi-message wakes), while preserving any
// owner-typed text around them and any unknown cb:<id> blocks.
func stripKnownCrewbellMessages(text string, knownMsgIDs map[string]bool) string {
	s := strings.ReplaceAll(text, "\r\n", "\n")
	// Drop internal hub wake nudges that carry no user text.
	if strings.HasPrefix(strings.TrimSpace(s), "Please handle Crewbell message") {
		return ""
	}
	locs := crewbellMsgStartRe.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return strings.TrimSpace(s)
	}
	var kept []string
	// Preserve any owner text before the first [Crewbell] header (excluding the hook boilerplate line).
	prefix := strings.TrimSpace(s[:locs[0][0]])
	prefix = strings.TrimSpace(strings.TrimPrefix(prefix, "Unread Crewbell messages delivered on session start:"))
	if prefix != "" {
		kept = append(kept, prefix)
	}
	for i, loc := range locs {
		msgID := s[loc[2]:loc[3]]
		segStart := loc[0]
		segEnd := len(s)
		if i+1 < len(locs) {
			segEnd = locs[i+1][0]
		}
		seg := strings.TrimSpace(s[segStart:segEnd])
		seg = strings.TrimSpace(strings.TrimSuffix(seg, "---"))
		if knownMsgIDs[msgID] {
			continue
		}
		if seg != "" {
			kept = append(kept, seg)
		}
	}
	return strings.TrimSpace(strings.Join(kept, "\n\n"))
}

// formatToolSummary returns a single plain human line per tool call — NEVER command text
// and NEVER tool output — with secrets filtered.
func formatToolSummary(name string, rawInput json.RawMessage) string {
	var in map[string]any
	_ = json.Unmarshal(rawInput, &in)
	fileBase := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := in[k].(string); ok && strings.TrimSpace(v) != "" {
				return redactScreenSecrets(filepath.Base(strings.TrimSpace(v)))
			}
		}
		return ""
	}
	shortName := strings.TrimSpace(name)
	if idx := strings.LastIndex(shortName, "__"); idx >= 0 {
		shortName = shortName[idx+2:]
	}
	switch strings.ToLower(shortName) {
	case "bash", "run_command":
		return "Ran a command"
	case "edit", "multi_edit", "multiedit", "edit_file":
		if f := fileBase("file_path", "path", "Path"); f != "" {
			return "Edited " + f
		}
		return "Edited a file"
	case "write", "write_file":
		if f := fileBase("file_path", "path", "Path"); f != "" {
			return "Wrote " + f
		}
		return "Wrote a file"
	case "read", "read_file":
		if f := fileBase("file_path", "path", "Path"); f != "" {
			return "Read " + f
		}
		return "Read a file"
	case "grep", "search", "ripgrep":
		return "Searched files"
	case "glob", "ls", "list_dir":
		return "Listed files"
	case "webfetch", "websearch", "search_web":
		return "Checked the web"
	case "agent", "task":
		return "Delegated a task"
	default:
		if shortName == "" {
			return "Used a tool"
		}
		return "Used " + redactScreenSecrets(shortName)
	}
}
