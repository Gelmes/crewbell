//go:build windows

package schedules

import (
	"context"
	"os/exec"
	"strings"
	"syscall"
)

const createNoWindow = 0x08000000

func buildGateCommand(ctx context.Context, cmdStr string) *exec.Cmd {
	c := exec.CommandContext(ctx, "cmd")
	// Set SysProcAttr.CmdLine directly with /S /C "<cmd>" so Go's argv escaper
	// does NOT turn inner quotes into \" (which breaks cmd /c "..." and powershell -Command "...").
	c.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       `cmd /S /C "` + cmdStr + `"`,
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
	return c
}

func isGateCommandNotFoundExit(code int, out string) bool {
	if code == 9009 {
		return true
	}
	// cmd /S /C returns exit code 1 (not 9009) for an unrecognized command or missing exe path on Windows,
	// with standard cmd.exe messages on stderr.
	low := strings.ToLower(out)
	return strings.Contains(low, "is not recognized as an internal or external command") ||
		strings.Contains(low, "cannot find the path")
}
