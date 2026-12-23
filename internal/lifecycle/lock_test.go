package lifecycle

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAcquireHubLockPreventsDuplicate(t *testing.T) {
	home := t.TempDir()

	lk, err := AcquireHubLock(home, 7900)
	if err != nil {
		t.Fatalf("first AcquireHubLock failed: %v", err)
	}
	defer lk.Release()

	// Lock file should record current PID and port.
	info, err := ReadHubLock(home)
	if err != nil {
		t.Fatalf("ReadHubLock: %v", err)
	}
	if info.PID != os.Getpid() || info.Port != 7900 {
		t.Fatalf("unexpected lock info: %+v", info)
	}

	// Second hub on a different port for the SAME home must be refused.
	if lk2, err := AcquireHubLock(home, 7901); err == nil {
		_ = lk2.Release()
		t.Fatalf("expected second AcquireHubLock on same home to fail")
	} else if !strings.Contains(err.Error(), "7900") {
		t.Fatalf("expected error to mention active port 7900, got: %v", err)
	}

	// After release, a new hub can acquire the home lock.
	if err := lk.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	lk3, err := AcquireHubLock(home, 7901)
	if err != nil {
		t.Fatalf("AcquireHubLock after release failed: %v", err)
	}
	defer lk3.Release()
}

func TestAcquireHubLockReclaimsStaleLock(t *testing.T) {
	home := t.TempDir()
	stale := HubLockInfo{PID: 99999999, Port: 7900}
	b, _ := json.Marshal(stale)
	lockPath := filepath.Join(home, LockFileName)
	if err := os.WriteFile(lockPath, b, 0o600); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}

	st, err := InspectHubLock(home)
	if err != nil || !st.Present || !st.Stale || st.Alive || st.Info.PID != 99999999 {
		t.Fatalf("expected InspectHubLock to report stale lock, got %+v err=%v", st, err)
	}

	lk, err := AcquireHubLock(home, 7901)
	if err != nil {
		t.Fatalf("expected stale lock to be reclaimed, got: %v", err)
	}
	defer lk.Release()
	if lk.Reclaimed == nil || lk.Reclaimed.PID != 99999999 {
		t.Fatalf("expected Reclaimed to record dead pid 99999999, got %+v", lk.Reclaimed)
	}

	liveSt, err := InspectHubLock(home)
	if err != nil || !liveSt.Present || !liveSt.Alive || liveSt.Stale {
		t.Fatalf("expected InspectHubLock to report live lock after acquire, got %+v err=%v", liveSt, err)
	}

	info, err := ReadHubLock(home)
	if err != nil {
		t.Fatalf("ReadHubLock: %v", err)
	}
	if info.PID != os.Getpid() || info.Port != 7901 {
		t.Fatalf("unexpected reclaimed lock info: %+v", info)
	}
}
