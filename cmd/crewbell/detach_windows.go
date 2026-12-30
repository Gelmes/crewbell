//go:build windows

package main

import (
	"errors"
	"os/exec"
	"syscall"
)

const (
	createBreakawayFromJob = 0x01000000
	createNoWindow         = 0x08000000
)

func detachCmd(cmd *exec.Cmd) {
	detachCmdWithBreakaway(cmd, true)
}

func detachCmdWithBreakaway(cmd *exec.Cmd, breakaway bool) {
	// Never combine DETACHED_PROCESS (0x08) with CREATE_NO_WINDOW (0x08000000):
	// Windows ignores CREATE_NO_WINDOW when DETACHED_PROCESS is also set, leaving the
	// child console-less so every console subcommand it spawns opens a visible terminal window.
	flags := uint32(syscall.CREATE_NEW_PROCESS_GROUP | createNoWindow)
	if breakaway {
		flags |= createBreakawayFromJob
	}
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: flags,
	}
}

func hideChildWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}

// startDetached launches exe in a new process group with no inherited console or stdio,
// requesting CREATE_BREAKAWAY_FROM_JOB so parent shell/runner job objects do not kill it.
// If the parent job object forbids breakaway (ERROR_ACCESS_DENIED), it retries without the flag.
func startDetached(exe string, args ...string) error {
	cmd := exec.Command(exe, args...)
	detachCmdWithBreakaway(cmd, true)
	err := cmd.Start()
	if err != nil && errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
		retry := exec.Command(exe, args...)
		detachCmdWithBreakaway(retry, false)
		return retry.Start()
	}
	return err
}
