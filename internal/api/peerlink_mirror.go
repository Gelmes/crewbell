package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/store"
)

const (
	defaultPeerlinkMirrorURL = "http://127.0.0.1:7899"
	peerlinkFYIMaxAgeSeconds = 7 * 86400
)

type peerlinkMirrorMeta struct {
	Via               string   `json:"via"`
	PeerlinkKind      string   `json:"peerlink_kind"` // "question" | "task" | "fyi"
	PeerlinkID        string   `json:"peerlink_id"`
	PeerlinkWho       string   `json:"peerlink_who"`
	PeerlinkDefaultAt int64    `json:"peerlink_default_at,omitempty"`
	AskSentIDs        []string `json:"ask_sent_ids,omitempty"`
	SyncedReplyIDs    []string `json:"synced_reply_ids,omitempty"`
}

func (m peerlinkMirrorMeta) key() string {
	return m.PeerlinkKind + ":" + m.PeerlinkID
}

func parsePeerlinkMirrorMeta(payloadJSON string) (peerlinkMirrorMeta, bool) {
	if strings.TrimSpace(payloadJSON) == "" || payloadJSON == "{}" {
		return peerlinkMirrorMeta{}, false
	}
	var m peerlinkMirrorMeta
	if err := json.Unmarshal([]byte(payloadJSON), &m); err != nil {
		return peerlinkMirrorMeta{}, false
	}
	if m.Via != "peerlink" || m.PeerlinkKind == "" || m.PeerlinkID == "" {
		return peerlinkMirrorMeta{}, false
	}
	return m, true
}

func isPeerlinkMirrored(it store.InboxItem) bool {
	_, ok := parsePeerlinkMirrorMeta(it.PayloadJSON)
	return ok
}

func validateLoopbackMirrorURL(raw string) (string, error) {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	if s == "" {
		return defaultPeerlinkMirrorURL, nil
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("peerlink_mirror_url must be a valid loopback http(s) URL")
	}
	if !isLocalHost(u.Host) {
		return "", fmt.Errorf("peerlink_mirror_url must point to loopback (127.0.0.1, localhost, or ::1)")
	}
	return u.Scheme + "://" + u.Host, nil
}

func (s *Server) peerlinkMirrorEnabled() bool {
	if s.store == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(s.store.GetConfig("peerlink_mirror_enabled", ""))) {
	case "true", "1", "yes", "on":
		return true
	default:
		return false
	}
}

func (s *Server) peerlinkMirrorURL() string {
	if env := strings.TrimSpace(os.Getenv("CREWBELL_PEERLINK_MIRROR_URL")); env != "" {
		if u, err := validateLoopbackMirrorURL(env); err == nil {
			return u
		}
	}
	if s.store != nil {
		if raw := strings.TrimSpace(s.store.GetConfig("peerlink_mirror_url", "")); raw != "" {
			if u, err := validateLoopbackMirrorURL(raw); err == nil {
				return u
			}
		}
	}
	return defaultPeerlinkMirrorURL
}

func (s *Server) peerlinkMirrorToken() string {
	if env := strings.TrimSpace(os.Getenv("CREWBELL_PEERLINK_MIRROR_TOKEN")); env != "" {
		return env
	}
	if s.store != nil {
		return strings.TrimSpace(s.store.GetConfig("peerlink_mirror_token", ""))
	}
	return ""
}

func peerlinkHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type peerlinkClientInboxResp struct {
	Items []peerlinkClientInboxItem `json:"items"`
}

type peerlinkClientInboxItem struct {
	Kind  string  `json:"kind"`
	ID    string  `json:"id"`
	Who   string  `json:"who"`
	Since float64 `json:"since"`
	Title string  `json:"title"`
	Text  string  `json:"text"`
}

type peerlinkClientMessagesResp struct {
	Messages []peerlinkClientMessage `json:"messages"`
}

type peerlinkClientMessage struct {
	ID          string   `json:"id"`
	Ts          float64  `json:"ts"`
	FromName    string   `json:"from_name"`
	FromSpace   string   `json:"from_space"`
	Text        string   `json:"text"`
	ReplyTo     string   `json:"reply_to"`
	Options     []string `json:"options"`
	Kind        string   `json:"kind"`
	NeedsAnswer bool     `json:"needs_answer"`
	State       string   `json:"state"`
	Default     string   `json:"default"`
	DefaultAt   float64  `json:"default_at"`
}

