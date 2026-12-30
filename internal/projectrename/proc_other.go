//go:build !windows

package projectrename

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ProcessHit describes a live OS process whose executable lives inside a target folder.
type ProcessHit struct {
	PID     int
	ExePath string
}

// FindProcessesInDir returns every live process whose executable path is inside dir.
func FindProcessesInDir(dir string) []ProcessHit {
	cleanDir := filepath.Clean(dir)
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var hits []ProcessHit
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		exe, err := processExecutablePath(pid)
		if err != nil || exe == "" {
			continue
		}
		cleanExe := filepath.Clean(exe)
		if cleanExe == cleanDir || strings.HasPrefix(cleanExe, cleanDir+string(filepath.Separator)) {
			hits = append(hits, ProcessHit{PID: pid, ExePath: exe})
		}
	}
	return hits
}

func processExecutablePath(pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid pid %d", pid)
	}
	return os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
}
