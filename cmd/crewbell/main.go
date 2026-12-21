package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/mcp"
	"github.com/crewbell/crewbell/internal/store"
	"github.com/crewbell/crewbell/internal/version"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]
	switch sub {
	case "version":
		fmt.Printf("crewbell %s (protocol v%d)\n", version.Version, version.ProtocolVersion)
	case "serve":
		runServe(args)
	case "mcp":
		runMCP(args)
	case "status":
		runStatus(args)
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: crewbell <serve|mcp|status|version> [flags]")
}

func defaultHome() string {
	if env := os.Getenv("CREWBELL_HOME"); env != "" {
		return env
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return version.DefaultDataDirName
	}
	return filepath.Join(h, version.DefaultDataDirName)
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	port := fs.Int("port", version.DefaultPort, "localhost port to listen on")
	home := fs.String("home", defaultHome(), "data directory (default ~/.crewbell)")
	_ = fs.Parse(args)

	st, err := store.Open(filepath.Join(*home, "crewbell.db"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell: open store: %v\n", err)
		os.Exit(1)
	}
	defer st.Close()

	log, err := events.Open(*home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell: open event log: %v\n", err)
		os.Exit(1)
	}
	defer log.Close()

	addr := fmt.Sprintf("127.0.0.1:%d", *port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           api.New(st, log),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shCtx)
	}()

	log.Info("hub.start", "addr", addr, "version", version.Version)
	fmt.Printf("crewbell %s listening on http://%s (home: %s)\n", version.Version, addr, *home)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "crewbell: listen: %v\n", err)
		os.Exit(1)
	}
	log.Info("hub.stop")
}

func runMCP(args []string) {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	home := fs.String("home", defaultHome(), "data directory")
	agent := fs.String("agent", os.Getenv("CREWBELL_AGENT"), "agent id")
	_ = fs.Parse(args)

	st, err := store.Open(filepath.Join(*home, "crewbell.db"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell mcp: open store: %v\n", err)
		os.Exit(1)
	}
	defer st.Close()

	if err := mcp.New(st).ServeStdio(context.Background(), *agent, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "crewbell mcp: %v\n", err)
		os.Exit(1)
	}
}

func runStatus(args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	port := fs.Int("port", version.DefaultPort, "hub port")
	_ = fs.Parse(args)

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/v1/status", *port))
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell: hub not reachable on 127.0.0.1:%d (%v)\n", *port, err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
}
