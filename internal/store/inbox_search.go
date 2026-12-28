package store

import (
	"encoding/json"
	"strings"
	"unicode"
)

// InboxSearchFilter filters Inbox history, Decisions, and FTS5 keyword search.
type InboxSearchFilter struct {
	Tab      string // open | answered | decisions | expired | all
	Query    string // keyword query (SQLite FTS5)
	AgentID  string
	Space    string
	TaskID   string
	FromUnix int64
	ToUnix   int64
	Limit    int
}

// InboxSearchHit pairs a matched InboxItem with its optional FTS5 highlight snippet,
// relevance rank, and linked task metadata.
type InboxSearchHit struct {
	Item      InboxItem
	Snippet   string
	Rank      float64
	TaskID    string
	TaskTitle string
}

// InboxCounts summarizes tab counts for the Inbox history UI.
type InboxCounts struct {
	Open      int `json:"open"`
	Answered  int `json:"answered"`
	Decisions int `json:"decisions"`
	Expired   int `json:"expired"`
	All       int `json:"all"`
}

// buildFTSQuery turns arbitrary user input into a safe FTS5 prefix-AND query so
// punctuation (hyphens, colons, quotes, slashes) never causes an FTS5 syntax error.
func buildFTSQuery(raw string) string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tok := strings.ReplaceAll(cur.String(), `"`, `""`)
			tokens = append(tokens, `"`+tok+`"*`)
			cur.Reset()
		}
	}
	for _, r := range raw {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return strings.Join(tokens, " AND ")
}

func (s *Store) InboxTabCounts() (InboxCounts, error) {
	var c InboxCounts
	row := s.db.QueryRow(`
		SELECT
			COUNT(*) AS all_cnt,
			SUM(CASE WHEN status = 'open' THEN 1 ELSE 0 END) AS open_cnt,
			SUM(CASE WHEN status IN ('resolved','dismissed') THEN 1 ELSE 0 END) AS ans_cnt,
			SUM(CASE WHEN status = 'resolved' AND kind IN ('question','task','approval','workflow_gate','workflow_proposal','schedule_approval','permission','spawn') THEN 1 ELSE 0 END) AS dec_cnt,
			SUM(CASE WHEN status = 'expired' OR (status IN ('resolved','dismissed') AND default_value != '' AND default_at > 0 AND resolved_at >= default_at AND LOWER(resolution) = LOWER(default_value)) THEN 1 ELSE 0 END) AS exp_cnt
		FROM inbox_items`)
	var allCnt, openCnt, ansCnt, decCnt, expCnt int
	var oN, aN, dN, eN *int
	if err := row.Scan(&allCnt, &oN, &aN, &dN, &eN); err != nil {
		return c, err
	}
	if oN != nil {
		openCnt = *oN
	}
	if aN != nil {
		ansCnt = *aN
	}
	if dN != nil {
		decCnt = *dN
	}
	if eN != nil {
		expCnt = *eN
	}
	return InboxCounts{
		Open:      openCnt,
		Answered:  ansCnt,
		Decisions: decCnt,
		Expired:   expCnt,
		All:       allCnt,
	}, nil
}

