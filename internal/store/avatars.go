package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const MaxAvatarBytes = 2 << 20 // 2 MiB

// AgentAvatar holds the binary image payload for an agent's profile picture.
type AgentAvatar struct {
	AgentID     string
	ContentType string
	Data        []byte
	SHA256      string
	UpdatedAt   int64
}

// AvatarImportReport summarizes a bulk avatar import from a directory.
type AvatarImportReport struct {
	Dir            string            `json:"dir"`
	DryRun         bool              `json:"dry_run,omitempty"`
	Imported       []AvatarImportHit `json:"imported"`
	Skipped        []AvatarImportHit `json:"skipped"`
	UnmatchedFiles []string          `json:"unmatched_files"`
	MissingAgents  []string          `json:"missing_agents"`
	Errors         []string          `json:"errors,omitempty"`
}

// AvatarImportHit describes one agent matched during bulk avatar import.
type AvatarImportHit struct {
	AgentID   string `json:"agent_id"`
	AgentName string `json:"agent_name"`
	Slug      string `json:"slug"`
	File      string `json:"file"`
	Reason    string `json:"reason,omitempty"`
}

func shortAvatarHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// OwnerAvatarURL returns the cache-busted owner API URL for an agent's avatar.
func OwnerAvatarURL(agentID, avatarHash string) string {
	if agentID == "" || avatarHash == "" {
		return ""
	}
	return fmt.Sprintf("/v1/agents/%s/avatar?v=%s", agentID, shortAvatarHash(avatarHash))
}

// ClientAvatarURL returns the cache-busted client/phone API URL for an agent's avatar.
func ClientAvatarURL(agentID, avatarHash string) string {
	if agentID == "" || avatarHash == "" {
		return ""
	}
	return fmt.Sprintf("/v1/client/agents/%s/avatar?v=%s", agentID, shortAvatarHash(avatarHash))
}

// AgentSlug converts an agent name into its filename slug: lowercased with spaces turned into hyphens
// (e.g., "Ken Johnson" -> "ken-johnson", "Tel Aviv" -> "tel-aviv").
func AgentSlug(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	if s == "" {
		return ""
	}
	fields := strings.Fields(s)
	return strings.Join(fields, "-")
}

// ValidateAvatarImage sniffs and validates raster image bytes (PNG, JPEG, WebP, GIF) up to MaxAvatarBytes.
func ValidateAvatarImage(data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("avatar image is empty")
	}
	if len(data) > MaxAvatarBytes {
		return "", fmt.Errorf("avatar image exceeds %d bytes limit", MaxAvatarBytes)
	}
	ct := http.DetectContentType(data)
	switch ct {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return ct, nil
	default:
		return "", fmt.Errorf("unsupported avatar image type %q (expected PNG, JPEG, WebP, or GIF)", ct)
	}
}

// DecodeAvatarInput decodes either a data URL ("data:image/png;base64,...") or raw base64 string
// and validates the resulting image bytes.
func DecodeAvatarInput(raw string) ([]byte, string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, "", errors.New("avatar data is required")
	}
	if strings.HasPrefix(strings.ToLower(s), "data:") {
		comma := strings.IndexByte(s, ',')
		if comma < 0 {
			return nil, "", errors.New("invalid data URL for avatar")
		}
		header := strings.ToLower(s[:comma])
		if !strings.Contains(header, ";base64") {
			return nil, "", errors.New("avatar data URL must be base64-encoded")
		}
		s = s[comma+1:]
	}
	// Strip whitespace/newlines that some base64 encoders insert.
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)
	if base64.StdEncoding.DecodedLen(len(s)) > MaxAvatarBytes+64 {
		return nil, "", fmt.Errorf("avatar image exceeds %d bytes limit", MaxAvatarBytes)
	}
	data, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(s)
		if err != nil {
			return nil, "", fmt.Errorf("invalid base64 avatar data: %w", err)
		}
	}
	ct, err := ValidateAvatarImage(data)
	if err != nil {
		return nil, "", err
	}
	return data, ct, nil
}

