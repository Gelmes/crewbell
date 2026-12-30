//go:build windows

package schedules

import (
	"context"
	"os/exec"
	"syscall"
)

func buildGateCommand(ctx context.Context, cmdStr string) *exec.Cmd {
	c := exec.CommandContext(ctx, "cmd")
	// Set SysProcAttr.CmdLine directly with /S /C "<cmd>" so Go's argv escaper
	// does NOT turn inner quotes into \" (which breaks cmd /c "..." and powershell -Command "...").
	c.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: `cmd /S /C "` + cmdStr + `"`,
	}
	return c
}
