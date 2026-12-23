package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/crewbell/crewbell/internal/lifecycle"
	"github.com/crewbell/crewbell/internal/version"
)

func runSupervise(args []string) {
	fs := flag.NewFlagSet("supervise", flag.ExitOnError)
	port := fs.Int("port", version.DefaultPort, "localhost port to listen on")
	home := fs.String("home", defaultHome(), "data directory (default ~/.crewbell)")
	_ = fs.Parse(args)

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell supervise: %v\n", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err = lifecycle.Supervise(ctx, lifecycle.SuperviseOptions{
		Home:    *home,
		Port:    *port,
		ExePath: exe,
		ConfigureCmd: func(cmd *exec.Cmd) {
			hideChildWindow(cmd)
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell supervise: %v\n", err)
		os.Exit(1)
	}
}
