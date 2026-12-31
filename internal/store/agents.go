package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

var (
	ErrNotFound       = errors.New("not found")
	ErrNameTaken      = errors.New("agent name already taken in this space")
	ErrAmbiguousAgent = errors.New("ambiguous agent reference")
)

// Space is a declared team boundary.
type Space struct {
	Name        string `json:"name"`
	Parent      string `json:"parent,omitempty"`
	LeadAgent   string `json:"lead_agent,omitempty"`
	Description string `json:"description,omitempty"`
	CreatedAt   int64  `json:"created_at"`
}

// Agent is a durable, explicitly identified peer. Names are display labels only.
type Agent struct {
	ID                  string `json:"id"`
	CanonicalName       string `json:"canonical_name"`
	Space               string `json:"space"`
	Cwd                 string `json:"cwd"`
	Role                string `json:"role,omitempty"`
	Summary             string `json:"summary,omitempty"`
	Headline            string `json:"headline,omitempty"`
	CLIKind             string `json:"cli_kind"`
	IsWorker            bool   `json:"is_worker"`
	HiredBy             string `json:"hired_by,omitempty"`
	Muted               bool   `json:"muted"`
	ActiveGeneration    int64  `json:"active_generation"`
	LastConversationID  string `json:"last_conversation_id,omitempty"`
	TerminalRef         string `json:"terminal_ref,omitempty"`
	Status              string `json:"status"`
	Busy                bool   `json:"busy"`
	LiveState           string `json:"live_state,omitempty"`
	BusySince           int64  `json:"busy_since,omitempty"`
	CurrentActivity     string `json:"current_activity,omitempty"`
	Model               string `json:"model,omitempty"`
	Effort              string `json:"effort,omitempty"`
	PermissionMode      string `json:"permission_mode"`
	Branch              string `json:"branch,omitempty"`
	CapabilitiesJSON    string `json:"capabilities_json,omitempty"`
	RunStyle            string `json:"run_style"`
	IdleTimeoutHours    int    `json:"idle_timeout_hours"`
	ScheduleExpr        string `json:"schedule_expr,omitempty"`
	LastSessionDay      string `json:"last_session_day,omitempty"`
	ContextTokens       int64  `json:"context_tokens"`
	ContextSource       string `json:"context_source"`
	ContextLimitTokens  int64  `json:"context_limit_tokens"`
	TotalTokensIn       int64  `json:"total_tokens_in"`
	TotalTokensOut      int64  `json:"total_tokens_out"`
	LastActivityAt      int64  `json:"last_activity_at"`
	AvatarHash          string `json:"avatar_hash,omitempty"`
	AvatarURL           string `json:"avatar_url,omitempty"`
	PrivateConversation bool   `json:"private_conversation,omitempty"`
	LastTranscriptPath  string `json:"-"`
	CreatedAt           int64  `json:"created_at"`
	LastSeenAt          int64  `json:"last_seen_at"`
	RetiredAt           int64  `json:"retired_at,omitempty"`
}

const agentSelectCols = `id, canonical_name, space, cwd, role, summary, headline, cli_kind, is_worker, hired_by,
	muted, active_generation, last_conversation_id, terminal_ref, status, busy, model, effort, permission_mode, branch, capabilities_json,
	run_style, idle_timeout_hours, schedule_expr, last_session_day, context_tokens, context_source,
	context_limit_tokens, total_tokens_in, total_tokens_out, last_activity_at, avatar_hash, private_conversation, last_transcript_path, created_at, last_seen_at, retired_at`

