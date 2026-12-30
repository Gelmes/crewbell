//go:build !windows

package projectrename

import "os/exec"

func hideChildWindow(cmd *exec.Cmd) {}
