package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
	"github.com/crewbell/crewbell/internal/version"
	"github.com/crewbell/crewbell/internal/webauthn"
	"github.com/crewbell/crewbell/internal/webpush"
)

type clientEvent struct {
	Seq     int64  `json:"seq"`
	ID      string `json:"id"`
	Event   string `json:"event"` // message | update | inbox
	Ts      int64  `json:"ts"`
	Payload any    `json:"payload"`
}

type clientSub struct {
	ch       chan clientEvent
	deviceID string
	isOwner  bool
	caps     map[string]bool
}

func (sub *clientSub) allows(eventType string) bool {
	if sub.isOwner || sub.caps["full_owner"] {
		return true
	}
	switch eventType {
	case "inbox", "message":
		return sub.caps["inbox:read"]
	case "update":
		return sub.caps["agents:read"] || sub.caps["tasks:read"]
	default:
		return sub.caps["inbox:read"]
	}
}

type clientEventBus struct {
	mu      sync.Mutex
	seq     atomic.Int64
	subs    map[chan clientEvent]*clientSub
	history []clientEvent // bounded ring of recent events for Last-Event-ID replay
}

const maxClientEventHistory = 256

func newClientEventBus() *clientEventBus {
	return &clientEventBus{subs: make(map[chan clientEvent]*clientSub)}
}

func (b *clientEventBus) ReplayAfter(lastSeq int64, dev store.Device, isOwner bool) []clientEvent {
	if lastSeq <= 0 {
		return nil
	}
	caps := make(map[string]bool, len(dev.Capabilities))
	for _, c := range dev.Capabilities {
		caps[c] = true
	}
	sub := &clientSub{deviceID: dev.ID, isOwner: isOwner, caps: caps}
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []clientEvent
	for _, ev := range b.history {
		if ev.Seq > lastSeq && sub.allows(ev.Event) {
			out = append(out, ev)
		}
	}
	return out
}

func (b *clientEventBus) Subscribe(dev store.Device, isOwner bool) chan clientEvent {
	ch := make(chan clientEvent, 32)
	caps := make(map[string]bool, len(dev.Capabilities))
	for _, c := range dev.Capabilities {
		caps[c] = true
	}
	b.mu.Lock()
	b.subs[ch] = &clientSub{ch: ch, deviceID: dev.ID, isOwner: isOwner, caps: caps}
	b.mu.Unlock()
	return ch
}

func (b *clientEventBus) Unsubscribe(ch chan clientEvent) {
	b.mu.Lock()
	if _, ok := b.subs[ch]; ok {
		delete(b.subs, ch)
		close(ch)
	}
	b.mu.Unlock()
}

func (b *clientEventBus) DisconnectDevice(deviceID string) {
	b.mu.Lock()
	for ch, sub := range b.subs {
		if sub.deviceID == deviceID {
			delete(b.subs, ch)
			close(ch)
		}
	}
	b.mu.Unlock()
}

// Publish fans out an event with a monotonic seq ID to matching subscribers.
// If a subscriber's buffer is full, its stream is closed so the client reconnects and resyncs
// instead of silently missing events.
func (b *clientEventBus) Publish(eventType, itemID string, payload any) {
	if b == nil {
		return
	}
	seq := b.seq.Add(1)
	id := itemID
	if id == "" {
		id = fmt.Sprintf("ev%d", seq)
	}
	ev := clientEvent{Seq: seq, ID: id, Event: eventType, Ts: time.Now().Unix(), Payload: payload}
	b.mu.Lock()
	b.history = append(b.history, ev)
	if len(b.history) > maxClientEventHistory {
		b.history = b.history[len(b.history)-maxClientEventHistory:]
	}
	for ch, sub := range b.subs {
		if !sub.allows(eventType) {
			continue
		}
		select {
		case ch <- ev:
		default:
			// Slow consumer: close stream to force clean reconnect & resync.
			delete(b.subs, ch)
			close(ch)
		}
	}
	b.mu.Unlock()
}

type pairCodeEntry struct {
	Capabilities []string
	ExpiresAt    time.Time
}

var defaultClientCapabilities = []string{
	"inbox:read", "agents:read", "tasks:read", "cost:read",
	"inbox:resolve", "messages:send",
}

