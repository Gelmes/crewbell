package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// CreateOwnerSession persists a hashed owner browser session token across hub restarts.
func (s *Store) CreateOwnerSession(ctx context.Context, tokenHash string, expiresAt int64) error {
	if strings.TrimSpace(tokenHash) == "" {
		return errors.New("empty session token hash")
	}
	now := time.Now().Unix()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO owner_sessions(token_hash, expires_at, created_at)
			VALUES(?, ?, ?)
			ON CONFLICT(token_hash) DO UPDATE SET expires_at = excluded.expires_at`,
			tokenHash, expiresAt, now)
		if err != nil {
			return err
		}
		_, _ = tx.Exec(`DELETE FROM owner_sessions WHERE expires_at <= ?`, now)
		return nil
	})
}

// GetOwnerSessionExpiry returns the Unix expiry timestamp for tokenHash, or ErrNotFound.
func (s *Store) GetOwnerSessionExpiry(tokenHash string) (int64, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return 0, ErrNotFound
	}
	var exp int64
	err := s.db.QueryRow(`SELECT expires_at FROM owner_sessions WHERE token_hash = ?`, tokenHash).Scan(&exp)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return exp, err
}

// DeleteOwnerSession removes an expired or revoked owner session.
func (s *Store) DeleteOwnerSession(ctx context.Context, tokenHash string) error {
	if strings.TrimSpace(tokenHash) == "" {
		return nil
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM owner_sessions WHERE token_hash = ?`, tokenHash)
		return err
	})
}
