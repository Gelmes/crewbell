package delivery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

const (
	BaseRetrySeconds = 45
	MaxRetrySeconds  = 15 * 60
	MaxDeliveryAgeS  = 24 * 3600
)

type Message struct {
	ID           string   `json:"id"`
	Ts           int64    `json:"ts"`
	FromAgentID  string   `json:"from_agent_id"`
	FromName     string   `json:"from_name"`
	ToKind       string   `json:"to_kind"` // agent, user, space
	ToRef        string   `json:"to_ref"`
	Kind         string   `json:"kind"` // message, task, announcement
	Text         string   `json:"text"`
	ExpectsReply bool     `json:"expects_reply"`
	ReplyTo      string   `json:"reply_to,omitempty"`
	TaskID       string   `json:"task_id,omitempty"`
	Options      []string `json:"options,omitempty"`
	Files        []string `json:"files,omitempty"`
	Wake         bool     `json:"wake"`
	DefaultValue string   `json:"default_value,omitempty"`
	DefaultAt    int64    `json:"default_at,omitempty"`
}

// StreamEvent is pushed over an agent's persistent SSE stream.
type StreamEvent struct {
	Type    string   `json:"type"` // message, stream_replaced, fenced, ping
	Message *Message `json:"message,omitempty"`
	Reason  string   `json:"reason,omitempty"`
}

type activeStream struct {
	gen int64
	pid int
	ch  chan StreamEvent
}

// Broker handles durable agent-keyed delivery, idempotent acks, and single-stream push per generation.
type Broker struct {
	store     *store.Store
	log       *events.Logger
	mu        sync.Mutex
	streams   map[string]*activeStream // agent_id -> single active stream
	onDeliver func(agentID string, msg Message)
	onMessage func(msg Message)
}

func NewBroker(st *store.Store, log *events.Logger) *Broker {
	return &Broker{
		store:   st,
		log:     log,
		streams: make(map[string]*activeStream),
	}
}

// OnDeliver registers an optional callback invoked when a wakeable message is queued for an agent.
func (b *Broker) OnDeliver(fn func(agentID string, msg Message)) {
	b.mu.Lock()
	b.onDeliver = fn
	b.mu.Unlock()
}

// OnMessage registers an optional callback invoked whenever any message is persisted by Send.
func (b *Broker) OnMessage(fn func(msg Message)) {
	b.mu.Lock()
	b.onMessage = fn
	b.mu.Unlock()
}

// AttachStream installs one live push stream for (agentID, gen).
// A new stream for the same generation (e.g. plugin hot-reload) cleanly replaces and closes the old one.
func (b *Broker) AttachStream(agentID string, gen int64, pid int) (<-chan StreamEvent, func()) {
	ch := make(chan StreamEvent, 32)
	s := &activeStream{gen: gen, pid: pid, ch: ch}

	b.mu.Lock()
	if prev, ok := b.streams[agentID]; ok {
		reason := "stream_replaced"
		if gen > prev.gen {
			reason = "fenced"
		}
		select {
		case prev.ch <- StreamEvent{Type: reason, Reason: "superseded by newer stream"}:
		default:
		}
		close(prev.ch)
	}
	b.streams[agentID] = s
	b.mu.Unlock()

	detach := func() {
		b.mu.Lock()
		if cur, ok := b.streams[agentID]; ok && cur == s {
			delete(b.streams, agentID)
			close(s.ch)
		}
		b.mu.Unlock()
	}
	return ch, detach
}

// Fence closes any active stream whose generation is older than newGen.
func (b *Broker) Fence(agentID string, newGen int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if prev, ok := b.streams[agentID]; ok && prev.gen < newGen {
		select {
		case prev.ch <- StreamEvent{Type: "fenced", Reason: "generation superseded"}:
		default:
		}
		close(prev.ch)
		delete(b.streams, agentID)
	}
}

