//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

func detachCmd(cmd *exec.Cmd) {
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func hideChildWindow(_ *exec.Cmd) {}

func startDetached(exe string, args ...string) error {
	cmd := exec.Command(exe, args...)
	detachCmd(cmd)
	return cmd.Start()
}
