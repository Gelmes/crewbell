package identity

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/crewbell/crewbell/internal/store"
)

var (
	ErrInvalidToken             = errors.New("invalid launch token")
	ErrGenerationSuperseded     = errors.New("generation superseded")
	ErrTokenBoundToOtherProcess = errors.New("launch token is bound to another process")
	ErrPIDRequired              = errors.New("X-Crewbell-PID (> 0) is required for agent launch tokens")
)

// Launch is one minted launch generation for an agent.
type Launch struct {
	Token        string `json:"token"`
	AgentID      string `json:"agent_id"`
	Generation   int64  `json:"generation"`
	BoundPID     int    `json:"bound_pid"`
	BoundStarted int64  `json:"bound_started"`
	Intent       string `json:"intent"`
	FencedAt     int64  `json:"fenced_at,omitempty"`
	CreatedAt    int64  `json:"created_at"`
}

// Manager enforces two-level fencing: across generations and within one generation by OS process.
type Manager struct {
	store   *store.Store
	onFence func(agentID string, newGen int64)
}

func NewManager(st *store.Store) *Manager {
	return &Manager{store: st}
}

// OnFence registers a callback invoked whenever an agent's generation advances or it retires,
// so the delivery broker can immediately close superseded streams.
func (m *Manager) OnFence(fn func(agentID string, newGen int64)) {
	m.onFence = fn
}

// MintLaunch atomically increments active_generation, fences all older generations, and returns a new token.
func (m *Manager) MintLaunch(ctx context.Context, agentID, intent string) (Launch, error) {
	if intent == "" {
		intent = "launch"
	}
	var out Launch
	now := time.Now().Unix()
	err := m.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var curGen int64
		err := tx.QueryRow(`SELECT active_generation FROM agents WHERE id = ? AND retired_at = 0`, agentID).Scan(&curGen)
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		nextGen := curGen + 1
		tok := fmt.Sprintf("tok_%s_g%d_%s", agentID, nextGen, randHex(12))
		if _, err := tx.Exec(`UPDATE launches SET fenced_at = ? WHERE agent_id = ? AND fenced_at = 0`, now, agentID); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE agents SET active_generation = ?, status = 'online', last_seen_at = ? WHERE id = ?`, nextGen, now, agentID); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO launches(token, agent_id, generation, intent, created_at) VALUES(?, ?, ?, ?, ?)`,
			tok, agentID, nextGen, intent, now); err != nil {
			return err
		}
		// Requeue any un-acked deliveries immediately so the new generation picks them up without waiting on old backoff.
		if _, err := tx.Exec(`UPDATE deliveries SET next_retry_at = ? WHERE target_agent_id = ? AND state IN ('pushed','delivered_transport')`,
			now, agentID); err != nil {
			return err
		}
		out = Launch{Token: tok, AgentID: agentID, Generation: nextGen, Intent: intent, CreatedAt: now}
		return nil
	})
	if err == nil && m.onFence != nil {
		m.onFence(agentID, out.Generation)
	}
	return out, err
}

// RestorePreviousLaunch rolls back an unused MintLaunch (deleting the unused launches row
// so a subsequent MintLaunch never collides on (agent_id, generation)) and un-fences the
// previous generation so a running terminal's token remains valid.
func (m *Manager) RestorePreviousLaunch(ctx context.Context, agentID string, unusedGen int64) error {
	if unusedGen <= 0 {
		return nil
	}
	prevGen := unusedGen - 1
	return m.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var curGen int64
		if err := tx.QueryRow(`SELECT active_generation FROM agents WHERE id = ?`, agentID).Scan(&curGen); err != nil {
			return err
		}
		if curGen != unusedGen {
			return nil
		}
		if _, err := tx.Exec(`DELETE FROM launches WHERE agent_id = ? AND generation >= ?`, agentID, unusedGen); err != nil {
			return err
		}
		if prevGen > 0 {
			if _, err := tx.Exec(`UPDATE launches SET fenced_at = 0 WHERE agent_id = ? AND generation = ?`, agentID, prevGen); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`UPDATE agents SET active_generation = ? WHERE id = ?`, prevGen, agentID)
		return err
	})
}