// Send persists a message and queues deliveries (keyed by agent_id) or creates an Inbox item for "user".
func (b *Broker) Send(ctx context.Context, msg Message) (Message, error) {
	now := time.Now().Unix()
	if msg.Ts == 0 {
		msg.Ts = now
	}
	if msg.Kind == "" {
		msg.Kind = "message"
	}
	if msg.ToKind == "" {
		if strings.EqualFold(msg.ToRef, "user") {
			msg.ToKind = "user"
		} else {
			msg.ToKind = "agent"
		}
	}
	if msg.ToKind == "user" && msg.DefaultValue != "" {
		if msg.DefaultAt == 0 {
			msg.DefaultAt = msg.Ts + store.MinDefaultDelaySeconds
		} else if msg.DefaultAt-msg.Ts < store.MinDefaultDelaySeconds {
			return Message{}, fmt.Errorf("inbox-safety policy: default delay must be at least 24h")
		}
	}

	var targets []string
	optsRaw, _ := json.Marshal(msg.Options)
	if msg.Files == nil {
		msg.Files = []string{}
	}
	filesRaw, _ := json.Marshal(msg.Files)

	err := b.store.WriteTx(ctx, func(tx *sql.Tx) error {
		id, err := store.NextIDTx(tx, "msg", "m")
		if err != nil {
			return err
		}
		msg.ID = id
		_, err = tx.Exec(`
			INSERT INTO messages(id, ts, from_agent_id, from_name, to_kind, to_ref, kind, text, expects_reply,
				reply_to, task_id, options_json, files_json, wake, default_value, default_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			msg.ID, msg.Ts, msg.FromAgentID, msg.FromName, msg.ToKind, msg.ToRef, msg.Kind, msg.Text,
			boolInt(msg.ExpectsReply), msg.ReplyTo, msg.TaskID, string(optsRaw), string(filesRaw), boolInt(msg.Wake),
			msg.DefaultValue, msg.DefaultAt)
		if err != nil {
			return err
		}
		switch msg.ToKind {
		case "agent":
			targets = []string{msg.ToRef}
		case "space":
			if msg.Kind == "announcement" {
				rows, qErr := tx.Query(`SELECT id FROM agents WHERE retired_at = 0 AND space = ?`, strings.ToLower(msg.ToRef))
				if qErr == nil {
					for rows.Next() {
						var aid string
						if rows.Scan(&aid) == nil && aid != msg.FromAgentID {
							targets = append(targets, aid)
						}
					}
					rows.Close()
				}
			} else {
				var lead string
				_ = tx.QueryRow(`SELECT lead_agent FROM spaces WHERE name = ?`, strings.ToLower(msg.ToRef)).Scan(&lead)
				if lead != "" {
					targets = []string{lead}
				}
			}
		}
		for _, tid := range targets {
			state := "queued"
			if !msg.Wake && msg.Kind == "announcement" {
				state = "holding"
			}
			if _, err := tx.Exec(`INSERT INTO deliveries(msg_id, target_agent_id, state, next_retry_at) VALUES(?, ?, ?, ?)`,
				msg.ID, tid, state, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Message{}, err
	}

	b.mu.Lock()
	msgCB := b.onMessage
	b.mu.Unlock()
	if msgCB != nil {
		msgCB(msg)
	}

	if msg.ToKind == "user" {
		kind := "fyi"
		if msg.Kind == "task" {
			kind = "task"
		} else if msg.ExpectsReply {
			kind = "question"
		}
		space := "default"
		if msg.FromAgentID != "" && msg.FromAgentID != "user" {
			if a, err := b.store.GetAgent(msg.FromAgentID); err == nil && a.Space != "" {
				space = a.Space
			}
		}
		_, _ = b.store.CreateInboxItem(ctx, store.InboxItem{
			Kind:         kind,
			AgentID:      msg.FromAgentID,
			Space:        space,
			RefID:        msg.ID,
			Title:        firstLine(msg.Text, 120),
			Body:         msg.Text,
			Options:      msg.Options,
			DefaultValue: msg.DefaultValue,
			DefaultAt:    msg.DefaultAt,
		})
	}

	for _, tid := range targets {
		b.pushIfLive(tid, msg)
		if msg.Wake {
			b.mu.Lock()
			cb := b.onDeliver
			b.mu.Unlock()
			if cb != nil {
				go cb(tid, msg)
			}
		}
	}
	b.log.Info("msg.send", "id", msg.ID, "from", msg.FromAgentID, "to_kind", msg.ToKind, "to", msg.ToRef)
	return msg, nil
}

// ResolveInboxAndSend atomically resolves an open inbox item and (when msg != nil) inserts
// the reply message and delivery row in the same SQLite transaction. After commit, it
// notifies inbox subscribers, pushes SSE, and (unless deferWake is true) triggers wake.
func (b *Broker) ResolveInboxAndSend(ctx context.Context, inboxID, resolution string, msg *Message, deferWake bool) (store.InboxItem, Message, error) {
	now := time.Now().Unix()
	var resolved store.InboxItem
	var sent Message
	var targetID string
	if msg != nil {
		sent = *msg
		if sent.Ts == 0 {
			sent.Ts = now
		}
		if sent.Kind == "" {
			sent.Kind = "message"
		}
		if sent.ToKind == "" {
			sent.ToKind = "agent"
		}
		if sent.Files == nil {
			sent.Files = []string{}
		}
	}
	optsRaw, _ := json.Marshal(sent.Options)
	filesRaw, _ := json.Marshal(sent.Files)

	err := b.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		resolved, txErr = store.ResolveInboxItemTx(tx, inboxID, resolution)
		if txErr != nil {
			return txErr
		}
		if msg == nil {
			return nil
		}
		id, err := store.NextIDTx(tx, "msg", "m")
		if err != nil {
			return err
		}
		sent.ID = id
		if _, err := tx.Exec(`
			INSERT INTO messages(id, ts, from_agent_id, from_name, to_kind, to_ref, kind, text, expects_reply,
				reply_to, task_id, options_json, files_json, wake, default_value, default_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sent.ID, sent.Ts, sent.FromAgentID, sent.FromName, sent.ToKind, sent.ToRef, sent.Kind, sent.Text,
			boolInt(sent.ExpectsReply), sent.ReplyTo, sent.TaskID, string(optsRaw), string(filesRaw), boolInt(sent.Wake),
			sent.DefaultValue, sent.DefaultAt); err != nil {
			return err
		}
		if sent.ToKind == "agent" && sent.ToRef != "" {
			targetID = sent.ToRef
			if _, err := tx.Exec(`INSERT INTO deliveries(msg_id, target_agent_id, state, next_retry_at) VALUES(?, ?, 'queued', ?)`,
				sent.ID, targetID, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return store.InboxItem{}, Message{}, err
	}

	b.store.NotifyInbox(resolved)
	if msg != nil {
		b.mu.Lock()
		msgCB := b.onMessage
		deliverCB := b.onDeliver
		b.mu.Unlock()
		if msgCB != nil {
			msgCB(sent)
		}
		if targetID != "" {
			b.pushIfLive(targetID, sent)
			if sent.Wake && !deferWake && deliverCB != nil {
				go deliverCB(targetID, sent)
			}
		}
		b.log.Info("msg.send", "id", sent.ID, "from", sent.FromAgentID, "to_kind", sent.ToKind, "to", sent.ToRef)
	}
	return resolved, sent, nil
}

func (b *Broker) pushIfLive(agentID string, msg Message) {
	b.mu.Lock()
	s := b.streams[agentID]
	if s != nil {
		select {
		case s.ch <- StreamEvent{Type: "message", Message: &msg}:
		default:
		}
	}
	b.mu.Unlock()
}

// FormattedHookMessageLen returns the byte length of msg as formatted by
// SessionStart / Stop hooks ("[Crewbell] <from> · cb:<id>\n<text>").
func FormattedHookMessageLen(m Message) int {
	from := m.FromName
	if from == "" {
		from = m.FromAgentID
	}
	return len("[Crewbell] ") + len(from) + len(" · cb:") + len(m.ID) + 1 + len(m.Text)
}

// PullDue returns all messages due for delivery to agentID and advances retry backoff.
func (b *Broker) PullDue(ctx context.Context, agentID string) ([]Message, error) {
	return b.PullDueWithBudget(ctx, agentID, 0)
}

// PullDueWithBudget returns messages due for delivery to agentID up to maxChars of
// formatted hook output (0 means unlimited). Always returns at least one message when
// any are due so a single oversized message cannot stall the queue. Unselected messages
// stay in their current state without advancing retry backoff so the next pull gets them immediately.
func (b *Broker) PullDueWithBudget(ctx context.Context, agentID string, maxChars int) ([]Message, error) {
	now := time.Now().Unix()
	var out []Message
	err := b.store.WriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query(`
			SELECT m.id, m.ts, m.from_agent_id, m.from_name, m.to_kind, m.to_ref, m.kind, m.text,
			       m.expects_reply, m.reply_to, m.task_id, m.options_json, m.wake, d.attempts
			FROM deliveries d JOIN messages m ON m.id = d.msg_id
			WHERE d.target_agent_id = ?
			  AND d.state IN ('queued', 'pushed', 'delivered_transport')
			  AND d.next_retry_at <= ?
			  AND (? - m.ts) < ?
			ORDER BY m.ts ASC`, agentID, now, now, MaxDeliveryAgeS)
		if err != nil {
			return err
		}
		defer rows.Close()
		type item struct {
			msg      Message
			attempts int
		}
		var due []item
		for rows.Next() {
			var m Message
			var optsRaw string
			var exp, wake, attempts int
			if err := rows.Scan(&m.ID, &m.Ts, &m.FromAgentID, &m.FromName, &m.ToKind, &m.ToRef, &m.Kind,
				&m.Text, &exp, &m.ReplyTo, &m.TaskID, &optsRaw, &wake, &attempts); err != nil {
				return err
			}
			m.ExpectsReply, m.Wake = exp != 0, wake != 0
			_ = json.Unmarshal([]byte(optsRaw), &m.Options)
			due = append(due, item{msg: m, attempts: attempts})
		}
		if err := rows.Err(); err != nil {
			return err
		}
		var selected []item
		used := 0
		for _, it := range due {
			msgLen := FormattedHookMessageLen(it.msg)
			sep := 0
			if len(selected) > 0 {
				sep = 2 // "\n\n"
			}
			if maxChars > 0 && len(selected) > 0 && used+sep+msgLen > maxChars {
				break
			}
			used += sep + msgLen
			selected = append(selected, it)
		}
		for _, it := range selected {
			backoff := int64(BaseRetrySeconds << min(it.attempts, 6))
			if backoff > MaxRetrySeconds {
				backoff = MaxRetrySeconds
			}
			if _, err := tx.Exec(`
				UPDATE deliveries SET state='pushed', attempts=attempts+1, pushed_at=?, next_retry_at=?
				WHERE msg_id=? AND target_agent_id=?`, now, now+backoff, it.msg.ID, agentID); err != nil {
				return err
			}
			out = append(out, it.msg)
		}
		return nil
	})
	return out, err
}

// Ack records idempotent delivery confirmation keyed by agentID (survives generation/session switches).
// stage: "transport" -> delivered_transport; "seen_in_turn" -> seen_in_turn (stops retries).
func (b *Broker) Ack(ctx context.Context, agentID string, msgIDs []string, stage string, holding []string) error {
	now := time.Now().Unix()
	if stage == "" {
		stage = "transport"
	}
	return b.store.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, mid := range msgIDs {
			switch stage {
			case "seen_in_turn", "completed":
				_, err := tx.Exec(`
					UPDATE deliveries SET state=?, seen_at=CASE WHEN seen_at=0 THEN ? ELSE seen_at END,
					       acked_at=CASE WHEN acked_at=0 THEN ? ELSE acked_at END
					WHERE msg_id=? AND target_agent_id=?`, stage, now, now, mid, agentID)
				if err != nil {
					return err
				}
			default:
				// Only advance to delivered_transport if not already seen_in_turn / completed.
				_, err := tx.Exec(`
					UPDATE deliveries SET state='delivered_transport', acked_at=CASE WHEN acked_at=0 THEN ? ELSE acked_at END
					WHERE msg_id=? AND target_agent_id=? AND state IN ('queued','pushed','holding','stuck')`,
					now, mid, agentID)
				if err != nil {
					return err
				}
			}
		}
		for _, mid := range holding {
			_, err := tx.Exec(`
				UPDATE deliveries SET state='holding', holding_until=?
				WHERE msg_id=? AND target_agent_id=? AND state IN ('queued','pushed','holding')`,
				now+300, mid, agentID)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// DeliveryState returns the current delivery state for (agentID, msgID), or "" if not found.
func (b *Broker) DeliveryState(agentID, msgID string) (string, error) {
	var state string
	err := b.store.DB().QueryRow(`SELECT state FROM deliveries WHERE target_agent_id = ? AND msg_id = ?`, agentID, msgID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return state, err
}

// ListUnseen returns non-expired deliveries for agentID still in queued,
// pushed, or delivered_transport state without advancing retry backoff. Wakeable
// messages are ordered first (then chronologically) so an FYI never precedes a request.
func (b *Broker) ListUnseen(ctx context.Context, agentID string) ([]Message, error) {
	now := time.Now().Unix()
	rows, err := b.store.DB().QueryContext(ctx, `
		SELECT m.id, m.ts, m.from_agent_id, m.from_name, m.to_kind, m.to_ref, m.kind, m.text,
		       m.expects_reply, m.reply_to, m.task_id, m.options_json, m.wake
		FROM deliveries d JOIN messages m ON m.id = d.msg_id
		WHERE d.target_agent_id = ?
		  AND d.state IN ('queued', 'pushed', 'delivered_transport')
		  AND (? - m.ts) < ?
		ORDER BY m.wake DESC, m.ts ASC`, agentID, now, MaxDeliveryAgeS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var optsRaw string
		var exp, wake int
		if err := rows.Scan(&m.ID, &m.Ts, &m.FromAgentID, &m.FromName, &m.ToKind, &m.ToRef, &m.Kind,
			&m.Text, &exp, &m.ReplyTo, &m.TaskID, &optsRaw, &wake); err != nil {
			return nil, err
		}
		m.ExpectsReply, m.Wake = exp != 0, wake != 0
		_ = json.Unmarshal([]byte(optsRaw), &m.Options)
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListDeliveredTransport returns non-expired deliveries for agentID that
// are currently in delivered_transport state (already injected into session context),
// ordered with wakeable messages first and then chronologically.
func (b *Broker) ListDeliveredTransport(ctx context.Context, agentID string) ([]Message, error) {
	now := time.Now().Unix()
	rows, err := b.store.DB().QueryContext(ctx, `
		SELECT m.id, m.ts, m.from_agent_id, m.from_name, m.to_kind, m.to_ref, m.kind, m.text,
		       m.expects_reply, m.reply_to, m.task_id, m.options_json, m.wake
		FROM deliveries d JOIN messages m ON m.id = d.msg_id
		WHERE d.target_agent_id = ?
		  AND d.state = 'delivered_transport'
		  AND (? - m.ts) < ?
		ORDER BY m.wake DESC, m.ts ASC`, agentID, now, MaxDeliveryAgeS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var optsRaw string
		var exp, wake int
		if err := rows.Scan(&m.ID, &m.Ts, &m.FromAgentID, &m.FromName, &m.ToKind, &m.ToRef, &m.Kind,
			&m.Text, &exp, &m.ReplyTo, &m.TaskID, &optsRaw, &wake); err != nil {
			return nil, err
		}
		m.ExpectsReply, m.Wake = exp != 0, wake != 0
		_ = json.Unmarshal([]byte(optsRaw), &m.Options)
		out = append(out, m)
	}
	return out, rows.Err()
}

// ConfirmTransportSeen promotes any delivered_transport deliveries for agentID to seen_in_turn.
// Called when the agent proves its turn actually ran (e.g. an authenticated MCP call or the next Stop hook),
// preventing duplicate requeues for Stop-block or SessionStart continuations that don't fire UserPromptSubmit.
func (b *Broker) ConfirmTransportSeen(ctx context.Context, agentID string) error {
	if agentID == "" {
		return nil
	}
	now := time.Now().Unix()
	return b.store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			UPDATE deliveries
			SET state = 'seen_in_turn',
			    seen_at = CASE WHEN seen_at = 0 THEN ? ELSE seen_at END,
			    acked_at = CASE WHEN acked_at = 0 THEN ? ELSE acked_at END
			WHERE target_agent_id = ? AND state = 'delivered_transport'`,
			now, now, agentID)
		return err
	})
}

// CloseThreadOptions controls how CloseThreads closes unanswered user Inbox items.
type CloseThreadOptions struct {
	Reason     string `json:"reason"`
	Outcome    string `json:"outcome"`     // "" | "dropped" | "answered_elsewhere" | "replaced"
	ReplacedBy string `json:"replaced_by"` // optional replacement message/inbox id for outcome="replaced"
}

func normalizeCloseOutcome(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, " ", "_")
	s = strings.ReplaceAll(s, "-", "_")
	switch s {
	case "", "dropped":
		return "dropped", nil
	case "answered_elsewhere":
		return "answered_elsewhere", nil
	case "replaced", "replaced_by":
		return "replaced", nil
	default:
		return "", fmt.Errorf("unknown close_thread outcome %q (expected dropped, answered_elsewhere, or replaced)", raw)
	}
}

// CloseThreads closes threads with the default "dropped" outcome.
func (b *Broker) CloseThreads(ctx context.Context, agentID string, msgIDs []string, reason string) ([]string, error) {
	return b.CloseThreadsWithOptions(ctx, agentID, msgIDs, CloseThreadOptions{Reason: reason})
}

// CloseThreadsWithOptions closes threads with per-role authorization:
//   - Owner (agentID == "") or sender cancels all undelivered copies and marks the message handled.
//   - A recipient closes only its own delivery row (leaving other recipients untouched).
//   - Any agent that is neither sender nor recipient is refused.
//
// For unanswered user Inbox items:
//   - outcome "dropped" (default): requires a reason, marks the item dismissed, and posts a one-line FYI notice.
//   - outcome "answered_elsewhere": requires a reason, records the outcome under Answered (resolved), and posts NO FYI card.
//   - outcome "replaced": requires replaced_by or reason, records the outcome under Answered (dismissed), and posts NO FYI card.
func (b *Broker) CloseThreadsWithOptions(ctx context.Context, agentID string, msgIDs []string, opts CloseThreadOptions) ([]string, error) {
	reason := strings.TrimSpace(opts.Reason)
	replacedBy := strings.TrimSpace(opts.ReplacedBy)
	outcome, err := normalizeCloseOutcome(opts.Outcome)
	if err != nil {
		return nil, err
	}
	var closed []string
	var userNotices []string
	var closedInboxItems []store.InboxItem
	err = b.store.WriteTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().Unix()
		closerLabel := "agent"
		if agentID == "" {
			closerLabel = "owner"
		} else {
			var cname string
			if err := tx.QueryRow(`SELECT canonical_name FROM agents WHERE id = ?`, agentID).Scan(&cname); err == nil && strings.TrimSpace(cname) != "" {
				closerLabel = strings.TrimSpace(cname)
			}
		}
		storedReason := reason
		if outcome == "replaced" && replacedBy != "" {
			if storedReason != "" {
				storedReason = fmt.Sprintf("replaced by %s: %s", replacedBy, storedReason)
			} else {
				storedReason = fmt.Sprintf("replaced by %s", replacedBy)
			}
		}
		for _, mid := range msgIDs {
			var fromAgentID, toKind string
			var inboxDone int
			var msgTs, msgRowID int64
			err := tx.QueryRow(`SELECT rowid, ts, from_agent_id, to_kind, inbox_done FROM messages WHERE id = ?`, mid).Scan(&msgRowID, &msgTs, &fromAgentID, &toKind, &inboxDone)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			isOwner := agentID == ""
			isSender := agentID != "" && fromAgentID == agentID
			isRecipient := false
			if agentID != "" {
				var dummy int
				if rErr := tx.QueryRow(`SELECT 1 FROM deliveries WHERE msg_id = ? AND target_agent_id = ?`, mid, agentID).Scan(&dummy); rErr == nil {
					isRecipient = true
				}
			}
			if !isOwner && !isSender && !isRecipient {
				return fmt.Errorf("permission denied: agent %s is neither sender nor recipient of %s", agentID, mid)
			}
			if toKind == "user" && inboxDone == 0 {
				var inboxStatus, closeRes string
				switch outcome {
				case "answered_elsewhere":
					if reason == "" {
						return fmt.Errorf("inbox-safety policy: closing user item %s as answered_elsewhere requires a non-empty reason", mid)
					}
					inboxStatus = "resolved"
					closeRes = fmt.Sprintf("Answered elsewhere (closed by %s): %s", closerLabel, reason)
				case "replaced":
					if replacedBy == "" {
						return fmt.Errorf("inbox-safety policy: closing user item %s as replaced requires replaced_by", mid)
					}
					if replacedBy == mid {
						return fmt.Errorf("inbox-safety policy: user item %s cannot be replaced by itself", mid)
					}
					var repRowID, repTs int64
					var repFrom, repToKind string
					rErr := tx.QueryRow(`SELECT rowid, ts, from_agent_id, to_kind FROM messages WHERE id = ?`, replacedBy).Scan(&repRowID, &repTs, &repFrom, &repToKind)
					if errors.Is(rErr, sql.ErrNoRows) {
						return fmt.Errorf("inbox-safety policy: replacement message %s does not exist", replacedBy)
					}
					if rErr != nil {
						return rErr
					}
					if repToKind != "user" {
						return fmt.Errorf("inbox-safety policy: replacement message %s is not a message to the user", replacedBy)
					}
					if repFrom != fromAgentID {
						return fmt.Errorf("inbox-safety policy: replacement message %s must be from the same agent (%s)", replacedBy, fromAgentID)
					}
					if repTs < msgTs || (repTs == msgTs && repRowID <= msgRowID) {
						return fmt.Errorf("inbox-safety policy: replacement message %s must be newer than %s", replacedBy, mid)
					}
					inboxStatus = "dismissed"
					if reason != "" {
						closeRes = fmt.Sprintf("Replaced by %s (closed by %s): %s", replacedBy, closerLabel, reason)
					} else {
						closeRes = fmt.Sprintf("Replaced by %s (closed by %s)", replacedBy, closerLabel)
					}
				default: // "dropped"
					if reason == "" {
						return fmt.Errorf("inbox-safety policy: closing unanswered user item %s requires a non-empty reason", mid)
					}
					inboxStatus = "dismissed"
					closeRes = fmt.Sprintf("closed by %s: %s", closerLabel, reason)
					userNotices = append(userNotices, mid)
				}
				var inboxIDs []string
				if qRows, qErr := tx.Query(`SELECT id FROM inbox_items WHERE ref_id = ? AND status = 'open'`, mid); qErr == nil {
					for qRows.Next() {
						var iid string
						if qRows.Scan(&iid) == nil && iid != "" {
							inboxIDs = append(inboxIDs, iid)
						}
					}
					_ = qRows.Close()
				}
				for _, inboxID := range inboxIDs {
					_, _ = tx.Exec(`UPDATE inbox_items SET status=?, resolution=?, resolved_at=? WHERE id=? AND status='open'`,
						inboxStatus, closeRes, now, inboxID)
					var it store.InboxItem
					var optsRaw string
					if sErr := tx.QueryRow(`SELECT id, kind, agent_id, space, ref_id, title, body, payload_json, options_json,
						default_value, default_at, status, resolution, created_at, resolved_at FROM inbox_items WHERE id=?`, inboxID).Scan(
						&it.ID, &it.Kind, &it.AgentID, &it.Space, &it.RefID, &it.Title, &it.Body,
						&it.PayloadJSON, &optsRaw, &it.DefaultValue, &it.DefaultAt, &it.Status, &it.Resolution,
						&it.CreatedAt, &it.ResolvedAt); sErr == nil {
						_ = json.Unmarshal([]byte(optsRaw), &it.Options)
						closedInboxItems = append(closedInboxItems, it)
					}
				}
			}
			if isOwner || isSender {
				if _, err := tx.Exec(`UPDATE messages SET handled=1, inbox_done=1, close_reason=? WHERE id=?`, storedReason, mid); err != nil {
					return err
				}
				if _, err := tx.Exec(`
					UPDATE deliveries
					SET state = 'completed',
					    acked_at = CASE WHEN acked_at = 0 THEN ? ELSE acked_at END
					WHERE msg_id = ? AND state NOT IN ('completed', 'dead_letter')`, now, mid); err != nil {
					return err
				}
			} else {
				// Recipient closes only its own delivery row.
				if _, err := tx.Exec(`
					UPDATE deliveries
					SET state = 'completed',
					    seen_at = CASE WHEN seen_at = 0 THEN ? ELSE seen_at END,
					    acked_at = CASE WHEN acked_at = 0 THEN ? ELSE acked_at END
					WHERE msg_id = ? AND target_agent_id = ? AND state NOT IN ('completed', 'dead_letter')`, now, now, mid, agentID); err != nil {
					return err
				}
				var remaining int
				if err := tx.QueryRow(`SELECT COUNT(*) FROM deliveries WHERE msg_id = ? AND state NOT IN ('completed', 'dead_letter')`, mid).Scan(&remaining); err == nil && remaining == 0 {
					if _, err := tx.Exec(`UPDATE messages SET handled=1, inbox_done=1, close_reason=? WHERE id=?`, storedReason, mid); err != nil {
						return err
					}
				}
			}
			closed = append(closed, mid)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, it := range closedInboxItems {
		b.store.NotifyInbox(it)
	}
	if len(userNotices) > 0 {
		space := "default"
		if a, err := b.store.GetAgent(agentID); err == nil && a.Space != "" {
			space = a.Space
		}
		for _, mid := range userNotices {
			_, _ = b.store.CreateInboxItem(ctx, store.InboxItem{
				Kind:    "fyi",
				AgentID: agentID,
				Space:   space,
				RefID:   mid,
				Title:   fmt.Sprintf("Dropped %s: %s", mid, reason),
				Body:    fmt.Sprintf("Agent %s closed unanswered Inbox item %s (%s).", agentID, mid, reason),
			})
		}
	}
	return closed, nil
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func firstLine(s string, max int) string {
	s = strings.TrimSpace(strings.SplitN(s, "\n", 2)[0])
	if len(s) > max {
		return s[:max-1] + "…"
	}
	return s
}
