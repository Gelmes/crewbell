package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/store"
	"github.com/crewbell/crewbell/internal/webpush"
)

const vapidKeyFileName = "vapid.json"

type pendingVAPIDKey struct {
	ID         string           `json:"id"`
	InboxID    string           `json:"inbox_id,omitempty"`
	DeviceID   string           `json:"device_id"`
	DeviceName string           `json:"device_name"`
	Key        webpush.VAPIDKey `json:"key"`
	CreatedAt  int64            `json:"created_at"`
}

func keyFingerprint(pub string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(pub)))
	return hex.EncodeToString(sum[:6])
}

func (s *Server) configuredVAPIDSubject() string {
	if s.store != nil {
		if sub := strings.TrimSpace(s.store.GetConfig("vapid_subject", "")); sub != "" {
			return sub
		}
	}
	return webpush.DefaultSubject
}

func (s *Server) routesPush() {
	s.mux.HandleFunc("GET /v1/client/push/key", s.handleGetPushKey)
	s.mux.HandleFunc("POST /v1/client/push/key", s.handleSetPushKey)
}

func (s *Server) SetPushSender(sender *webpush.Sender) {
	s.pushMu.Lock()
	s.pushSender = sender
	s.pushMu.Unlock()
}

func (s *Server) getPushSender() *webpush.Sender {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	if s.pushSender == nil {
		s.pushSender = webpush.NewSender()
	}
	return s.pushSender
}

func (s *Server) loadActiveVAPIDKey() (webpush.VAPIDKey, bool) {
	if s.homeDir != "" {
		p := filepath.Join(s.homeDir, vapidKeyFileName)
		if b, err := os.ReadFile(p); err == nil {
			var k webpush.VAPIDKey
			if json.Unmarshal(b, &k) == nil && k.Validate() == nil {
				return k, true
			}
		}
	}
	if s.store != nil {
		raw := strings.TrimSpace(s.store.GetConfig("vapid_key_json", ""))
		if raw != "" {
			var k webpush.VAPIDKey
			if json.Unmarshal([]byte(raw), &k) == nil && k.Validate() == nil {
				return k, true
			}
		}
	}
	return webpush.VAPIDKey{}, false
}

func (s *Server) saveActiveVAPIDKey(ctx context.Context, k webpush.VAPIDKey) error {
	if err := k.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(k.Subject) == "" {
		k.Subject = webpush.DefaultSubject
	}
	b, err := json.Marshal(k)
	if err != nil {
		return err
	}
	if s.homeDir != "" {
		if err := os.MkdirAll(s.homeDir, 0o700); err != nil {
			return err
		}
		p := filepath.Join(s.homeDir, vapidKeyFileName)
		if err := os.WriteFile(p, append(b, '\n'), 0o600); err != nil {
			return err
		}
		return nil
	}
	if s.store != nil {
		return s.store.SetConfig(ctx, "vapid_key_json", string(b))
	}
	return nil
}

func (s *Server) loadPendingVAPIDKey() (pendingVAPIDKey, bool) {
	if s.store == nil {
		return pendingVAPIDKey{}, false
	}
	raw := strings.TrimSpace(s.store.GetConfig("pending_vapid_key_json", ""))
	if raw == "" {
		return pendingVAPIDKey{}, false
	}
	var p pendingVAPIDKey
	if json.Unmarshal([]byte(raw), &p) != nil || p.ID == "" {
		return pendingVAPIDKey{}, false
	}
	return p, true
}

func (s *Server) handleGetPushKey(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireClient(w, r, "inbox:read"); !ok {
		return
	}
	_, hasPending := s.loadPendingVAPIDKey()
	if k, ok := s.loadActiveVAPIDKey(); ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"publicKey": k.PublicKey,
			"subject":   k.Subject,
			"status":    "active",
			"pending":   hasPending,
		})
		return
	}
	if hasPending || r.URL.Query().Get("create") == "0" {
		status := "none"
		if hasPending {
			status = "pending"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"publicKey": "",
			"status":    status,
			"pending":   hasPending,
		})
		return
	}
	k, err := webpush.GenerateVAPIDKey(s.configuredVAPIDSubject())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.saveActiveVAPIDKey(r.Context(), k); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("push.key_generated", "subject", k.Subject)
	writeJSON(w, http.StatusOK, map[string]any{
		"publicKey": k.PublicKey,
		"subject":   k.Subject,
		"status":    "active",
		"source":    "hub",
		"pending":   false,
	})
}