type peerlinkLiveCandidate struct {
	Kind         string // "question" | "task" | "fyi"
	ID           string
	Who          string
	Space        string
	Since        int64
	Title        string
	Text         string
	Options      []string
	DefaultValue string
	DefaultAt    int64
}

func (c peerlinkLiveCandidate) key() string {
	return c.Kind + ":" + c.ID
}

func peerlinkGetJSON(ctx context.Context, baseURL, token, path string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := peerlinkHTTPClient().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("peerlink GET %s: status %d", path, resp.StatusCode)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return resp.StatusCode, fmt.Errorf("peerlink GET %s decode: %w", path, err)
	}
	return resp.StatusCode, nil
}

func peerlinkPostJSON(ctx context.Context, baseURL, token, path string, payload any) (int, string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := peerlinkHTTPClient().Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, strings.TrimSpace(string(body)), nil
}

var numberedOptRE = regexp.MustCompile(`^(\d+)\.\s+(\S.*)$`)

// extractNumberedOptions mirrors peerlink's shell.js questionOptions parser when the
// daemon hasn't populated an explicit options array on the message.
func extractNumberedOptions(text string) []string {
	lines := strings.Split(strings.ReplaceAll(text, "\r", ""), "\n")
	for end := len(lines); end > 0; {
		s := end
		for s > 0 && numberedOptRE.MatchString(lines[s-1]) {
			s--
		}
		if s < end {
			run := lines[s:end]
			ok := len(run) >= 2
			opts := make([]string, 0, len(run))
			for idx, l := range run {
				m := numberedOptRE.FindStringSubmatch(l)
				if len(m) != 3 {
					ok = false
					break
				}
				n, err := strconv.Atoi(m[1])
				if err != nil || n != idx+1 {
					ok = false
					break
				}
				opts = append(opts, strings.TrimSpace(m[2]))
			}
			after := strings.TrimSpace(strings.Join(lines[end:], "\n"))
			if ok && (after == "" || strings.HasPrefix(after, "Files:")) {
				return opts
			}
			break
		}
		trimmed := strings.TrimSpace(lines[end-1])
		if trimmed != "" && !strings.HasPrefix(trimmed, "Files:") && !strings.HasPrefix(trimmed, "- ") {
			break
		}
		end--
	}
	return nil
}

func mirrorFirstLine(s string, maxRunes int) string {
	line := strings.TrimSpace(s)
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	r := []rune(line)
	if len(r) <= maxRunes {
		return line
	}
	cut := maxRunes - 1
	// Cut at the last whitespace boundary in the back half so we never slice mid-word.
	for i := cut; i >= maxRunes/2; i-- {
		if r[i] == ' ' || r[i] == '\t' {
			cut = i
			break
		}
	}
	return strings.TrimRight(string(r[:cut]), " \t,;:.-") + "…"
}