// Authenticate validates a launch token, enforces generation fencing, and binds the token to its first OS process.
// Note: pid is self-reported (an honesty check against stale copies and child-shell env leaks); the scoped token is the security boundary.
func (m *Manager) Authenticate(ctx context.Context, token string, pid int, procStart int64) (Launch, error) {
	if pid <= 0 {
		return Launch{}, ErrPIDRequired
	}
	var out Launch
	now := time.Now().Unix()
	err := m.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var l Launch
		var activeGen int64
		var retiredAt int64
		err := tx.QueryRow(`
			SELECT l.token, l.agent_id, l.generation, l.bound_pid, l.bound_started, l.intent, l.fenced_at, l.created_at,
			       a.active_generation, a.retired_at
			FROM launches l JOIN agents a ON a.id = l.agent_id
			WHERE l.token = ?`, token).Scan(
			&l.Token, &l.AgentID, &l.Generation, &l.BoundPID, &l.BoundStarted, &l.Intent, &l.FencedAt, &l.CreatedAt,
			&activeGen, &retiredAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInvalidToken
		}
		if err != nil {
			return err
		}
		if retiredAt != 0 || l.FencedAt != 0 || l.Generation < activeGen {
			return fmt.Errorf("%w: superseded by generation %d", ErrGenerationSuperseded, activeGen)
		}
		if l.BoundPID == 0 {
			l.BoundPID = pid
			l.BoundStarted = procStart
			if _, err := tx.Exec(`UPDATE launches SET bound_pid = ?, bound_started = ? WHERE token = ?`, pid, procStart, token); err != nil {
				return err
			}
		} else if l.BoundPID != pid || (procStart > 0 && l.BoundStarted > 0 && l.BoundStarted != procStart) {
			return ErrTokenBoundToOtherProcess
		}
		if _, err := tx.Exec(`UPDATE agents SET last_seen_at = ?, status = 'online' WHERE id = ?`, now, l.AgentID); err != nil {
			return err
		}
		out = l
		return nil
	})
	return out, err
}

// HandleRuntimeContinuation handles runtime-spawned background continuations vs user /fork copies.
// intent == "continue": mints gen+1 on fromAgentID, binds the new process, and immediately fences the old process.
// intent == "copy": creates a separate agent so a /fork never steals the original's identity or mail.
func (m *Manager) HandleRuntimeContinuation(ctx context.Context, fromAgentID, intent, copyName, cwd string, pid int, procStart int64) (Launch, error) {
	if intent == "copy" {
		orig, err := m.store.GetAgent(fromAgentID)
		if err != nil {
			return Launch{}, err
		}
		if copyName == "" {
			copyName = orig.CanonicalName + " (copy)"
		}
		if cwd == "" {
			cwd = orig.Cwd
		}
		a, err := m.store.CreateAgent(ctx, store.Agent{
			CanonicalName: copyName,
			Space:         orig.Space,
			Cwd:           cwd,
			CLIKind:       orig.CLIKind,
		})
		if err != nil {
			return Launch{}, err
		}
		l, err := m.MintLaunch(ctx, a.ID, "copy")
		if err != nil {
			return Launch{}, err
		}
		return m.Authenticate(ctx, l.Token, pid, procStart)
	}
	l, err := m.MintLaunch(ctx, fromAgentID, "continue")
	if err != nil {
		return Launch{}, err
	}
	return m.Authenticate(ctx, l.Token, pid, procStart)
}

// Retire marks an agent retired and immediately fences its active generation (no 30s ghost window).
// FenceAndSleep atomically fences all active launch tokens for an agent and marks it sleeping,
// so late hooks from the dying process cannot authenticate, pull deliveries, or flip status back to 'online'.
func (m *Manager) FenceAndSleep(ctx context.Context, agentID string) error {
	now := time.Now().Unix()
	var fencedGen int64
	err := m.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var curGen int64
		if err := tx.QueryRow(`SELECT active_generation FROM agents WHERE id = ?`, agentID).Scan(&curGen); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return store.ErrNotFound
			}
			return err
		}
		fencedGen = curGen + 1
		if _, err := tx.Exec(`UPDATE launches SET fenced_at = ? WHERE agent_id = ? AND fenced_at = 0`, now, agentID); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE agents SET status = 'sleeping', busy = 0 WHERE id = ?`, agentID)
		return err
	})
	if err == nil && m.onFence != nil {
		m.onFence(agentID, fencedGen)
	}
	return err
}

// Retire permanently retires an agent and fences all its launches.
func (m *Manager) Retire(ctx context.Context, agentID string) error {
	now := time.Now().Unix()
	var fencedGen int64
	err := m.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var curGen int64
		if err := tx.QueryRow(`SELECT active_generation FROM agents WHERE id = ?`, agentID).Scan(&curGen); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return store.ErrNotFound
			}
			return err
		}
		fencedGen = curGen + 1
		if _, err := tx.Exec(`UPDATE launches SET fenced_at = ? WHERE agent_id = ? AND fenced_at = 0`, now, agentID); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE agents SET status = 'retired', retired_at = ?, busy = 0 WHERE id = ?`, now, agentID)
		return err
	})
	if err == nil && m.onFence != nil {
		m.onFence(agentID, fencedGen)
	}
	return err
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