func (s *Server) handleSetPushKey(w http.ResponseWriter, r *http.Request) {
	dev, isOwner, ok := s.requireClient(w, r, "inbox:read")
	if !ok {
		return
	}
	var body webpush.VAPIDKey
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := body.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(body.Subject) == "" {
		body.Subject = s.configuredVAPIDSubject()
	}
	if isOwner {
		if err := s.saveActiveVAPIDKey(r.Context(), body); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = s.store.SetConfig(r.Context(), "pending_vapid_key_json", "")
		s.log.Info("push.key_approved", "actor", "owner")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"status":    "active",
			"publicKey": body.PublicKey,
		})
		return
	}

	// Dismiss any superseded pending approval item before creating a new one (N6).
	if prev, hasPrev := s.loadPendingVAPIDKey(); hasPrev && prev.InboxID != "" {
		_, _ = s.store.ResolveInboxItem(r.Context(), prev.InboxID, "superseded")
	}

	pendingID := "pk_" + randomHex(6)
	newFP := keyFingerprint(body.PublicKey)
	bodyText := fmt.Sprintf("Device %s (%s) wants to install Web Push VAPID key (fp:%s).", dev.Name, dev.ID, newFP)
	if cur, hasCur := s.loadActiveVAPIDKey(); hasCur {
		bodyText += fmt.Sprintf(" Replaces active key (fp:%s) and clears other devices' push subscriptions so they re-subscribe.", keyFingerprint(cur.PublicKey))
	}
	item, err := s.store.CreateInboxItem(r.Context(), store.InboxItem{
		Kind:    "push_key_approval",
		AgentID: dev.ID,
		Space:   "default",
		RefID:   pendingID,
		Title:   fmt.Sprintf("Allow alert key from %s?", dev.Name),
		Body:    bodyText,
		Options: []string{"Approve", "Reject"},
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	pend := pendingVAPIDKey{
		ID:         pendingID,
		InboxID:    item.ID,
		DeviceID:   dev.ID,
		DeviceName: dev.Name,
		Key:        body,
		CreatedAt:  time.Now().Unix(),
	}
	b, _ := json.Marshal(pend)
	if err := s.store.SetConfig(r.Context(), "pending_vapid_key_json", string(b)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("push.key_pending", "device", dev.ID, "inbox", item.ID, "fp", newFP)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":       true,
		"status":   "pending",
		"inbox_id": item.ID,
		"message":  "Waiting for OK on the hub",
	})
}

func (s *Server) handlePushKeyApprovalResolved(ctx context.Context, resolved store.InboxItem) {
	pend, ok := s.loadPendingVAPIDKey()
	if !ok || (resolved.RefID != "" && pend.ID != resolved.RefID) {
		return
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(resolved.Resolution)), "approve") {
		if err := s.saveActiveVAPIDKey(ctx, pend.Key); err != nil {
			s.log.Error("push.key_save_failed", "error", err.Error())
			return
		}
		_ = s.store.SetConfig(ctx, "pending_vapid_key_json", "")
		// Clear other devices' subscriptions tied to the old key so they re-subscribe cleanly (N6).
		if devs, err := s.store.ListDevices(); err == nil {
			for _, d := range devs {
				if d.ID != pend.DeviceID && d.RevokedAt == 0 && strings.TrimSpace(d.PushSubJSON) != "" {
					_ = s.store.UpdateDevicePushSub(ctx, d.ID, "")
				}
			}
		}
		s.log.Info("push.key_approved", "device", pend.DeviceID, "inbox", resolved.ID)
		return
	}
	_ = s.store.SetConfig(ctx, "pending_vapid_key_json", "")
	s.log.Info("push.key_rejected", "device", pend.DeviceID, "inbox", resolved.ID)
}

func isAlertableInboxKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "question", "task", "fyi", "approval", "workflow_gate", "workflow_proposal", "schedule_approval", "permission", "spawn":
		return true
	default:
		return false
	}
}

func truncateRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max-1]) + "…"
}

func pushTopicForItem(hubID, itemID string) string {
	prefix := strings.TrimSpace(hubID)
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	topic := itemID
	if prefix != "" {
		topic = prefix + "-" + itemID
	}
	if len(topic) > 32 {
		topic = topic[:32]
	}
	return topic
}

func (s *Server) buildInboxPushPayload(it store.InboxItem) (payload map[string]any, opts webpush.SendOptions, eventKind string, ok bool) {
	hid := s.hubID()
	topic := pushTopicForItem(hid, it.ID)
	switch it.Status {
	case "open":
		if !isAlertableInboxKind(it.Kind) {
			return nil, webpush.SendOptions{}, "", false
		}
		eventKind = it.Kind
		agentLabel := it.AgentID
		if it.AgentID != "" {
			if a, err := s.store.GetAgent(it.AgentID); err == nil && a.CanonicalName != "" {
				agentLabel = a.CanonicalName
			}
		}
		bodyLimit := 400
		if strings.EqualFold(it.Kind, "permission") {
			bodyLimit = 80 // N3: keep tool commands/file contents off lock screen
		}
		pushBody := it.Body
		// Never put terminal screen captures onto lock-screen Web Push notifications.
		if idx := strings.Index(pushBody, "Screen shows:"); idx >= 0 {
			pushBody = strings.TrimSpace(pushBody[:idx])
		}
		pushKind := it.Kind
		if strings.HasPrefix(it.RefID, "blocked:") {
			pushKind = "terminal_question"
			pushBody = "Answer this in the terminal."
		}
		payload = map[string]any{
			"hub":   hid,
			"kind":  pushKind,
			"id":    it.ID,
			"title": truncateRunes(it.Title, 140),
			"body":  truncateRunes(pushBody, bodyLimit),
			"agent": agentLabel,
			"tag":   it.ID,
		}
		if strings.HasPrefix(it.RefID, "blocked:") && it.AgentID != "" {
			payload["agent_id"] = it.AgentID
		}
		if len(it.Options) > 0 {
			capped := make([]string, 0, 4)
			for _, opt := range it.Options {
				if len(capped) >= 4 {
					break
				}
				capped = append(capped, truncateRunes(opt, 40))
			}
			payload["options"] = capped
		}
		if it.Kind == "permission" || it.Kind == "question" || it.Kind == "spawn" {
			payload["prompt"] = true
		}
		return payload, webpush.SendOptions{TTL: 86400, Urgency: "high", Topic: topic}, eventKind, true
	case "resolved", "dismissed":
		if !isAlertableInboxKind(it.Kind) {
			return nil, webpush.SendOptions{}, "", false
		}
		payload = map[string]any{
			"hub":  hid,
			"kind": "close",
			"tag":  it.ID,
		}
		return payload, webpush.SendOptions{TTL: 300, Urgency: "normal", Topic: topic}, "close", true
	default:
		return nil, webpush.SendOptions{}, "", false
	}
}

