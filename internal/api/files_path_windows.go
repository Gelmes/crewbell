//go:build windows

package api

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

// finalPathFromFile returns the kernel-resolved canonical path of an already-opened
// file or directory handle via GetFinalPathNameByHandleW. This resolves NTFS junctions,
// symlinks, 8.3 short names, and trailing dots/spaces on the exact open handle,
// preventing junction escapes and TOCTOU swaps.
func finalPathFromFile(f *os.File) (string, error) {
	h := syscall.Handle(f.Fd())
	// FILE_NAME_NORMALIZED (0x0) | VOLUME_NAME_DOS (0x0)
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
			// Strip Win32 extended-length prefixes cleanly; preserve UNC as \\server\share so UNC checks catch it.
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