func hashClientToken(tok string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(tok)))
	return hex.EncodeToString(sum[:])
}

func (s *Server) routesClient() {
	// Owner device management
	s.mux.HandleFunc("POST /v1/devices/pair-code", s.handleMintPairCode)
	s.mux.HandleFunc("GET /v1/devices", s.handleListDevices)
	s.mux.HandleFunc("PATCH /v1/devices/{id}", s.handlePatchDevice)
	s.mux.HandleFunc("POST /v1/devices/{id}/revoke", s.handleRevokeDevice)
	s.mux.HandleFunc("GET /v1/pair", s.handlePairUnsupported)
	s.mux.HandleFunc("POST /v1/pair", s.handlePairUnsupported)

	// Client auth & identity (/v1/client/*)
	s.mux.HandleFunc("POST /v1/client/register", s.handleClientRegister)
	s.mux.HandleFunc("POST /v1/client/refresh", s.handleClientRefresh)
	s.mux.HandleFunc("GET /v1/client/me", s.handleClientMe)

	// Single SSE stream (event types: message, update, inbox)
	s.mux.HandleFunc("GET /v1/client/events", s.handleClientEvents)

	// Inbox, messages, agents, tasks
	s.mux.HandleFunc("GET /v1/client/inbox", s.handleClientInbox)
	s.mux.HandleFunc("POST /v1/client/inbox/{id}/resolve", s.handleClientResolveInbox)
	s.mux.HandleFunc("GET /v1/client/agents", s.handleClientAgents)
	s.mux.HandleFunc("GET /v1/client/tasks", s.handleClientTasks)
	s.mux.HandleFunc("GET /v1/client/messages", s.handleClientMessages)
	s.mux.HandleFunc("POST /v1/client/messages", s.handleClientSendMessage)

	// Sessions & permission prompts (peerlink-app-api.md step 2)
	s.mux.HandleFunc("GET /v1/client/sessions", s.handleClientSessions)
	s.mux.HandleFunc("GET /v1/client/sessions/{id}/transcript", s.handleClientTranscript)
	s.mux.HandleFunc("GET /v1/client/prompts", s.handleClientPrompts)
	s.mux.HandleFunc("POST /v1/client/prompts/{id}/answer", s.handleClientAnswerPrompt)

	// Terminal & windowed drive step-up
	s.mux.HandleFunc("POST /v1/client/drive/unlock", s.handleClientDriveUnlock)
	s.mux.HandleFunc("GET /v1/client/agents/{id}/terminal", s.handleClientTerminalRead)
	s.mux.HandleFunc("POST /v1/client/agents/{id}/terminal/input", s.handleClientTerminalInput)
	s.mux.HandleFunc("POST /v1/client/agents/{id}/terminal/keys", s.handleClientTerminalKeys)

	// Web Push subscription registration (stored now; VAPID dispatch activates in Phase B)
	s.mux.HandleFunc("POST /v1/client/push/subscribe", s.handleClientPushSubscribe)
}

// requireClient authenticates a paired client bearer token (or local owner auth) and checks capability.
// Per N5, proxied requests carrying proxy headers can never authenticate as owner.
func (s *Server) requireClient(w http.ResponseWriter, r *http.Request, cap string) (store.Device, bool, bool) {
	if !hasProxyHeaders(r) && s.auth.IsOwner(r) {
		return store.Device{ID: "owner", Name: "owner", Capabilities: []string{"full_owner"}}, true, true
	}
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(authz, "Bearer ") {
		writeErr(w, http.StatusUnauthorized, "client bearer token required")
		return store.Device{}, false, false
	}
	rawTok := strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
	dev, err := s.store.GetDeviceByTokenHash(hashClientToken(rawTok))
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid or revoked client token")
		return store.Device{}, false, false
	}
	if cap != "" && !dev.HasCapability(cap) {
		writeErr(w, http.StatusForbidden, "missing capability: "+cap)
		return store.Device{}, false, false
	}
	return dev, false, true
}