// dispatchInboxPush sends Web Push alerts (on open) or close events (on resolve/dismiss)
// to every active device with inbox:read and a stored push subscription.
func (s *Server) dispatchInboxPush(it store.InboxItem) {
	if s.store == nil {
		return
	}
	// One alert per question: if the hook-tracked question already sent a phone alert
	// for this agent, don't send a second open push when the 1-minute blocked card is created.
	if it.Status == "open" && strings.HasPrefix(it.RefID, "blocked:") && s.hasActiveQuestionAlertForAgent(it.AgentID) {
		return
	}
	key, ok := s.loadActiveVAPIDKey()
	if !ok {
		return
	}
	payload, opts, eventKind, ok := s.buildInboxPushPayload(it)
	if !ok {
		return
	}

	devs, err := s.store.ListDevices()
	if err != nil || len(devs) == 0 {
		return
	}
	sender := s.getPushSender()
	for _, dev := range devs {
		if dev.RevokedAt != 0 || !dev.HasCapability("inbox:read") || strings.TrimSpace(dev.PushSubJSON) == "" {
			continue
		}
		var sub webpush.Subscription
		if err := json.Unmarshal([]byte(dev.PushSubJSON), &sub); err != nil || strings.TrimSpace(sub.Endpoint) == "" {
			continue
		}
		devID := dev.ID
		go func(sub webpush.Subscription) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			res, err := sender.Send(ctx, key, sub, payload, opts)
			if err == nil {
				s.log.Info("push.sent", "device", devID, "item", it.ID, "kind", eventKind, "status", res.StatusCode)
				return
			}
			if res.Gone {
				pruneCtx, pruneCancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = s.store.UpdateDevicePushSub(pruneCtx, devID, "")
				pruneCancel()
				s.log.Warn("push.pruned", "device", devID, "item", it.ID, "status", res.StatusCode)
				return
			}
			s.log.Warn("push.failed", "device", devID, "item", it.ID, "status", res.StatusCode, "error", err.Error())
		}(sub)
	}
}

// dispatchQuestionPush sends a Web Push alert when a terminal question opens (without
// command text and without buttons) or a close event when the question is gone.
func (s *Server) dispatchQuestionPush(q *terminalQuestion, closeEvent bool) {
	if s.store == nil || q == nil {
		return
	}
	key, ok := s.loadActiveVAPIDKey()
	if !ok {
		return
	}
	hid := s.hubID()
	topic := pushTopicForItem(hid, q.ID)
	var payload map[string]any
	var opts webpush.SendOptions
	eventKind := "terminal_question"
	if closeEvent {
		eventKind = "close"
		payload = map[string]any{
			"hub":  hid,
			"kind": "close",
			"tag":  q.ID,
		}
		opts = webpush.SendOptions{TTL: 300, Urgency: "normal", Topic: topic}
	} else {
		agentLabel := q.AgentName
		if agentLabel == "" {
			agentLabel = q.AgentID
		}
		toolLabel := q.Tool
		if toolLabel == "" {
			toolLabel = "tool"
		}
		payload = map[string]any{
			"hub":      hid,
			"kind":     "terminal_question",
			"id":       q.ID,
			"agent_id": q.AgentID,
			"agent":    agentLabel,
			"title":    truncateRunes(fmt.Sprintf("%s needs an answer (%s)", agentLabel, toolLabel), 140),
			"body":     "Open the chat to review and answer.",
			"tag":      q.ID,
		}
		opts = webpush.SendOptions{TTL: 600, Urgency: "high", Topic: topic}
	}

	devs, err := s.store.ListDevices()
	if err != nil || len(devs) == 0 {
		return
	}
	sender := s.getPushSender()
	for _, dev := range devs {
		if dev.RevokedAt != 0 || !dev.HasCapability("inbox:read") || strings.TrimSpace(dev.PushSubJSON) == "" {
			continue
		}
		var sub webpush.Subscription
		if err := json.Unmarshal([]byte(dev.PushSubJSON), &sub); err != nil || strings.TrimSpace(sub.Endpoint) == "" {
			continue
		}
		devID := dev.ID
		go func(sub webpush.Subscription) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			res, err := sender.Send(ctx, key, sub, payload, opts)
			if err == nil {
				s.log.Info("push.sent", "device", devID, "item", q.ID, "kind", eventKind, "status", res.StatusCode)
				return
			}
			if res.Gone {
				pruneCtx, pruneCancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = s.store.UpdateDevicePushSub(pruneCtx, devID, "")
				pruneCancel()
				s.log.Warn("push.pruned", "device", devID, "item", q.ID, "status", res.StatusCode)
				return
			}
			s.log.Warn("push.failed", "device", devID, "item", q.ID, "status", res.StatusCode, "error", err.Error())
		}(sub)
	}
}
