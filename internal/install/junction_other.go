//go:build !windows

package install

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/crewbell/crewbell/internal/openfolder"
)

func exeName() string { return "crewbell" }

// SetCurrentLink replaces linkPath with a symlink pointing to targetDir.
func SetCurrentLink(linkPath, targetDir string) error {
	absTarget, err := filepath.Abs(targetDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		return err
	}
	tmpLink := linkPath + ".tmp"
	_ = os.Remove(tmpLink)
	if err := os.Symlink(absTarget, tmpLink); err != nil {
		return fmt.Errorf("create symlink %s -> %s: %w", linkPath, absTarget, err)
	}
	if err := os.Rename(tmpLink, linkPath); err != nil {
		_ = os.Remove(tmpLink)
		return fmt.Errorf("swap symlink %s -> %s: %w", linkPath, absTarget, err)
	}
	return nil
}

// ReadLinkTarget returns the real canonical directory behind linkPath.
func ReadLinkTarget(linkPath string) (string, error) {
	return openfolder.CanonicalDir(linkPath)
}

// ResolveRealExePath resolves any symlink in exe's path so the hub/supervisor pins to the real build folder.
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
