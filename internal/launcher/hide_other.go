//go:build !windows

package launcher

import "os/exec"

func hideChildWindow(cmd *exec.Cmd) {}
