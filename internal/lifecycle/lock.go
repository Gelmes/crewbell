package lifecycle

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const LockFileName = "hub.lock"

// HubLockInfo records which Crewbell hub process owns a --home directory.
type HubLockInfo struct {
	PID       int    `json:"pid"`
	Port      int    `json:"port"`
	StartedAt string `json:"started_at"`
}

// HubLockStatus summarizes whether hub.lock exists and whether its PID is still alive.
type HubLockStatus struct {
	Present bool        `json:"present"`
	Alive   bool        `json:"alive"`
	Stale   bool        `json:"stale"`
	Info    HubLockInfo `json:"info"`
}

// HubLock represents an exclusive lock on a Crewbell --home directory.
type HubLock struct {
	path      string
	info      HubLockInfo
	Reclaimed *HubLockInfo // non-nil when AcquireHubLock removed a stale lock from a dead PID
}

// InspectHubLock checks hub.lock in home and reports whether it is absent, alive, or stale.
func InspectHubLock(home string) (HubLockStatus, error) {
	info, err := ReadHubLock(home)
	if errors.Is(err, os.ErrNotExist) {
		return HubLockStatus{}, nil
	}
	if err != nil {
		return HubLockStatus{Present: true, Stale: true}, err
	}
	alive := info.PID > 0 && isProcessAlive(info.PID)
	return HubLockStatus{
		Present: true,
		Alive:   alive,
		Stale:   !alive,
		Info:    info,
	}, nil
}

// ReadHubLock reads the current hub.lock metadata from home, if present.
func ReadHubLock(home string) (HubLockInfo, error) {
	b, err := os.ReadFile(filepath.Join(home, LockFileName))
	if err != nil {
		return HubLockInfo{}, err
	}
	var info HubLockInfo
	if err := json.Unmarshal(b, &info); err != nil {
		return HubLockInfo{}, err
	}
	return info, nil
}

// AcquireHubLock exclusively locks <home>/hub.lock so two hubs cannot open the same SQLite DB.
// If a stale lock from a dead process exists, it is automatically reclaimed.
func AcquireHubLock(home string, port int) (*HubLock, error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("create home dir: %w", err)
	}
	path := filepath.Join(home, LockFileName)
	info := HubLockInfo{
		PID:       os.Getpid(),
		Port:      port,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
	payload, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')

	var reclaimed *HubLockInfo
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, werr := f.Write(payload)
			cerr := f.Close()
			if werr != nil {
				_ = os.Remove(path)
				return nil, werr
			}
			if cerr != nil {
				_ = os.Remove(path)
				return nil, cerr
			}
			return &HubLock{path: path, info: info, Reclaimed: reclaimed}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("create hub lock: %w", err)
		}

		// Lock exists: check whether the recorded PID is still alive.
		existing, rerr := ReadHubLock(home)
		if rerr == nil && existing.PID > 0 && isProcessAlive(existing.PID) {
			return nil, fmt.Errorf("another Crewbell hub is already running for %s (pid=%d, port=%d)", home, existing.PID, existing.Port)
		}
		// Stale or corrupt lock from a dead process: record it, remove, and retry once.
		if rerr == nil {
			cp := existing
			reclaimed = &cp
		}
		_ = os.Remove(path)
	}
	return nil, fmt.Errorf("failed to acquire hub lock at %s", path)
}

// Release removes hub.lock if it still belongs to this process.
func (l *HubLock) Release() error {
	if l == nil || l.path == "" {
		return nil
	}
	if cur, err := ReadHubLock(filepath.Dir(l.path)); err == nil && cur.PID != 0 && cur.PID != l.info.PID {
		return nil
	}
	err := os.Remove(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
