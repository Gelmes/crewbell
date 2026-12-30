//go:build !windows

package schedules

import (
	"context"
	"os/exec"
)

func buildGateCommand(ctx context.Context, cmdStr string) *exec.Cmd {
	return exec.CommandContext(ctx, "sh", "-c", cmdStr)
}

func isGateCommandNotFoundExit(code int, _ string) bool {
	return code == 127
}