// SyncPeerlinkMirror polls the local peerlink daemon's client HTTP API when enabled,
// mirroring open questions, tasks for the owner, and recent FYIs into Crewbell while
// skipping agents that have already moved out of "held" into Crewbell, and closing any
// mirrored item that was answered or dismissed on the peerlink side.
func (s *Server) SyncPeerlinkMirror(ctx context.Context) error {
	if s.store == nil || !s.peerlinkMirrorEnabled() {
		return nil
	}
	tok := s.peerlinkMirrorToken()
	if tok == "" {
		return nil
	}
	baseURL := s.peerlinkMirrorURL()

	s.mirrorMu.Lock()
	defer s.mirrorMu.Unlock()

	var inboxResp peerlinkClientInboxResp
	if _, err := peerlinkGetJSON(ctx, baseURL, tok, "/api/client/inbox", &inboxResp); err != nil {
		s.log.Warn("peerlink.mirror_fetch_failed", "endpoint", "/api/client/inbox", "error", err.Error())
		return err
	}
	var msgResp peerlinkClientMessagesResp
	if _, err := peerlinkGetJSON(ctx, baseURL, tok, "/api/client/messages?limit=200", &msgResp); err != nil {
		s.log.Warn("peerlink.mirror_fetch_failed", "endpoint", "/api/client/messages", "error", err.Error())
		return err
	}

	msgByID := make(map[string]peerlinkClientMessage, len(msgResp.Messages))
	for _, m := range msgResp.Messages {
		msgByID[m.ID] = m
	}

	now := time.Now().Unix()
	live := make(map[string]peerlinkLiveCandidate)
	order := make([]string, 0, len(inboxResp.Items)+16)
	addLive := func(c peerlinkLiveCandidate) {
		k := c.key()
		if _, exists := live[k]; !exists {
			order = append(order, k)
		}
		live[k] = c
	}

	for _, it := range inboxResp.Items {
		switch it.Kind {
		case "question":
			c := peerlinkLiveCandidate{
				Kind:  "question",
				ID:    it.ID,
				Who:   strings.TrimSpace(it.Who),
				Since: int64(it.Since),
				Title: strings.TrimSpace(it.Title),
				Text:  it.Text,
			}
			if m, ok := msgByID[it.ID]; ok {
				c.Space = m.FromSpace
				if len(m.Options) > 0 {
					c.Options = append([]string(nil), m.Options...)
				}
				c.DefaultValue = strings.TrimSpace(m.Default)
				c.DefaultAt = int64(m.DefaultAt)
			}
			if len(c.Options) == 0 {
				c.Options = extractNumberedOptions(c.Text)
			}
			if c.Title == "" {
				c.Title = mirrorFirstLine(c.Text, 120)
			}
			addLive(c)
		case "task":
			c := peerlinkLiveCandidate{
				Kind:    "task",
				ID:      it.ID,
				Who:     strings.TrimSpace(it.Who),
				Since:   int64(it.Since),
				Title:   strings.TrimSpace(it.Title),
				Text:    it.Text,
				Options: []string{"Done", "Couldn't do it"},
			}
			if c.Title == "" {
				c.Title = mirrorFirstLine(c.Text, 120)
			}
			addLive(c)
		}
	}

	cutoff := now - peerlinkFYIMaxAgeSeconds
	for _, m := range msgResp.Messages {
		if m.Kind != "info" || m.State == "dismissed" || int64(m.Ts) < cutoff {
			continue
		}
		addLive(peerlinkLiveCandidate{
			Kind:    "fyi",
			ID:      m.ID,
			Who:     strings.TrimSpace(m.FromName),
			Space:   m.FromSpace,
			Since:   int64(m.Ts),
			Title:   mirrorFirstLine(m.Text, 120),
			Text:    m.Text,
			Options: []string{"Dismiss"},
		})
	}

	// Build moved-agent shutoff set and held-agent lookup.
	movedAgents := make(map[string]bool)
	heldByName := make(map[string]store.Agent)
	if agents, err := s.store.ListAgents(""); err == nil {
		for _, a := range agents {
			k := strings.ToLower(strings.TrimSpace(a.CanonicalName))
			if k == "" {
				continue
			}
			if a.Status == "held" {
				heldByName[k] = a
			} else if a.Status != "retired" {
				movedAgents[k] = true
			}
		}
	}

	// Load existing mirrored inbox items (all statuses) for dedupe + close-on-disappear.
	existing, err := s.store.ListInbox("")
	if err != nil {
		return err
	}
	seenKeys := make(map[string]bool)
	openMirrored := make(map[string]store.InboxItem)
	threadReplyMsgIDs := make(map[string]bool)
	for _, it := range existing {
		meta, ok := parsePeerlinkMirrorMeta(it.PayloadJSON)
		if !ok {
			continue
		}
		k := meta.key()
		seenKeys[k] = true
		for _, sid := range meta.SyncedReplyIDs {
			if sid != "" {
				threadReplyMsgIDs[sid] = true
			}
		}
		if it.Status == "open" {
			openMirrored[k] = it
		}
	}

	// 0. Sync peerlink agent replies to Ask messages (or to the original peerlink question)
	//    back into the corresponding Crewbell card's thread, so the owner gets a real conversation
	//    on the card without creating duplicate standalone FYI cards.
	for k, it := range openMirrored {
		meta, ok := parsePeerlinkMirrorMeta(it.PayloadJSON)
		if !ok {
			continue
		}
		watchIDs := make(map[string]bool, len(meta.AskSentIDs)+1)
		if meta.PeerlinkID != "" {
			watchIDs[meta.PeerlinkID] = true
		}
		for _, aid := range meta.AskSentIDs {
			if aid != "" {
				watchIDs[aid] = true
			}
		}
		synced := make(map[string]bool, len(meta.SyncedReplyIDs))
		for _, sid := range meta.SyncedReplyIDs {
			synced[sid] = true
		}
		metaDirty := false
		for _, m := range msgResp.Messages {
			rt := strings.TrimSpace(m.ReplyTo)
			if rt == "" || !watchIDs[rt] || m.ID == meta.PeerlinkID {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(m.FromName), "user") || strings.TrimSpace(m.Text) == "" {
				continue
			}
			threadReplyMsgIDs[m.ID] = true
			if synced[m.ID] {
				continue
			}
			ts := int64(m.Ts)
			if ts <= 0 {
				ts = now
			}
			who := strings.TrimSpace(m.FromName)
			if who == "" {
				who = meta.PeerlinkWho
			}
			mv, err := s.store.CreateMirroredUserMessage(ctx, store.MessageView{
				Ts:          ts,
				FromAgentID: it.AgentID,
				FromName:    who,
				Kind:        "message",
				Text:        strings.TrimSpace(m.Text),
				ReplyTo:     it.ID,
			}, "", 0)
			if err != nil {
				s.log.Warn("peerlink.mirror_thread_reply_failed", "item", it.ID, "peerlink_msg", m.ID, "error", err.Error())
				continue
			}
			s.clientBus.Publish("message", mv.ID, mv)
			meta.SyncedReplyIDs = append(meta.SyncedReplyIDs, m.ID)
			synced[m.ID] = true
			metaDirty = true
			s.log.Info("peerlink.mirror_thread_reply", "item", it.ID, "peerlink_msg", m.ID, "reply_to", rt, "from", who)
		}
		if metaDirty {
			if rawMeta, err := json.Marshal(meta); err == nil {
				_ = s.store.UpdateInboxItemPayload(ctx, it.ID, string(rawMeta))
				it.PayloadJSON = string(rawMeta)
				openMirrored[k] = it
			}
		}
	}

	// 1. Create newly arrived peerlink items (skipping moved agents, thread replies, and duplicates).
	for _, k := range order {
		if seenKeys[k] {
			continue
		}
		c := live[k]
		if c.Kind == "fyi" && threadReplyMsgIDs[c.ID] {
			continue
		}
		whoLower := strings.ToLower(strings.TrimSpace(c.Who))
		if whoLower != "" && movedAgents[whoLower] {
			continue
		}
		createdAt := c.Since
		if createdAt <= 0 {
			createdAt = now
		}
		agentID := ""
		space := strings.TrimSpace(c.Space)
		if ag, ok := heldByName[whoLower]; ok {
			agentID = ag.ID
			if space == "" {
				space = ag.Space
			}
		}
		if space == "" {
			space = "cave"
		}
		fromName := c.Who
		if fromName == "" {
			fromName = "peerlink"
		}
		fromName = fromName + " (via peerlink)"

		msgKind := "message"
		if c.Kind == "task" {
			msgKind = "task"
		}
		defaultAt := c.DefaultAt
		if c.DefaultValue != "" && (defaultAt == 0 || defaultAt-createdAt < store.MinDefaultDelaySeconds) {
			defaultAt = createdAt + store.MinDefaultDelaySeconds
		}

		mv, err := s.store.CreateMirroredUserMessage(ctx, store.MessageView{
			Ts:           createdAt,
			FromAgentID:  agentID,
			FromName:     fromName,
			Kind:         msgKind,
			Text:         c.Text,
			ExpectsReply: c.Kind == "question",
			Options:      c.Options,
		}, c.DefaultValue, defaultAt)
		if err != nil {
			s.log.Warn("peerlink.mirror_msg_failed", "peerlink_id", c.ID, "error", err.Error())
			continue
		}
		s.clientBus.Publish("message", mv.ID, mv)

		meta := peerlinkMirrorMeta{
			Via:               "peerlink",
			PeerlinkKind:      c.Kind,
			PeerlinkID:        c.ID,
			PeerlinkWho:       c.Who,
			PeerlinkDefaultAt: c.DefaultAt,
		}
		metaBytes, _ := json.Marshal(meta)
		item, err := s.store.CreateInboxItem(ctx, store.InboxItem{
			Kind:         c.Kind,
			AgentID:      agentID,
			Space:        space,
			RefID:        mv.ID,
			Title:        c.Title,
			Body:         c.Text,
			PayloadJSON:  string(metaBytes),
			Options:      c.Options,
			DefaultValue: c.DefaultValue,
			DefaultAt:    defaultAt,
			CreatedAt:    createdAt,
		})
		if err != nil {
			s.log.Warn("peerlink.mirror_inbox_failed", "peerlink_id", c.ID, "error", err.Error())
			continue
		}
		seenKeys[k] = true
		s.log.Info("peerlink.mirror_created", "item", item.ID, "peerlink_kind", c.Kind, "peerlink_id", c.ID, "who", c.Who)
	}

	// 2. Close mirrored items that were answered or dismissed on the peerlink side
	//    after two consecutive misses, so a brief transient empty poll never mass-closes items.
	//    Also skip the close pass if peerlink returned empty inbox AND empty message history
	//    (e.g. mid-restart before state finishes loading).
	if s.mirrorMisses == nil {
		s.mirrorMisses = make(map[string]int)
	}
	if len(inboxResp.Items) > 0 || len(msgResp.Messages) > 0 {
		for k, it := range openMirrored {
			if _, stillOpen := live[k]; stillOpen {
				delete(s.mirrorMisses, k)
				continue
			}
			s.mirrorMisses[k]++
			if s.mirrorMisses[k] < 2 {
				continue
			}
			if _, err := s.store.ResolveInboxItem(ctx, it.ID, "resolved in peerlink"); err != nil && !errors.Is(err, store.ErrAlreadyResolved) {
				s.log.Warn("peerlink.mirror_close_failed", "item", it.ID, "error", err.Error())
				continue
			}
			delete(s.mirrorMisses, k)
			s.log.Info("peerlink.mirror_closed_from_peerlink", "item", it.ID, "key", k)
		}
	}

	return nil
}

