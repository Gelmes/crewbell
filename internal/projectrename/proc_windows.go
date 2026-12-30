//go:build windows

package projectrename

import (
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var (
	modKernel32                   = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess               = modKernel32.NewProc("OpenProcess")
	procQueryFullProcessImageName = modKernel32.NewProc("QueryFullProcessImageNameW")
	procCreateToolhelp32Snapshot  = modKernel32.NewProc("CreateToolhelp32Snapshot")
	procProcess32FirstW           = modKernel32.NewProc("Process32FirstW")
	procProcess32NextW            = modKernel32.NewProc("Process32NextW")
)

const (
	processQueryLimitedInformation = 0x1000
	th32csSnapProcess              = 0x00000002
)

// ProcessHit describes a live OS process whose executable lives inside a target folder.
type ProcessHit struct {
	PID     int
	ExePath string
}

type processEntry32W struct {
	Size            uint32
	CntUsage        uint32
	ProcessID       uint32
	DefaultHeapID   uintptr
	ModuleID        uint32
	CntThreads      uint32
	ParentProcessID uint32
	PriClassBase    int32
	Flags           uint32
	ExeFile         [260]uint16
}

// FindProcessesInDir returns every live process whose executable path is inside dir.
func FindProcessesInDir(dir string) []ProcessHit {
	cleanDir := strings.ToLower(filepath.Clean(dir))
	if cleanDir == "" {
		return nil
	}
	snap, _, _ := procCreateToolhelp32Snapshot.Call(th32csSnapProcess, 0)
	if snap == 0 || snap == ^uintptr(0) {
		return nil
	}
	defer syscall.CloseHandle(syscall.Handle(snap))

	var entry processEntry32W
	entry.Size = uint32(unsafe.Sizeof(entry))
	r, _, _ := procProcess32FirstW.Call(snap, uintptr(unsafe.Pointer(&entry)))
	if r == 0 {
		return nil
	}
	var hits []ProcessHit
	for {
		pid := int(entry.ProcessID)
		if pid > 0 {
			if exe, err := processExecutablePath(pid); err == nil && exe != "" {
				lowExe := strings.ToLower(filepath.Clean(exe))
				if lowExe == cleanDir || strings.HasPrefix(lowExe, cleanDir+string(filepath.Separator)) {
					hits = append(hits, ProcessHit{PID: pid, ExePath: exe})
				}
			}
		}
		r, _, _ = procProcess32NextW.Call(snap, uintptr(unsafe.Pointer(&entry)))
		if r == 0 {
			break
		}
	}
	return hits
}

func processExecutablePath(pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid pid %d", pid)
	}
	h, _, err := procOpenProcess.Call(processQueryLimitedInformation, 0, uintptr(pid))
	if h == 0 {
		return "", err
	}
	defer syscall.CloseHandle(syscall.Handle(h))

	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	r, _, err := procQueryFullProcessImageName.Call(
		h,
		0,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
	)
	if r == 0 {
		return "", err
	}
	return syscall.UTF16ToString(buf[:size]), nil
}
