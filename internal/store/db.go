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
	// Check db_min_reader_version before touching the database so an older build
	// refuses cleanly when a newer breaking migration has raised the minimum reader.
	if v > 0 {
		minReader := readMinReaderFromDB(s.db)
		if minReader > CurrentSchemaVersion {
			return fmt.Errorf("database requires Crewbell schema >= v%d (this build supports up to v%d); upgrade Crewbell or restore a pre-migration backup", minReader, CurrentSchemaVersion)
		}
		if v > CurrentSchemaVersion && minReader == 0 {
			return fmt.Errorf("database schema is v%d with no compatibility marker (this build supports up to v%d); upgrade Crewbell or restore a pre-migration backup", v, CurrentSchemaVersion)
		}
	}
	migrations := []struct {
		ver int
		sql string
	}{
		{1, schemaV1},
		{2, schemaV2},
		{3, schemaV3},
		{4, schemaV4},
		{5, schemaV5},
		{6, schemaV6},
		{7, schemaV7},
		{8, schemaV8},
		{9, schemaV9},
		{10, schemaV10},
		{11, schemaV11},
		{12, schemaV12},
		{13, schemaV13},
		{14, schemaV14},
		{15, schemaV15},
		{16, schemaV16},
		{17, schemaV17},
	}
	for _, m := range migrations {
		if v >= m.ver {
			continue
		}
		if err := applyMigrationTx(s.db, m.ver, m.sql); err != nil {
			return err
		}
		v = m.ver
	}
	return nil
}

func applyMigrationTx(db *sql.DB, ver int, ddl string) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin migration v%d: %w", ver, err)
	}
	if _, err := tx.Exec(ddl); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("apply schema v%d: %w", ver, err)
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, ver)); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("bump user_version to %d: %w", ver, err)
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("commit migration v%d: %w", ver, err)
	}
	return nil
}

func readMinReaderFromDB(db *sql.DB) int {
	var raw string
	if err := db.QueryRow(`SELECT value FROM kv_config WHERE key = ?`, MinReaderConfigKey).Scan(&raw); err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// ReadDBSchemaInfo inspects PRAGMA user_version and db_min_reader_version strictly read-only
// without running migrations or modifying the database file.
func ReadDBSchemaInfo(dbPath string) (userVersion, minReader int, err error) {
	dsn := "file:" + filepath.ToSlash(dbPath) + "?mode=ro&_pragma=busy_timeout(2000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return 0, 0, err
	}
	defer db.Close()
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&userVersion); err != nil {
		return 0, 0, err
	}
	minReader = readMinReaderFromDB(db)
	return userVersion, minReader, nil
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