func (s *Store) UpsertSpace(ctx context.Context, sp Space) error {
	sp.Name = strings.ToLower(strings.TrimSpace(sp.Name))
	if sp.Name == "" {
		sp.Name = "default"
	}
	if sp.CreatedAt == 0 {
		sp.CreatedAt = time.Now().Unix()
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO spaces(name, parent, lead_agent, description, created_at)
			VALUES(?, ?, ?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET
				parent=excluded.parent,
				lead_agent=excluded.lead_agent,
				description=excluded.description`,
			sp.Name, strings.ToLower(strings.TrimSpace(sp.Parent)), sp.LeadAgent, sp.Description, sp.CreatedAt)
		return err
	})
}

func (s *Store) ListSpaces() ([]Space, error) {
	rows, err := s.db.Query(`SELECT name, parent, lead_agent, description, created_at FROM spaces ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Space
	for rows.Next() {
		var sp Space
		if err := rows.Scan(&sp.Name, &sp.Parent, &sp.LeadAgent, &sp.Description, &sp.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, sp)
	}
	return out, rows.Err()
}

// CreateAgent allocates an immutable agent_id (a1, a2...) without mutating canonical_name on collisions.
func (s *Store) CreateAgent(ctx context.Context, a Agent) (Agent, error) {
	if strings.TrimSpace(a.Space) == "" {
		a.Space = "default"
	}
	if strings.TrimSpace(a.CLIKind) == "" {
		a.CLIKind = "mcp"
	}
	if strings.TrimSpace(a.Status) == "" {
		a.Status = "offline"
	}
	if a.CapabilitiesJSON == "" {
		a.CapabilitiesJSON = "{}"
	}
	if strings.TrimSpace(a.RunStyle) == "" {
		a.RunStyle = "workday"
	}
	if strings.TrimSpace(a.PermissionMode) == "" {
		a.PermissionMode = "ask"
	}
	if a.ContextLimitTokens <= 0 {
		a.ContextLimitTokens = 120000
	}
	if strings.TrimSpace(a.ContextSource) == "" {
		a.ContextSource = "unknown"
	}
	now := time.Now().Unix()
	if a.CreatedAt == 0 {
		a.CreatedAt = now
	}
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if a.ID == "" {
			id, err := NextIDTx(tx, "agent", "a")
			if err != nil {
				return err
			}
			a.ID = id
		} else if err := BumpCounterForIDTx(tx, "agent", "a", a.ID); err != nil {
			return err
		}
		_, err := tx.Exec(`
			INSERT INTO agents(id, canonical_name, space, cwd, role, summary, headline, cli_kind, is_worker, hired_by,
				muted, active_generation, last_conversation_id, terminal_ref, status, busy, model, effort, permission_mode, branch, capabilities_json,
				run_style, idle_timeout_hours, schedule_expr, last_session_day, context_tokens, context_source,
				context_limit_tokens, total_tokens_in, total_tokens_out, last_activity_at, private_conversation, last_transcript_path, created_at, last_seen_at, retired_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			a.ID, a.CanonicalName, strings.ToLower(a.Space), a.Cwd, a.Role, a.Summary, a.Headline, a.CLIKind,
			boolInt(a.IsWorker), a.HiredBy, boolInt(a.Muted), a.ActiveGeneration, a.LastConversationID, a.TerminalRef,
			a.Status, boolInt(a.Busy), a.Model, a.Effort, a.PermissionMode, a.Branch, a.CapabilitiesJSON,
			a.RunStyle, a.IdleTimeoutHours, a.ScheduleExpr, a.LastSessionDay, a.ContextTokens, a.ContextSource,
			a.ContextLimitTokens, a.TotalTokensIn, a.TotalTokensOut, a.LastActivityAt, boolInt(a.PrivateConversation), a.LastTranscriptPath, a.CreatedAt, a.LastSeenAt, a.RetiredAt)
		if err != nil && strings.Contains(err.Error(), "UNIQUE") {
			return ErrNameTaken
		}
		return err
	})
	return a, err
}

func (s *Store) GetAgent(id string) (Agent, error) {
	row := s.db.QueryRow(`SELECT `+agentSelectCols+` FROM agents WHERE id = ?`, id)
	a, err := scanAgent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Agent{}, ErrNotFound
	}
	return a, err
}

func (s *Store) ListAgents(space string) ([]Agent, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if space != "" {
		rows, err = s.db.Query(`SELECT `+agentSelectCols+` FROM agents WHERE retired_at = 0 AND space = ? ORDER BY canonical_name, id`, strings.ToLower(space))
	} else {
		rows, err = s.db.Query(`SELECT ` + agentSelectCols + ` FROM agents WHERE retired_at = 0 ORDER BY space, canonical_name, id`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func isHeldStatus(status string) bool {
	return strings.EqualFold(strings.TrimSpace(status), "held")
}

// ResolveAgentRef resolves an agent by exact ID or case-insensitive CanonicalName.
// Exact ID matches immediately (including held agents, so explicit ID targeting works).
// For name matches across non-retired agents:
//  1. Any live agent (online, sleeping, offline, stuck — i.e. status != "held")
//     beats held copies.
//  2. Among multiple live agents with the same name, preferSpace (the caller's space)
//     wins if exactly one live agent is in that space; otherwise ResolveAgentRef
//     returns ErrAmbiguousAgent listing their IDs rather than silently picking one
//     (e.g. an online agent in another space does not beat a sleeping one in your space).
//  3. If only held copies exist (no live match), preferSpace wins if unique;
//     remaining held-only ties fall back deterministically (LastSeenAt desc, ID asc).
func (s *Store) ResolveAgentRef(ref, preferSpace string) (Agent, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return Agent{}, ErrNotFound
	}
	if a, err := s.GetAgent(ref); err == nil {
		return a, nil
	} else if !errors.Is(err, ErrNotFound) {
		return Agent{}, err
	}
	agents, err := s.ListAgents("")
	if err != nil {
		return Agent{}, err
	}
	var matches []Agent
	for _, a := range agents {
		if strings.EqualFold(strings.TrimSpace(a.CanonicalName), ref) {
			matches = append(matches, a)
		}
	}
	if len(matches) == 0 {
		return Agent{}, ErrNotFound
	}
	if len(matches) == 1 {
		return matches[0], nil
	}

	var live, held []Agent
	for _, a := range matches {
		if isHeldStatus(a.Status) {
			held = append(held, a)
		} else {
			live = append(live, a)
		}
	}

	pref := strings.ToLower(strings.TrimSpace(preferSpace))

	// Any live agent beats held copies.
	if len(live) > 0 {
		if len(live) == 1 {
			return live[0], nil
		}
		candidates := live
		if pref != "" {
			var inSpace []Agent
			for _, a := range live {
				if strings.ToLower(strings.TrimSpace(a.Space)) == pref {
					inSpace = append(inSpace, a)
				}
			}
			if len(inSpace) == 1 {
				return inSpace[0], nil
			}
			if len(inSpace) > 1 {
				candidates = inSpace
			}
		}
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })
		parts := make([]string, 0, len(candidates))
		for _, a := range candidates {
			parts = append(parts, fmt.Sprintf("%s (%s, %s)", a.ID, a.Space, a.Status))
		}
		return Agent{}, fmt.Errorf("%w %q: multiple live agents match (%s); specify an agent ID", ErrAmbiguousAgent, ref, strings.Join(parts, ", "))
	}

	// Held-only matches: prefer caller's space if unique, else deterministic tie-break.
	candidates := held
	if pref != "" {
		var inSpace []Agent
		for _, a := range held {
			if strings.ToLower(strings.TrimSpace(a.Space)) == pref {
				inSpace = append(inSpace, a)
			}
		}
		if len(inSpace) == 1 {
			return inSpace[0], nil
		}
		if len(inSpace) > 1 {
			candidates = inSpace
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].LastSeenAt != candidates[j].LastSeenAt {
			return candidates[i].LastSeenAt > candidates[j].LastSeenAt
		}
		return candidates[i].ID < candidates[j].ID
	})
	return candidates[0], nil
}

func (s *Store) UpdateAgentFields(ctx context.Context, id string, fn func(a *Agent)) (Agent, error) {
	var updated Agent
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRow(`SELECT `+agentSelectCols+` FROM agents WHERE id = ?`, id)
		a, err := scanAgent(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		fn(&a)
		_, err = tx.Exec(`
			UPDATE agents SET canonical_name=?, space=?, cwd=?, role=?, summary=?, headline=?, cli_kind=?, muted=?,
				active_generation=?, last_conversation_id=?, terminal_ref=?, status=?, busy=?, model=?, effort=?, permission_mode=?, branch=?,
				capabilities_json=?, run_style=?, idle_timeout_hours=?, schedule_expr=?, last_session_day=?,
				context_tokens=?, context_source=?, context_limit_tokens=?, total_tokens_in=?, total_tokens_out=?,
				last_activity_at=?, private_conversation=?, last_transcript_path=?, last_seen_at=?, retired_at=?
			WHERE id = ?`,
			a.CanonicalName, strings.ToLower(a.Space), a.Cwd, a.Role, a.Summary, a.Headline, a.CLIKind, boolInt(a.Muted),
			a.ActiveGeneration, a.LastConversationID, a.TerminalRef, a.Status, boolInt(a.Busy), a.Model, a.Effort, a.PermissionMode, a.Branch,
			a.CapabilitiesJSON, a.RunStyle, a.IdleTimeoutHours, a.ScheduleExpr, a.LastSessionDay,
			a.ContextTokens, a.ContextSource, a.ContextLimitTokens, a.TotalTokensIn, a.TotalTokensOut,
			a.LastActivityAt, boolInt(a.PrivateConversation), a.LastTranscriptPath, a.LastSeenAt, a.RetiredAt, a.ID)
		if err != nil && strings.Contains(err.Error(), "UNIQUE") {
			return ErrNameTaken
		}
		updated = a
		return err
	})
	return updated, err
}

type rowScanner interface{ Scan(dest ...any) error }

func scanAgent(r rowScanner) (Agent, error) {
	var a Agent
	var isW, muted, busy, priv int
	err := r.Scan(&a.ID, &a.CanonicalName, &a.Space, &a.Cwd, &a.Role, &a.Summary, &a.Headline, &a.CLIKind,
		&isW, &a.HiredBy, &muted, &a.ActiveGeneration, &a.LastConversationID, &a.TerminalRef, &a.Status, &busy,
		&a.Model, &a.Effort, &a.PermissionMode, &a.Branch, &a.CapabilitiesJSON,
		&a.RunStyle, &a.IdleTimeoutHours, &a.ScheduleExpr, &a.LastSessionDay, &a.ContextTokens, &a.ContextSource,
		&a.ContextLimitTokens, &a.TotalTokensIn, &a.TotalTokensOut, &a.LastActivityAt, &a.AvatarHash,
		&priv, &a.LastTranscriptPath, &a.CreatedAt, &a.LastSeenAt, &a.RetiredAt)
	a.IsWorker, a.Muted, a.Busy, a.PrivateConversation = isW != 0, muted != 0, busy != 0, priv != 0
	if a.AvatarHash != "" {
		a.AvatarURL = OwnerAvatarURL(a.ID, a.AvatarHash)
	}
	return a, err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
