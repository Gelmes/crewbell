//go:build windows

package install

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/crewbell/crewbell/internal/openfolder"
)

const createNoWindow = 0x08000000

func exeName() string { return "crewbell.exe" }

// SetCurrentLink atomically replaces linkPath with an NTFS junction pointing to targetDir.
func SetCurrentLink(linkPath, targetDir string) error {
	absTarget, err := filepath.Abs(targetDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		return err
	}
	// os.Remove removes only the junction reparse point, never the target directory contents.
	if _, err := os.Lstat(linkPath); err == nil {
		if err := os.Remove(linkPath); err != nil {
			return fmt.Errorf("remove existing junction %s: %w", linkPath, err)
		}
	}
	cmd := exec.Command("cmd", "/c", "mklink", "/J", linkPath, absTarget)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("create junction %s -> %s: %w (%s)", linkPath, absTarget, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ReadLinkTarget returns the real canonical directory behind linkPath.
func ReadLinkTarget(linkPath string) (string, error) {
	return openfolder.CanonicalDir(linkPath)
}

// ResolveRealExePath resolves any junction/symlink in exe's directory so a hub or
// supervisor started through app/current/bin/crewbell.exe pins itself to app/builds/<id>/bin/crewbell.exe.
func ResolveRealExePath(exe string) string {
	exe = strings.TrimSpace(exe)
	if exe == "" {
		return ""
	}
	if realDir, err := openfolder.CanonicalDir(filepath.Dir(exe)); err == nil && realDir != "" {
		return filepath.Join(realDir, filepath.Base(exe))
	}
	return filepath.Clean(exe)
}
