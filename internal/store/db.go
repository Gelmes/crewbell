package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

// Store wraps Crewbell's single WAL-mode SQLite database.
type Store struct {
	db      *sql.DB
	writeMu sync.Mutex // serializes write transactions cleanly on SQLite
	hookMu  sync.RWMutex
	onInbox func(InboxItem)
}

// OnInboxChanged registers a callback invoked whenever an InboxItem is created or resolved.
func (s *Store) OnInboxChanged(fn func(InboxItem)) {
	s.hookMu.Lock()
	s.onInbox = fn
	s.hookMu.Unlock()
}

func (s *Store) notifyInbox(it InboxItem) {
	s.hookMu.RLock()
	fn := s.onInbox
	s.hookMu.RUnlock()
	if fn != nil {
		fn(it)
	}
}

// Open opens (or creates) peerlink-next's SQLite database in WAL mode.
// Pass ":memory:" for isolated unit tests.
func Open(path string) (*Store, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}
	dsn := path
	if path != ":memory:" {
		dsn = path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if path == ":memory:" {
		db.SetMaxOpenConns(1) // in-memory DB lives per connection
	} else {
		db.SetMaxOpenConns(4)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys = ON; PRAGMA busy_timeout = 5000;`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init pragmas: %w", err)
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) migrate() error {
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v < 1 {
		if _, err := s.db.Exec(schemaV1); err != nil {
			return fmt.Errorf("apply schema v1: %w", err)
		}
		if _, err := s.db.Exec(`PRAGMA user_version = 1`); err != nil {
			return err
		}
		v = 1
	}
	if v < 2 {
		if _, err := s.db.Exec(schemaV2); err != nil {
			return fmt.Errorf("apply schema v2: %w", err)
		}
		if _, err := s.db.Exec(`PRAGMA user_version = 2`); err != nil {
			return err
		}
		v = 2
	}
	if v < 3 {
		if _, err := s.db.Exec(schemaV3); err != nil {
			return fmt.Errorf("apply schema v3: %w", err)
		}
		if _, err := s.db.Exec(`PRAGMA user_version = 3`); err != nil {
			return err
		}
		v = 3
	}
	if v < 4 {
		if _, err := s.db.Exec(schemaV4); err != nil {
			return fmt.Errorf("apply schema v4: %w", err)
		}
		if _, err := s.db.Exec(`PRAGMA user_version = 4`); err != nil {
			return err
		}
		v = 4
	}
	if v < 5 {
		if _, err := s.db.Exec(schemaV5); err != nil {
			return fmt.Errorf("apply schema v5: %w", err)
		}
		if _, err := s.db.Exec(`PRAGMA user_version = 5`); err != nil {
			return err
		}
		v = 5
	}
	if v < 6 {
		if _, err := s.db.Exec(schemaV6); err != nil {
			return fmt.Errorf("apply schema v6: %w", err)
		}
		if _, err := s.db.Exec(`PRAGMA user_version = 6`); err != nil {
			return err
		}
		v = 6
	}
	if v < 7 {
		if _, err := s.db.Exec(schemaV7); err != nil {
			return fmt.Errorf("apply schema v7: %w", err)
		}
		if _, err := s.db.Exec(`PRAGMA user_version = 7`); err != nil {
			return err
		}
		v = 7
	}
	if v < 8 {
		if _, err := s.db.Exec(schemaV8); err != nil {
			return fmt.Errorf("apply schema v8: %w", err)
		}
		if _, err := s.db.Exec(`PRAGMA user_version = 8`); err != nil {
			return err
		}
		v = 8
	}
	if v < 9 {
		if _, err := s.db.Exec(schemaV9); err != nil {
			return fmt.Errorf("apply schema v9: %w", err)
		}
		if _, err := s.db.Exec(`PRAGMA user_version = 9`); err != nil {
			return err
		}
		v = 9
	}
	if v < 10 {
		if _, err := s.db.Exec(schemaV10); err != nil {
			return fmt.Errorf("apply schema v10: %w", err)
		}
		if _, err := s.db.Exec(`PRAGMA user_version = 10`); err != nil {
			return err
		}
		v = 10
	}
	if v < 11 {
		if _, err := s.db.Exec(schemaV11); err != nil {
			return fmt.Errorf("apply schema v11: %w", err)
		}
		if _, err := s.db.Exec(`PRAGMA user_version = 11`); err != nil {
			return err
		}
		v = 11
	}
	if v < 12 {
		if _, err := s.db.Exec(schemaV12); err != nil {
			return fmt.Errorf("apply schema v12: %w", err)
		}
		if _, err := s.db.Exec(`PRAGMA user_version = 12`); err != nil {
			return err
		}
		v = 12
	}
	if v < 13 {
		if _, err := s.db.Exec(schemaV13); err != nil {
			return fmt.Errorf("apply schema v13: %w", err)
		}
		if _, err := s.db.Exec(`PRAGMA user_version = 13`); err != nil {
			return err
		}
	}
	return nil
}

// WriteTx executes fn inside a serialized, atomic SQLite transaction.
func (s *Store) WriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// NextIDTx atomically increments a named monotonic counter and returns "<prefix><N>".
func NextIDTx(tx *sql.Tx, counterName, prefix string) (string, error) {
	var cur int64
	err := tx.QueryRow(`SELECT val FROM counters WHERE name = ?`, counterName).Scan(&cur)
	if err == sql.ErrNoRows {
		cur = 1
		if _, err := tx.Exec(`INSERT INTO counters(name, val) VALUES(?, ?)`, counterName, cur); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s%d", prefix, cur), nil
	}
	if err != nil {
		return "", err
	}
	cur++
	if _, err := tx.Exec(`UPDATE counters SET val = ? WHERE name = ?`, cur, counterName); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%d", prefix, cur), nil
}

// BumpCounterForIDTx raises a named monotonic counter to at least N when an explicit
// ID matching "<prefix><N>" (positive integer) is inserted in the same transaction,
// preventing subsequent automatic NextIDTx allocations from colliding with it.
func BumpCounterForIDTx(tx *sql.Tx, counterName, prefix, id string) error {
	id = strings.TrimSpace(id)
	if !strings.HasPrefix(id, prefix) {
		return nil
	}
	numStr := strings.TrimPrefix(id, prefix)
	if numStr == "" {
		return nil
	}
	n, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil || n <= 0 {
		return nil
	}
	_, err = tx.Exec(`
		INSERT INTO counters(name, val) VALUES(?, ?)
		ON CONFLICT(name) DO UPDATE SET val = MAX(counters.val, excluded.val)`,
		counterName, n)
	return err
}

// GetConfig returns a kv_config value or defaultVal if absent.
func (s *Store) GetConfig(key, defaultVal string) string {
	var v string
	if err := s.db.QueryRow(`SELECT value FROM kv_config WHERE key = ?`, key).Scan(&v); err != nil {
		return defaultVal
	}
	return v
}

// SetConfig persists a kv_config value.
func (s *Store) SetConfig(ctx context.Context, key, val string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO kv_config(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, val)
		return err
	})
}