func (s *Server) handleMintPairCode(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		Capabilities []string `json:"capabilities"`
		Host         string   `json:"host"`
	}
	_ = readJSON(r, &body)
	caps, err := validatePairCapabilities(body.Capabilities)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	code := strings.ToUpper(randomHex(4))
	exp := time.Now().Add(10 * time.Minute)
	s.pairMu.Lock()
	if s.pairCodes == nil {
		s.pairCodes = make(map[string]pairCodeEntry)
	}
	s.pairCodes[code] = pairCodeEntry{Capabilities: caps, ExpiresAt: exp}
	s.pairMu.Unlock()
	pairURL, isLoopback, candidates := resolvePairURL(r.Host, body.Host, s.configuredPairBaseURL(), code)
	writeJSON(w, http.StatusOK, map[string]any{
		"code":            code,
		"pair_url":        pairURL,
		"capabilities":    caps,
		"expires_at":      exp.Unix(),
		"is_loopback":     isLoopback,
		"reachable_hosts": nonNil(candidates),
	})
}

func (s *Server) handleListDevices(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	devs, err := s.store.ListDevices()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var candidates []string
	if cfg := normalizePairBase(s.configuredPairBaseURL(), hostPortOf(r.Host)); cfg != "" {
		candidates = []string{cfg}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"devices":         nonNil(devs),
		"reachable_hosts": nonNil(candidates),
	})
}

func (s *Server) handlePatchDevice(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	id := r.PathValue("id")
	wantsDrive := false
	for _, c := range body.Capabilities {
		lc := strings.ToLower(strings.TrimSpace(c))
		if lc == "drive" || lc == "full_owner" {
			wantsDrive = true
			break
		}
	}
	if wantsDrive {
		cur, err := s.store.GetDevice(id)
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "device not found")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		cred, hasCred := parseDeviceCredential(cur)
		if !hasCred || !cred.Approved {
			writeErr(w, http.StatusBadRequest, "cannot grant drive/full_owner until device has an owner-approved WebAuthn passkey")
			return
		}
	}
	dev, err := s.store.UpdateDeviceCapabilities(r.Context(), id, body.Capabilities)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("device.capabilities", "device", dev.ID, "name", dev.Name, "caps", strings.Join(dev.Capabilities, ","))
	writeJSON(w, http.StatusOK, dev)
}

func (s *Server) handlePairUnsupported(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusBadRequest, "use a pair link from Devices › Pair a phone")
}

func (s *Server) handleRevokeDevice(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	devName := ""
	if dev, err := s.store.GetDevice(id); err == nil {
		devName = dev.Name
	}
	if err := s.store.RevokeDevice(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.clientBus.DisconnectDevice(id)
	authMethod := "owner_session"
	if s.auth.IsHubKey(r) {
		authMethod = "hub_key"
	}
	ua := strings.TrimSpace(r.UserAgent())
	if runes := []rune(ua); len(runes) > 120 {
		ua = string(runes[:120])
	}
	kv := []any{"device", id, "name", devName, "auth", authMethod, "remote", r.RemoteAddr, "ua", ua}
	if claim := strings.TrimSpace(r.Header.Get("X-Crewbell-Actor")); claim != "" && claim != authMethod {
		kv = append(kv, "actor_claim", claim)
	}
	s.log.Info("device.revoke", kv...)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "device_id": id, "revoked": true})
}

