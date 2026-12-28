package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/crewbell/crewbell/internal/embed"
)

func (s *Store) UpsertInboxEmbedding(ctx context.Context, itemID, model string, vec []float32) error {
	raw := embed.EncodeFloat32s(vec)
	now := time.Now().Unix()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO inbox_embeddings(item_id, model, dim, vec, updated_at)
			VALUES(?, ?, ?, ?, ?)
			ON CONFLICT(item_id) DO UPDATE SET model=excluded.model, dim=excluded.dim, vec=excluded.vec, updated_at=excluded.updated_at`,
			itemID, model, len(vec), raw, now)
		return err
	})
}

func (s *Store) ListInboxEmbeddings(model string) (map[string][]float32, error) {
	rows, err := s.db.Query(`SELECT item_id, vec FROM inbox_embeddings WHERE model = ?`, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string][]float32)
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		if v := embed.DecodeFloat32s(raw); len(v) > 0 {
			out[id] = v
		}
	}
	return out, rows.Err()
}

func (s *Store) ListUnembeddedInboxItems(model string, limit int) ([]InboxItem, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.Query(`
		SELECT i.id, i.kind, i.agent_id, i.space, i.ref_id, i.title, i.body, i.payload_json, i.options_json,
			i.default_value, i.default_at, i.status, i.resolution, i.created_at, i.resolved_at
		FROM inbox_items i
		LEFT JOIN inbox_embeddings e ON e.item_id = i.id AND e.model = ?
		WHERE e.item_id IS NULL
		ORDER BY i.created_at DESC
		LIMIT ?`, model, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxItem
	for rows.Next() {
		var it InboxItem
		var optsRaw string
		if err := rows.Scan(
			&it.ID, &it.Kind, &it.AgentID, &it.Space, &it.RefID,
			&it.Title, &it.Body, &it.PayloadJSON, &optsRaw,
			&it.DefaultValue, &it.DefaultAt, &it.Status, &it.Resolution,
			&it.CreatedAt, &it.ResolvedAt,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(optsRaw), &it.Options)
		out = append(out, it)
	}
	return out, rows.Err()
}
