//go:build !windows

package ondemand

import "os/exec"

func hideChildWindow(cmd *exec.Cmd) {}
