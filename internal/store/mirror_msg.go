package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// CreateMirroredUserMessage inserts a message addressed to the owner (to_kind='user')
// without creating agent deliveries or waking any agent. Used by the peerlink inbox mirror
// so phone clients (/v1/client/messages) see mirrored questions, tasks, and FYIs joined to
// their InboxItem via ref_id.
func (s *Store) CreateMirroredUserMessage(ctx context.Context, m MessageView, defaultValue string, defaultAt int64) (MessageView, error) {
	if m.Ts == 0 {
		m.Ts = time.Now().Unix()
	}
	m.ToKind = "user"
	m.ToRef = "user"
	if m.Kind == "" {
		m.Kind = "message"
	}
	if m.Options == nil {
		m.Options = []string{}
	}
	if m.Files == nil {
		m.Files = []string{}
	}
	optsRaw, _ := json.Marshal(m.Options)
	filesRaw, _ := json.Marshal(m.Files)
	exp := 0
	if m.ExpectsReply {
		exp = 1
	}
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		id, err := NextIDTx(tx, "msg", "m")
		if err != nil {
			return err
		}
		m.ID = id
		_, err = tx.Exec(`
			INSERT INTO messages(id, ts, from_agent_id, from_name, to_kind, to_ref, kind, text, expects_reply,
				reply_to, task_id, options_json, files_json, wake, default_value, default_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
			m.ID, m.Ts, m.FromAgentID, m.FromName, m.ToKind, m.ToRef, m.Kind, m.Text,
			exp, m.ReplyTo, m.TaskID, string(optsRaw), string(filesRaw), defaultValue, defaultAt)
		return err
	})
	return m, err
}