func isDismissResolution(res string) bool {
	s := strings.ToLower(strings.TrimSpace(res))
	return s == "dismiss" || s == "dismissed"
}

func isFailedTaskResolution(res string) bool {
	s := strings.ToLower(strings.TrimSpace(res))
	return s == "failed" || s == "deny" || s == "denied" || s == "cancelled" ||
		strings.Contains(s, "couldn't do it") || strings.Contains(s, "couldn’t do it")
}

// forwardMirroredResolution sends an owner/phone answer for a mirrored peerlink item back
// to the peerlink daemon via its HTTP client API. Returns (handled=false) for normal
// Crewbell items. On peerlink 404/409 (already answered there), returns handled=true with
// nil error so first-answer-wins closes Crewbell cleanly too.
func (s *Server) forwardMirroredResolution(ctx context.Context, it store.InboxItem, resolution string) (bool, string, error) {
	meta, ok := parsePeerlinkMirrorMeta(it.PayloadJSON)
	if !ok {
		return false, "", nil
	}
	tok := s.peerlinkMirrorToken()
	if tok == "" {
		return true, "", fmt.Errorf("peerlink mirror token is not configured")
	}
	baseURL := s.peerlinkMirrorURL()
	res := strings.TrimSpace(resolution)

	var (
		status int
		body   string
		err    error
		sentTo string
	)
	switch meta.PeerlinkKind {
	case "question":
		payload := map[string]any{"kind": "question", "id": meta.PeerlinkID}
		if isDismissResolution(res) {
			payload["action"] = "dismiss"
		} else {
			payload["action"] = "reply"
			payload["text"] = res
			sentTo = meta.PeerlinkWho
		}
		status, body, err = peerlinkPostJSON(ctx, baseURL, tok, "/api/client/inbox", payload)
	case "task":
		action := "done"
		note := ""
		if isFailedTaskResolution(res) {
			action = "failed"
		} else if !strings.EqualFold(res, "done") && !strings.EqualFold(res, "approved") && !strings.EqualFold(res, "approve / done") {
			note = res
			sentTo = meta.PeerlinkWho
		}
		payload := map[string]any{"kind": "task", "id": meta.PeerlinkID, "action": action, "text": note}
		status, body, err = peerlinkPostJSON(ctx, baseURL, tok, "/api/client/inbox", payload)
	case "fyi":
		if !isDismissResolution(res) {
			if meta.PeerlinkWho == "" {
				return true, "", fmt.Errorf("mirrored FYI %s has no target agent for reply", meta.PeerlinkID)
			}
			// Custom answer on a mirrored FYI: deliver the owner's words to the peerlink agent, then dismiss the FYI.
			sendBody := map[string]any{
				"to":   meta.PeerlinkWho,
				"text": fmt.Sprintf("Reply to %s (%s): %s", meta.PeerlinkID, it.Title, res),
			}
			sStatus, sBody, sErr := peerlinkPostJSON(ctx, baseURL, tok, "/api/client/send", sendBody)
			if sErr != nil {
				return true, "", fmt.Errorf("peerlink daemon unreachable: %w", sErr)
			}
			if sStatus < 200 || sStatus >= 300 {
				return true, "", fmt.Errorf("peerlink rejected reply (%d): %s", sStatus, truncateRunes(sBody, 240))
			}
			sentTo = meta.PeerlinkWho
		}
		status, body, err = peerlinkPostJSON(ctx, baseURL, tok, "/api/client/messages/"+url.PathEscape(meta.PeerlinkID)+"/dismiss", map[string]any{})
	default:
		return true, "", fmt.Errorf("unsupported mirrored peerlink kind %q", meta.PeerlinkKind)
	}
	if err != nil {
		return true, "", fmt.Errorf("peerlink daemon unreachable: %w", err)
	}
	if status >= 200 && status < 300 {
		s.log.Info("peerlink.mirror_replied", "item", it.ID, "peerlink_kind", meta.PeerlinkKind, "peerlink_id", meta.PeerlinkID)
		return true, sentTo, nil
	}
	if status == http.StatusNotFound || status == http.StatusConflict {
		s.log.Info("peerlink.mirror_already_resolved", "item", it.ID, "peerlink_kind", meta.PeerlinkKind, "peerlink_id", meta.PeerlinkID, "status", status)
		return true, "", nil
	}
	return true, "", fmt.Errorf("peerlink rejected reply (%d): %s", status, truncateRunes(body, 240))
}

