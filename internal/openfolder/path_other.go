//go:build !windows

package openfolder

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CanonicalDir resolves an existing directory path to its canonical form.
func CanonicalDir(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", fmt.Errorf("path is required")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", p, err)
	}
	fi, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("path %q does not exist", p)
		}
		return "", fmt.Errorf("inspect path %q: %w", p, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("path %q is not a directory", p)
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil && eval != "" {
		return filepath.Clean(eval), nil
	}
	return filepath.Clean(abs), nil
}

// NormalizeForCompare returns a comparison key for a directory path.
func NormalizeForCompare(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if canon, err := CanonicalDir(p); err == nil {
		return trimTrailingSep(canon)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	return trimTrailingSep(filepath.Clean(abs))
}

func trimTrailingSep(p string) string {
	p = filepath.Clean(p)
	if p == string(os.PathSeparator) {
		return p
	}
	return strings.TrimRight(p, "/")
}