func (s *Server) handleClientRegister(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code         string   `json:"code"`
		Name         string   `json:"name"`
		PublicKey    string   `json:"public_key"`
		Capabilities []string `json:"capabilities"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var caps []string
	if s.auth.IsOwner(r) && strings.TrimSpace(body.Code) == "" {
		caps = body.Capabilities
		if len(caps) == 0 {
			caps = append([]string(nil), defaultClientCapabilities...)
		}
	} else {
		code := strings.ToUpper(strings.TrimSpace(body.Code))
		if code == "" {
			writeErr(w, http.StatusBadRequest, "use a pair link from Devices › Pair a phone")
			return
		}
		s.pairMu.Lock()
		entry, ok := s.pairCodes[code]
		if ok {
			delete(s.pairCodes, code)
		}
		s.pairMu.Unlock()
		if !ok || time.Now().After(entry.ExpiresAt) {
			writeErr(w, http.StatusUnauthorized, "invalid or expired pairing code")
			return
		}
		caps = entry.Capabilities
	}
	tok := "cbdev_" + randomHex(24)
	dev, err := s.store.CreateDevice(r.Context(), store.Device{
		Name:         strings.TrimSpace(body.Name),
		PublicKey:    strings.TrimSpace(body.PublicKey),
		TokenHash:    hashClientToken(tok),
		Capabilities: caps,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("device.register", "device", dev.ID, "name", dev.Name)
	writeJSON(w, http.StatusCreated, map[string]any{
		"device_id":    dev.ID,
		"name":         dev.Name,
		"token":        tok,
		"capabilities": dev.Capabilities,
		"hub_id":       s.hubID(),
		"hub_version":  version.Version,
	})
}

func (s *Server) handleClientRefresh(w http.ResponseWriter, r *http.Request) {
	dev, isOwner, ok := s.requireClient(w, r, "")
	if !ok {
		return
	}
	if isOwner {
		writeErr(w, http.StatusBadRequest, "refresh requires a paired client bearer token")
		return
	}
	newTok := "cbdev_" + randomHex(24)
	if err := s.store.UpdateDeviceToken(r.Context(), dev.ID, hashClientToken(newTok)); err != nil {
		writeErr(w, http.StatusUnauthorized, "device revoked or not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"device_id":    dev.ID,
		"token":        newTok,
		"capabilities": dev.Capabilities,
	})
}

func (s *Server) handleClientMe(w http.ResponseWriter, r *http.Request) {
	dev, isOwner, ok := s.requireClient(w, r, "")
	if !ok {
		return
	}
	now := time.Now().Unix()
	writeJSON(w, http.StatusOK, map[string]any{
		"device_id":            dev.ID,
		"name":                 dev.Name,
		"is_owner":             isOwner,
		"capabilities":         dev.Capabilities,
		"has_push_sub":         dev.HasPushSub,
		"drive_unlocked":       isOwner || (dev.DriveUnlockedUntil > now),
		"drive_unlocked_until": dev.DriveUnlockedUntil,
		"hub_id":               s.hubID(),
		"hub_version":          version.Version,
		"protocol":             version.ProtocolVersion,
	})
}

func (s *Server) handleClientEvents(w http.ResponseWriter, r *http.Request) {
	dev, isOwner, ok := s.requireClient(w, r, "inbox:read")
	if !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := s.clientBus.Subscribe(dev, isOwner)
	defer s.clientBus.Unsubscribe(ch)

	ready, _ := json.Marshal(map[string]any{"device_id": dev.ID, "hub_version": version.Version, "ts": time.Now().Unix()})
	fmt.Fprintf(w, "event: ready\ndata: %s\n\n", ready)
	flusher.Flush()

	// Replay any missed buffered events when client reconnects with Last-Event-ID.
	lastIDRaw := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if lastIDRaw == "" {
		lastIDRaw = strings.TrimSpace(r.URL.Query().Get("last_event_id"))
	}
	if lastSeq, err := strconv.ParseInt(lastIDRaw, 10, 64); err == nil && lastSeq > 0 {
		for _, ev := range s.clientBus.ReplayAfter(lastSeq, dev, isOwner) {
			b, _ := json.Marshal(ev)
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Event, b)
		}
		flusher.Flush()
	}

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		case ev, open := <-ch:
			if !open {
				return
			}
			b, _ := json.Marshal(ev)
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Event, b)
			flusher.Flush()
		}
	}
}

func formatClientInboxItem(it store.InboxItem) map[string]any {
	now := time.Now().Unix()
	var defaultAfter int64
	if it.DefaultAt > now {
		defaultAfter = it.DefaultAt - now
	}
	out := map[string]any{
		"id":            it.ID,
		"kind":          it.Kind,
		"agent_id":      it.AgentID,
		"space":         it.Space,
		"ref_id":        it.RefID,
		"title":         it.Title,
		"body":          it.Body,
		"options":       nonNil(it.Options),
		"default":       it.DefaultValue,
		"default_at":    it.DefaultAt,
		"default_after": defaultAfter,
		"status":        it.Status,
		"resolution":    it.Resolution,
		"created_at":    it.CreatedAt,
		"resolved_at":   it.ResolvedAt,
	}
	if meta, ok := parsePeerlinkMirrorMeta(it.PayloadJSON); ok {
		out["via_peerlink"] = true
		if meta.PeerlinkWho != "" {
			out["agent_name"] = meta.PeerlinkWho
		}
	}
	return out
}

func isOwnerOnlyInboxKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "push_key_approval", "webauthn_approval":
		return true
	default:
		return false
	}
}

func (s *Server) handleClientInbox(w http.ResponseWriter, r *http.Request) {
	_, isOwner, ok := s.requireClient(w, r, "inbox:read")
	if !ok {
		return
	}
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "open"
	}
	if status == "all" {
		status = ""
	}
	items, err := s.store.ListInbox(status)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		if !isOwner && isOwnerOnlyInboxKind(it.Kind) {
			continue
		}
		out = append(out, formatClientInboxItem(it))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

func (s *Server) handleClientResolveInbox(w http.ResponseWriter, r *http.Request) {
	_, isOwner, ok := s.requireClient(w, r, "inbox:resolve")
	if !ok {
		return
	}
	var body struct {
		Resolution string `json:"resolution"`
		Note       string `json:"note"`
		Typed      bool   `json:"typed"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "resolution is required")
		return
	}
	rawRes := strings.TrimSpace(body.Resolution)
	rawNote := strings.TrimSpace(body.Note)
	resText := rawRes
	if rawNote != "" {
		if resText == "" {
			resText = rawNote
		} else {
			resText = resText + "\n\nNote: " + rawNote
		}
	}
	if resText == "" {
		writeErr(w, http.StatusBadRequest, "resolution is required")
		return
	}
	body.Resolution = resText
	id := r.PathValue("id")
	existing, existErr := s.store.GetInboxItem(id)
	if existErr == nil && isBlockedAlertRef(existing.RefID) && isBlockedCardDisallowedResolution(rawRes) {
		writeErr(w, http.StatusConflict, "Answer this in the terminal; this card cannot approve or deny the command.")
		return
	}
	if existErr == nil && !isOwner && isOwnerOnlyInboxKind(existing.Kind) {
		writeErr(w, http.StatusForbidden, "owner-only approval item cannot be resolved by a remote client")
		return
	}
	mirrored := false
	sentTo := ""
	var mirrorFallbackMeta *peerlinkMirrorMeta
	if existErr == nil && existing.Status == "open" {
		if meta, isMir := parsePeerlinkMirrorMeta(existing.PayloadJSON); isMir {
			if s.peerlinkMirrorEnabled() {
				if handled, fwSentTo, fwErr := s.forwardMirroredResolution(r.Context(), existing, body.Resolution); handled {
					if fwErr != nil {
						writeErr(w, http.StatusBadGateway, fwErr.Error())
						return
					}
					sentTo = fwSentTo
				}
				mirrored = true
			} else {
				mirrored = true
				mCopy := meta
				mirrorFallbackMeta = &mCopy
			}
		}
	}
	var replyMsg *delivery.Message
	var replyTarget *inboxReplyTarget
	sentNote := ""
	if existErr == nil && existing.Status == "open" && (!mirrored || mirrorFallbackMeta != nil) &&
		shouldDeliverInboxReply(existing, rawRes, rawNote, body.Typed, mirrorFallbackMeta != nil) {
		t, tErr := s.resolveInboxReplyTarget(existing, mirrorFallbackMeta)
		if tErr != nil {
			if isButtonWithNoteOnAgentlessCard(existing, rawRes, rawNote, mirrorFallbackMeta != nil) {
				sentNote = "Saved note on card (no active agent or space lead to notify)"
			} else {
				writeErr(w, http.StatusUnprocessableEntity, tErr.Error())
				return
			}
		} else {
			replyTarget = &t
			m := buildInboxReplyMessage(existing, body.Resolution, t)
			replyMsg = &m
		}
	}
	item, _, err := s.broker.ResolveInboxAndSend(r.Context(), id, strings.TrimSpace(body.Resolution), replyMsg, false)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "inbox item not found")
		return
	}
	if errors.Is(err, store.ErrAlreadyResolved) {
		if existErr == nil && strings.EqualFold(strings.TrimSpace(existing.Resolution), strings.TrimSpace(body.Resolution)) {
			writeJSON(w, http.StatusOK, map[string]any{"item": formatClientInboxItem(existing), "idempotent": true})
			return
		}
		payload := map[string]any{
			"error":          "inbox item already resolved",
			"already_closed": true,
		}
		if existErr == nil {
			payload["item"] = formatClientInboxItem(existing)
			payload["status"] = existing.Status
			payload["resolution"] = existing.Resolution
		}
		writeJSON(w, http.StatusConflict, payload)
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if replyTarget != nil {
		sentTo, sentNote = inboxReplyDisplayTarget(*replyTarget)
	}
	s.log.Info("inbox.resolve", "item", item.ID, "kind", item.Kind, "resolution", item.Resolution, "via", "client")
	resp := map[string]any{"item": formatClientInboxItem(item)}
	if sentTo != "" {
		resp["sent_to"] = sentTo
	}
	if sentNote != "" {
		resp["sent_note"] = sentNote
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleClientAgents(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireClient(w, r, "agents:read"); !ok {
		return
	}
	list, err := s.store.ListAgents(r.URL.Query().Get("space"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range list {
		if list[i].AvatarHash != "" {
			list[i].AvatarURL = store.ClientAvatarURL(list[i].ID, list[i].AvatarHash)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": nonNil(list)})
}

func (s *Server) handleClientTasks(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireClient(w, r, "tasks:read"); !ok {
		return
	}
	list, err := s.store.ListTasks(r.URL.Query().Get("space"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": nonNil(list)})
}

// handleClientMessages serves the inbox message feed (requires inbox:read; intentionally
// returns full message text matching Inbox cards, unlike /v1/client/sessions/{id}/transcript).
func (s *Server) handleClientMessages(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireClient(w, r, "inbox:read"); !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	msgs, err := s.store.ListRecentMessages(r.URL.Query().Get("agent"), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": nonNil(msgs)})
}

func (s *Server) handleClientSendMessage(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireClient(w, r, "messages:send"); !ok {
		return
	}
	var body struct {
		To      string `json:"to"`
		Text    string `json:"text"`
		ReplyTo string `json:"reply_to"`
	}
	if err := readJSON(r, &body); err != nil || strings.TrimSpace(body.To) == "" || strings.TrimSpace(body.Text) == "" {
		writeErr(w, http.StatusBadRequest, "to and text are required")
		return
	}
	toRef := strings.TrimSpace(body.To)
	toKind := "agent"
	if strings.HasPrefix(toRef, "space:") {
		toKind = "space"
		toRef = strings.TrimSpace(strings.TrimPrefix(toRef, "space:"))
	}
	res, err := s.broker.Send(r.Context(), delivery.Message{
		FromAgentID: "",
		FromName:    "user",
		ToKind:      toKind,
		ToRef:       toRef,
		Text:        strings.TrimSpace(body.Text),
		ReplyTo:     strings.TrimSpace(body.ReplyTo),
		Kind:        "message",
		Wake:        true,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleClientSessions(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireClient(w, r, "agents:read"); !ok {
		return
	}
	agents, err := s.store.ListAgents(r.URL.Query().Get("space"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	sessions := make([]map[string]any, 0, len(agents))
	for _, a := range agents {
		sessions = append(sessions, map[string]any{
			"id":                   a.ID,
			"agent_id":             a.ID,
			"name":                 a.CanonicalName,
			"space":                a.Space,
			"cli_kind":             a.CLIKind,
			"status":               a.Status,
			"busy":                 a.Busy,
			"terminal_ref":         a.TerminalRef,
			"last_conversation_id": a.LastConversationID,
			"model":                a.Model,
			"effort":               a.Effort,
			"permission_mode":      a.PermissionMode,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (s *Server) handleClientTranscript(w http.ResponseWriter, r *http.Request) {
	dev, isOwner, ok := s.requireClient(w, r, "agents:read")
	if !ok {
		return
	}
	id := r.PathValue("id")
	msgs, err := s.store.ListRecentMessages(id, 50)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range msgs {
		msgs[i].Text = redactScreenSecrets(msgs[i].Text)
	}
	rawScreen := ""
	termStatus := ""
	if ref := s.getTerminal(id); ref != "" {
		if ctrl, ok := s.launcher.(launcher.Controller); ok {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			rawScreen, _ = ctrl.Read(ctx, ref)
			if info, iErr := ctrl.Inspect(ctx, ref); iErr == nil {
				termStatus = info.Status
			}
			cancel()
		}
	}
	deviceID := dev.ID
	canAnswer := dev.HasCapability("questions:answer")
	if isOwner {
		deviceID = "owner"
		canAnswer = true
	}
	qView := s.buildClientQuestionView(id, deviceID, canAnswer, termStatus, rawScreen)
	screen := redactScreenSecrets(rawScreen)
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id":      id,
		"messages":        nonNil(msgs),
		"screen":          screen,
		"terminal_status": termStatus,
		"question":        qView,
	})
}

func (s *Server) handleClientPrompts(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireClient(w, r, "inbox:read"); !ok {
		return
	}
	items, err := s.store.ListInbox("open")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	prompts := make([]map[string]any, 0)
	for _, it := range items {
		if it.Kind == "permission" || it.Kind == "question" || it.Kind == "spawn" {
			prompts = append(prompts, formatClientInboxItem(it))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"prompts": prompts})
}

func (s *Server) handleClientAnswerPrompt(w http.ResponseWriter, r *http.Request) {
	_, isOwner, ok := s.requireClient(w, r, "inbox:resolve")
	if !ok {
		return
	}
	var body struct {
		Resolution string `json:"resolution"`
		Allow      *bool  `json:"allow"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res := strings.TrimSpace(body.Resolution)
	if res == "" && body.Allow != nil {
		if *body.Allow {
			res = "allow"
		} else {
			res = "deny"
		}
	}
	if res == "" {
		writeErr(w, http.StatusBadRequest, "resolution or allow is required")
		return
	}
	id := r.PathValue("id")
	if existing, err := s.store.GetInboxItem(id); err == nil && !isOwner && isOwnerOnlyInboxKind(existing.Kind) {
		writeErr(w, http.StatusForbidden, "owner-only approval item cannot be resolved by a remote client")
		return
	}
	item, err := s.store.ResolveInboxItem(r.Context(), id, res)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "prompt not found")
		return
	}
	if errors.Is(err, store.ErrAlreadyResolved) {
		writeErr(w, http.StatusConflict, "prompt already resolved")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"prompt": formatClientInboxItem(item)})
}

// handleClientDriveUnlock opens a sliding drive window (30-60m, default 45m)
// after verifying a WebAuthn assertion against the device's registered credential.
func (s *Server) handleClientDriveUnlock(w http.ResponseWriter, r *http.Request) {
	dev, isOwner, ok := s.requireClient(w, r, "drive")
	if !ok {
		return
	}
	var body struct {
		Minutes           int                 `json:"minutes"`
		WebAuthnAssertion *webauthn.Assertion `json:"webauthn_assertion,omitempty"`
	}
	_ = readJSON(r, &body)
	if !isOwner {
		cred, hasCred := parseDeviceCredential(dev)
		if !hasCred || !cred.Approved {
			writeErr(w, http.StatusForbidden, "owner-approved WebAuthn passkey required before drive unlock")
			return
		}
		if body.WebAuthnAssertion == nil {
			writeErr(w, http.StatusForbidden, "webauthn_assertion required (request POST /v1/client/drive/challenge first)")
			return
		}
		rpID, origins := s.webAuthnRPAndOrigins()
		if rpID == "" {
			writeErr(w, http.StatusServiceUnavailable, "WebAuthn not configured (set webauthn_rp_id and webauthn_origin)")
			return
		}
		chVal, err := webauthn.ExtractClientDataChallenge(body.WebAuthnAssertion.ClientDataJSON)
		if err != nil {
			writeErr(w, http.StatusForbidden, "invalid clientDataJSON: "+err.Error())
			return
		}
		entry, ok := s.consumeChallengeByValue(dev.ID, "drive", chVal)
		if !ok {
			writeErr(w, http.StatusForbidden, "missing or expired drive challenge (call POST /v1/client/drive/challenge)")
			return
		}
		if entry.RPID != "" {
			rpID = entry.RPID
		}
		newCount, err := webauthn.VerifyAssertion(cred, *body.WebAuthnAssertion, chVal, rpID, origins)
		if err != nil {
			s.log.Warn("device.drive_unlock_denied", "device", dev.ID, "error", err.Error())
			writeErr(w, http.StatusForbidden, "WebAuthn verification failed: "+err.Error())
			return
		}
		if newCount > cred.SignCount {
			cred.SignCount = newCount
			if raw, err := json.Marshal(cred); err == nil {
				_ = s.store.UpdateDevicePublicKey(r.Context(), dev.ID, string(raw))
			}
		}
	}
	mins := body.Minutes
	if mins < 30 || mins > 60 {
		mins = 45
	}
	until := time.Now().Add(time.Duration(mins) * time.Minute).Unix()
	if !isOwner {
		if err := s.store.UpdateDeviceDriveUnlock(r.Context(), dev.ID, until); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.log.Info("device.drive_unlock", "device", dev.ID, "minutes", mins)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "drive_unlocked_until": until})
}

func (s *Server) requireDriveUnlocked(w http.ResponseWriter, r *http.Request) (store.Device, bool) {
	dev, isOwner, ok := s.requireClient(w, r, "drive")
	if !ok {
		return store.Device{}, false
	}
	if !isOwner && dev.DriveUnlockedUntil <= time.Now().Unix() {
		writeErr(w, http.StatusForbidden, "drive step-up unlock required (POST /v1/client/drive/unlock)")
		return store.Device{}, false
	}
	return dev, true
}

func (s *Server) handleClientTerminalRead(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireClient(w, r, "agents:read"); !ok {
		return
	}
	id := r.PathValue("id")
	ref := s.getTerminal(id)
	if ref == "" {
		writeErr(w, http.StatusNotFound, "agent has no live terminal")
		return
	}
	ctrl, ok := s.launcher.(launcher.Controller)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "launcher backend does not support terminal read")
		return
	}
	screen, err := ctrl.Read(r.Context(), ref)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	screen = redactScreenSecrets(screen)
	info, _ := ctrl.Inspect(r.Context(), ref)
	writeJSON(w, http.StatusOK, map[string]any{
		"agent_id": id, "terminal": ref, "screen": screen, "state": info.State, "status": info.Status, "turn": info.Turn,
	})
}

func (s *Server) handleClientTerminalInput(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDriveUnlocked(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	ref := s.getTerminal(id)
	if ref == "" {
		writeErr(w, http.StatusNotFound, "agent has no live terminal")
		return
	}
	waker, ok := s.launcher.(launcher.Waker)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "launcher backend does not support terminal input")
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := readJSON(r, &body); err != nil || strings.TrimSpace(body.Text) == "" {
		writeErr(w, http.StatusBadRequest, "text is required")
		return
	}
	s.log.Info("client.terminal.input", "device", dev.ID, "agent", id, "terminal", ref, "bytes", len(body.Text))
	if err := waker.Send(r.Context(), ref, body.Text); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_id": id})
}

func (s *Server) handleClientTerminalKeys(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDriveUnlocked(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	ref := s.getTerminal(id)
	if ref == "" {
		writeErr(w, http.StatusNotFound, "agent has no live terminal")
		return
	}
	ctrl, ok := s.launcher.(launcher.Controller)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "launcher backend does not support terminal keys")
		return
	}
	var body struct {
		Keys []string `json:"keys"`
	}
	if err := readJSON(r, &body); err != nil || len(body.Keys) == 0 {
		writeErr(w, http.StatusBadRequest, "keys array is required")
		return
	}
	s.log.Info("client.terminal.keys", "device", dev.ID, "agent", id, "terminal", ref, "keys", strings.Join(body.Keys, ","))
	if err := ctrl.Keys(r.Context(), ref, body.Keys...); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_id": id})
}

func (s *Server) handleClientPushSubscribe(w http.ResponseWriter, r *http.Request) {
	dev, isOwner, ok := s.requireClient(w, r, "inbox:read")
	if !ok {
		return
	}
	var sub webpush.Subscription
	if err := readJSON(r, &sub); err != nil || strings.TrimSpace(sub.Endpoint) == "" {
		writeErr(w, http.StatusBadRequest, "push subscription with endpoint and keys required")
		return
	}
	if !s.getPushSender().SkipEndpointCheck {
		if err := webpush.ValidateEndpoint(sub.Endpoint); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	b, _ := json.Marshal(sub)
	if !isOwner {
		if err := s.store.UpdateDevicePushSub(r.Context(), dev.ID, string(b)); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.log.Info("device.push_subscribe", "device", dev.ID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "device_id": dev.ID})
}
