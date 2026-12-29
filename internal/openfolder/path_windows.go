//go:build windows

package openfolder

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var (
	modKernel32                  = syscall.NewLazyDLL("kernel32.dll")
	procGetFinalPathNameByHandle = modKernel32.NewProc("GetFinalPathNameByHandleW")
)

// CanonicalDir resolves an existing directory path to its canonical form,
// resolving relative segments, trailing slashes, 8.3 short names, symlinks,
// and NTFS junctions via GetFinalPathNameByHandleW.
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
	f, err := os.Open(abs)
	if err != nil {
		return filepath.Clean(abs), nil
	}
	defer f.Close()
	if resolved, err := finalPathFromFile(f); err == nil && resolved != "" {
		return resolved, nil
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil && eval != "" {
		return filepath.Clean(eval), nil
	}
	return filepath.Clean(abs), nil
}

// NormalizeForCompare returns a comparison key for a directory path (lowercased on Windows).
// If the directory exists on disk, junctions and symlinks are resolved first.
func NormalizeForCompare(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if canon, err := CanonicalDir(p); err == nil {
		return strings.ToLower(trimTrailingSep(canon))
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	return strings.ToLower(trimTrailingSep(filepath.Clean(abs)))
}

func trimTrailingSep(p string) string {
	p = filepath.Clean(p)
	// Preserve drive root like "C:\".
	if len(p) == 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return p
	}
	return strings.TrimRight(p, `\/`)
}

func finalPathFromFile(f *os.File) (string, error) {
	h := syscall.Handle(f.Fd())
	buf := make([]uint16, 512)
	for {
		n, _, err := procGetFinalPathNameByHandle.Call(
			uintptr(h),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
			0,
		)
		if n == 0 {
			return "", fmt.Errorf("GetFinalPathNameByHandleW: %w", err)
		}
		if int(n) < len(buf) {
			raw := syscall.UTF16ToString(buf[:n])
			if strings.HasPrefix(raw, `\\?\UNC\`) {
				return `\\` + raw[len(`\\?\UNC\`):], nil
			}
			if strings.HasPrefix(raw, `\\?\`) {
				raw = raw[len(`\\?\`):]
			}
			return filepath.Clean(raw), nil
		}
		buf = make([]uint16, n+1)
	}
}