// SetAgentAvatar stores a validated avatar image for an agent and updates agents.avatar_hash.
func (s *Store) SetAgentAvatar(ctx context.Context, agentID string, data []byte) (Agent, error) {
	ct, err := ValidateAvatarImage(data)
	if err != nil {
		return Agent{}, err
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	now := time.Now().Unix()

	var updated Agent
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRow(`SELECT `+agentSelectCols+` FROM agents WHERE id = ?`, agentID)
		a, err := scanAgent(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`
			INSERT INTO agent_avatars(agent_id, content_type, data, sha256, updated_at)
			VALUES(?, ?, ?, ?, ?)
			ON CONFLICT(agent_id) DO UPDATE SET
				content_type=excluded.content_type,
				data=excluded.data,
				sha256=excluded.sha256,
				updated_at=excluded.updated_at`,
			agentID, ct, data, hash, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE agents SET avatar_hash = ? WHERE id = ?`, hash, agentID); err != nil {
			return err
		}
		a.AvatarHash = hash
		a.AvatarURL = OwnerAvatarURL(a.ID, hash)
		updated = a
		return nil
	})
	return updated, err
}

// DeleteAgentAvatar removes an agent's stored avatar and clears agents.avatar_hash.
func (s *Store) DeleteAgentAvatar(ctx context.Context, agentID string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRow(`SELECT 1 FROM agents WHERE id = ?`, agentID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM agent_avatars WHERE agent_id = ?`, agentID); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE agents SET avatar_hash = '' WHERE id = ?`, agentID)
		return err
	})
}

// GetAgentAvatar returns the stored avatar image bytes and metadata for an agent.
func (s *Store) GetAgentAvatar(agentID string) (AgentAvatar, error) {
	var av AgentAvatar
	err := s.db.QueryRow(
		`SELECT agent_id, content_type, data, sha256, updated_at FROM agent_avatars WHERE agent_id = ?`,
		agentID,
	).Scan(&av.AgentID, &av.ContentType, &av.Data, &av.SHA256, &av.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AgentAvatar{}, ErrNotFound
	}
	return av, err
}

// ImportAvatarsFromDir scans dir for <slug>.png (and .jpg/.jpeg/.webp/.gif) files and attaches
// matching avatars to live agents whose AgentSlug(canonical_name) matches the filename stem.
func (s *Store) ImportAvatarsFromDir(ctx context.Context, dir string, overwrite, dryRun bool) (AvatarImportReport, error) {
	rep := AvatarImportReport{
		Dir:            dir,
		DryRun:         dryRun,
		Imported:       []AvatarImportHit{},
		Skipped:        []AvatarImportHit{},
		UnmatchedFiles: []string{},
		MissingAgents:  []string{},
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return rep, fmt.Errorf("read avatars dir: %w", err)
	}
	agents, err := s.ListAgents("")
	if err != nil {
		return rep, fmt.Errorf("list agents: %w", err)
	}

	// Build slug -> agents map (multiple spaces could share a name, so slice).
	bySlug := map[string][]Agent{}
	for _, a := range agents {
		sl := AgentSlug(a.CanonicalName)
		if sl != "" {
			bySlug[sl] = append(bySlug[sl], a)
		}
	}

	// Pick best file per slug, preferring .png over other extensions.
	extPriority := map[string]int{".png": 1, ".webp": 2, ".jpg": 3, ".jpeg": 4, ".gif": 5}
	type candidate struct {
		name string
		path string
		prio int
	}
	filesBySlug := map[string]candidate{}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		ext := strings.ToLower(filepath.Ext(name))
		prio, ok := extPriority[ext]
		if !ok {
			continue
		}
		stem := strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
		if stem == "" {
			continue
		}
		if prev, exists := filesBySlug[stem]; !exists || prio < prev.prio {
			filesBySlug[stem] = candidate{name: name, path: filepath.Join(dir, name), prio: prio}
		}
	}

	matchedAgentIDs := map[string]bool{}
	var stems []string
	for stem := range filesBySlug {
		stems = append(stems, stem)
	}
	sort.Strings(stems)

	for _, stem := range stems {
		cand := filesBySlug[stem]
		matched := bySlug[stem]
		if len(matched) == 0 {
			rep.UnmatchedFiles = append(rep.UnmatchedFiles, cand.name)
			continue
		}
		data, readErr := os.ReadFile(cand.path)
		if readErr != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("%s: %v", cand.name, readErr))
			continue
		}
		if _, valErr := ValidateAvatarImage(data); valErr != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("%s: %v", cand.name, valErr))
			continue
		}
		sum := sha256.Sum256(data)
		hash := hex.EncodeToString(sum[:])

		for _, ag := range matched {
			matchedAgentIDs[ag.ID] = true
			if ag.AvatarHash != "" && !overwrite {
				rep.Skipped = append(rep.Skipped, AvatarImportHit{
					AgentID: ag.ID, AgentName: ag.CanonicalName, Slug: stem, File: cand.name, Reason: "already_set",
				})
				continue
			}
			if ag.AvatarHash == hash {
				rep.Skipped = append(rep.Skipped, AvatarImportHit{
					AgentID: ag.ID, AgentName: ag.CanonicalName, Slug: stem, File: cand.name, Reason: "unchanged",
				})
				continue
			}
			if !dryRun {
				if _, err := s.SetAgentAvatar(ctx, ag.ID, data); err != nil {
					rep.Errors = append(rep.Errors, fmt.Sprintf("%s (%s): %v", ag.CanonicalName, cand.name, err))
					continue
				}
			}
			rep.Imported = append(rep.Imported, AvatarImportHit{
				AgentID: ag.ID, AgentName: ag.CanonicalName, Slug: stem, File: cand.name,
			})
		}
	}

	for _, ag := range agents {
		if !matchedAgentIDs[ag.ID] {
			rep.MissingAgents = append(rep.MissingAgents, fmt.Sprintf("%s (%s.png)", ag.CanonicalName, AgentSlug(ag.CanonicalName)))
		}
	}
	return rep, nil
}