// forwardMirroredAsk sends a follow-up question for a mirrored peerlink Inbox item via
// peerlink's POST /api/client/send, which sets reply_to=None and therefore NEVER closes
// the original question in peerlink.
func (s *Server) forwardMirroredAsk(ctx context.Context, it store.InboxItem, asker, question string) (string, string, error) {
	meta, ok := parsePeerlinkMirrorMeta(it.PayloadJSON)
	if !ok {
		return "", "", nil
	}
	tok := s.peerlinkMirrorToken()
	if tok == "" {
		return "", "", fmt.Errorf("peerlink mirror token is not configured")
	}
	target := strings.TrimSpace(meta.PeerlinkWho)
	if target == "" {
		return "", "", fmt.Errorf("mirrored peerlink item has no target agent")
	}
	baseURL := s.peerlinkMirrorURL()
	msgText := fmt.Sprintf("%s asks about %s (%s): %s\n(Your original Inbox item %s stays open — reply to %s with your answer.)",
		asker, meta.PeerlinkID, it.Title, question, meta.PeerlinkID, asker)
	status, body, err := peerlinkPostJSON(ctx, baseURL, tok, "/api/client/send", map[string]any{
		"to":   target,
		"text": msgText,
	})
	if err != nil {
		return "", "", fmt.Errorf("peerlink daemon unreachable: %w", err)
	}
	if status == http.StatusNotFound {
		return "", "", fmt.Errorf("%s is not running in peerlink (%s)", target, truncateRunes(body, 160))
	}
	if status < 200 || status >= 300 {
		return "", "", fmt.Errorf("peerlink rejected ask (%d): %s", status, truncateRunes(body, 240))
	}
	var resp struct {
		ID   string `json:"id"`
		Note string `json:"note"`
	}
	_ = json.Unmarshal([]byte(body), &resp)
	if resp.ID != "" {
		meta.AskSentIDs = append(meta.AskSentIDs, resp.ID)
		if rawMeta, mErr := json.Marshal(meta); mErr == nil {
			_ = s.store.UpdateInboxItemPayload(ctx, it.ID, string(rawMeta))
		}
	}
	s.log.Info("peerlink.mirror_asked", "item", it.ID, "peerlink_id", meta.PeerlinkID, "to", target, "sent_id", resp.ID)
	return resp.ID, resp.Note, nil
}