// SearchInbox queries inbox_items across history tabs, filters, and SQLite FTS5 keyword search.
func (s *Store) SearchInbox(f InboxSearchFilter) ([]InboxSearchHit, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	ftsQuery := buildFTSQuery(strings.TrimSpace(f.Query))
	hasFTS := ftsQuery != ""

	var sb strings.Builder
	var args []any
	if hasFTS {
		sb.WriteString(`
			SELECT i.id, i.kind, i.agent_id, i.space, i.ref_id, i.title, i.body, i.payload_json, i.options_json,
				i.default_value, i.default_at, i.status, i.resolution, i.created_at, i.resolved_at,
				COALESCE(NULLIF(m.task_id, ''), CASE WHEN t2.id IS NOT NULL THEN t2.id ELSE '' END) AS linked_task_id,
				COALESCE(t1.title, t2.title, '') AS linked_task_title,
				snippet(inbox_fts, -1, '[[', ']]', '…', 18) AS snip,
				bm25(inbox_fts) AS rank
			FROM inbox_fts
			JOIN inbox_items i ON i.rowid = inbox_fts.rowid
			LEFT JOIN messages m ON m.id = i.ref_id
			LEFT JOIN tasks t1 ON t1.id = m.task_id
			LEFT JOIN tasks t2 ON t2.id = i.ref_id
			WHERE inbox_fts MATCH ?`)
		args = append(args, ftsQuery)
	} else {
		sb.WriteString(`
			SELECT i.id, i.kind, i.agent_id, i.space, i.ref_id, i.title, i.body, i.payload_json, i.options_json,
				i.default_value, i.default_at, i.status, i.resolution, i.created_at, i.resolved_at,
				COALESCE(NULLIF(m.task_id, ''), CASE WHEN t2.id IS NOT NULL THEN t2.id ELSE '' END) AS linked_task_id,
				COALESCE(t1.title, t2.title, '') AS linked_task_title,
				'' AS snip,
				0.0 AS rank
			FROM inbox_items i
			LEFT JOIN messages m ON m.id = i.ref_id
			LEFT JOIN tasks t1 ON t1.id = m.task_id
			LEFT JOIN tasks t2 ON t2.id = i.ref_id
			WHERE 1=1`)
	}

	switch strings.ToLower(strings.TrimSpace(f.Tab)) {
	case "", "open":
		sb.WriteString(` AND i.status = 'open'`)
	case "answered":
		sb.WriteString(` AND i.status IN ('resolved', 'dismissed')`)
	case "decisions":
		sb.WriteString(` AND i.status = 'resolved' AND i.kind IN ('question','task','approval','workflow_gate','workflow_proposal','schedule_approval','permission','spawn')`)
	case "expired":
		sb.WriteString(` AND (i.status = 'expired' OR (i.status IN ('resolved','dismissed') AND i.default_value != '' AND i.default_at > 0 AND i.resolved_at >= i.default_at AND LOWER(i.resolution) = LOWER(i.default_value)))`)
	case "all":
		// no status filter
	}

	if ag := strings.TrimSpace(f.AgentID); ag != "" {
		sb.WriteString(` AND i.agent_id = ?`)
		args = append(args, ag)
	}
	if sp := strings.ToLower(strings.TrimSpace(f.Space)); sp != "" {
		sb.WriteString(` AND LOWER(i.space) = ?`)
		args = append(args, sp)
	}
	if tid := strings.TrimSpace(f.TaskID); tid != "" {
		sb.WriteString(` AND (m.task_id = ? OR i.ref_id = ?)`)
		args = append(args, tid, tid)
	}
	if f.FromUnix > 0 {
		sb.WriteString(` AND i.created_at >= ?`)
		args = append(args, f.FromUnix)
	}
	if f.ToUnix > 0 {
		sb.WriteString(` AND i.created_at <= ?`)
		args = append(args, f.ToUnix)
	}

	if hasFTS {
		sb.WriteString(` ORDER BY rank ASC, COALESCE(NULLIF(i.resolved_at, 0), i.created_at) DESC`)
	} else if strings.EqualFold(f.Tab, "open") || f.Tab == "" {
		sb.WriteString(` ORDER BY i.created_at DESC`)
	} else {
		sb.WriteString(` ORDER BY COALESCE(NULLIF(i.resolved_at, 0), i.created_at) DESC, i.created_at DESC`)
	}
	sb.WriteString(` LIMIT ?`)
	args = append(args, limit)

	rows, err := s.db.Query(sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []InboxSearchHit
	for rows.Next() {
		var h InboxSearchHit
		var optsRaw string
		if err := rows.Scan(
			&h.Item.ID, &h.Item.Kind, &h.Item.AgentID, &h.Item.Space, &h.Item.RefID,
			&h.Item.Title, &h.Item.Body, &h.Item.PayloadJSON, &optsRaw,
			&h.Item.DefaultValue, &h.Item.DefaultAt, &h.Item.Status, &h.Item.Resolution,
			&h.Item.CreatedAt, &h.Item.ResolvedAt,
			&h.TaskID, &h.TaskTitle, &h.Snippet, &h.Rank,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(optsRaw), &h.Item.Options)
		out = append(out, h)
	}
	return out, rows.Err()
}
