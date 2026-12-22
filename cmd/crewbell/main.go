package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/autostart"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/lifecycle"
	"github.com/crewbell/crewbell/internal/mcp"
	"github.com/crewbell/crewbell/internal/migrate"
	"github.com/crewbell/crewbell/internal/openui"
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
	case "open", "web":
		runOpen(args)
	case "stop":
		runStop(args)
	case "restart":
		runRestart(args)
	case "autostart":
		runAutostart(args)
	case "import":
		runImport(args)
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: crewbell <serve|open|web|stop|restart|autostart|import|mcp|status|version> [flags]")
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

	hubKey, err := api.LoadOrCreateHubKey(*home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell: hub key: %v\n", err)
		os.Exit(1)
	}

	addr := fmt.Sprintf("127.0.0.1:%d", *port)
	handler := api.NewWithKey(st, log, hubKey)
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	handler.OnShutdown(stop)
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

func runOpen(args []string) {
	fs := flag.NewFlagSet("open", flag.ExitOnError)
	port := fs.Int("port", version.DefaultPort, "hub port")
	home := fs.String("home", defaultHome(), "data directory")
	_ = fs.Parse(args)

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell open: %v\n", err)
		os.Exit(1)
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", *port)
	res, err := openui.Open(context.Background(), openui.Options{
		BaseURL:         baseURL,
		ExpectedVersion: version.Version,
		StopOldHub: func() error {
			k, err := api.LoadOrCreateHubKey(*home)
			if err != nil {
				return err
			}
			req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/shutdown", bytes.NewBufferString("{}"))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Crewbell-Key", k)
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
			return err
		},
		StartHub: func() error {
			cmd := exec.Command(exe, "serve", "--port", fmt.Sprint(*port), "--home", *home)
			return cmd.Start()
		},
		MintLoginURL: func() (string, error) {
			k, err := api.LoadOrCreateHubKey(*home)
			if err != nil {
				return "", err
			}
			req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/auth/link", bytes.NewBufferString("{}"))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Crewbell-Key", k)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return "", err
			}
			defer resp.Body.Close()
			var out struct {
				Path string `json:"path"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Path == "" {
				return "", fmt.Errorf("no login path")
			}
			return baseURL + out.Path, nil
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell open: %v\n", err)
		os.Exit(1)
	}
	if res.StartedHub {
		fmt.Printf("Started Crewbell hub and opened %s\n", res.URL)
	} else {
		fmt.Printf("Opened running Crewbell web UI at %s\n", res.URL)
	}
}

func runStop(args []string) {
	fs := flag.NewFlagSet("stop", flag.ExitOnError)
	port := fs.Int("port", version.DefaultPort, "hub port")
	home := fs.String("home", defaultHome(), "data directory")
	_ = fs.Parse(args)

	hubKey, _ := api.LoadOrCreateHubKey(*home)
	res, err := lifecycle.Stop(context.Background(), lifecycle.Options{
		BaseURL: fmt.Sprintf("http://127.0.0.1:%d", *port),
		HubKey:  hubKey,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell stop: %v\n", err)
		os.Exit(1)
	}
	if !res.WasRunning {
		fmt.Printf("Crewbell hub is not running on 127.0.0.1:%d\n", *port)
		return
	}
	fmt.Printf("Stopped Crewbell hub on 127.0.0.1:%d\n", *port)
}

func runRestart(args []string) {
	fs := flag.NewFlagSet("restart", flag.ExitOnError)
	port := fs.Int("port", version.DefaultPort, "hub port")
	home := fs.String("home", defaultHome(), "data directory")
	_ = fs.Parse(args)

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell restart: %v\n", err)
		os.Exit(1)
	}
	hubKey, _ := api.LoadOrCreateHubKey(*home)
	res, err := lifecycle.Restart(context.Background(), lifecycle.Options{
		BaseURL: fmt.Sprintf("http://127.0.0.1:%d", *port),
		HubKey:  hubKey,
		StartHub: func() error {
			cmd := exec.Command(exe, "serve", "--port", fmt.Sprint(*port), "--home", *home)
			return cmd.Start()
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell restart: %v\n", err)
		os.Exit(1)
	}
	if res.WasRunning {
		fmt.Printf("Restarted Crewbell hub on 127.0.0.1:%d\n", *port)
	} else {
		fmt.Printf("Started Crewbell hub on 127.0.0.1:%d\n", *port)
	}
}

func runAutostart(args []string) {
	fs := flag.NewFlagSet("autostart", flag.ExitOnError)
	port := fs.Int("port", version.DefaultPort, "hub port")
	home := fs.String("home", defaultHome(), "data directory")
	_ = fs.Parse(args)

	action := "status"
	if fs.NArg() > 0 {
		action = fs.Arg(0)
	}
	exe, _ := os.Executable()
	opts := autostart.Options{ExePath: exe, DataDir: *home, Port: *port}
	switch action {
	case "install":
		p, err := autostart.Install(opts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "crewbell autostart install: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Installed login service: %s\n", p)
	case "uninstall":
		p, err := autostart.Uninstall(opts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "crewbell autostart uninstall: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Removed login service: %s\n", p)
	default:
		ok, p, err := autostart.Installed(opts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "crewbell autostart status: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("autostart installed=%v (%s)\n", ok, p)
	}
}

func runImport(args []string) {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	from := fs.String("from", "", "path to legacy peerlink v0.9 state directory (read-only)")
	home := fs.String("home", defaultHome(), "target Crewbell data directory")
	dryRun := fs.Bool("dry-run", false, "inspect legacy state without writing")
	_ = fs.Parse(args)

	if *from == "" {
		fmt.Fprintln(os.Stderr, "crewbell import: --from <dir> is required")
		os.Exit(2)
	}
	var st *store.Store
	if !*dryRun {
		var err error
		st, err = store.Open(filepath.Join(*home, "crewbell.db"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "crewbell import: open store: %v\n", err)
			os.Exit(1)
		}
		defer st.Close()
	}
	rep, err := migrate.ImportV09(context.Background(), *from, st, *dryRun)
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell import: %v\n", err)
		os.Exit(1)
	}
	b, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(b))
}
