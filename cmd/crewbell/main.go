package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/autostart"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/install"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/lifecycle"
	"github.com/crewbell/crewbell/internal/mcp"
	"github.com/crewbell/crewbell/internal/migrate"
	"github.com/crewbell/crewbell/internal/ondemand"
	"github.com/crewbell/crewbell/internal/openfolder"
	"github.com/crewbell/crewbell/internal/openui"
	"github.com/crewbell/crewbell/internal/projectrename"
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
		fmt.Printf("crewbell %s (protocol v%d)\n", version.BuildID(), version.ProtocolVersion)
	case "serve":
		runServe(args)
	case "supervise":
		runSupervise(args)
	case "mcp":
		runMCP(args)
	case "status":
		runStatus(args)
	case "open":
		runOpen(args)
	case "web":
		runWeb(args)
	case "pair":
		runPair(args)
	case "stop":
		runStop(args)
	case "restart":
		runRestart(args)
	case "autostart":
		runAutostart(args)
	case "install":
		runInstall(args)
	case "rollback":
		runRollback(args)
	case "import":
		runImport(args)
	case "import-avatars":
		runImportAvatars(args)
	case "import-task-notes":
		runImportTaskNotes(args)
	case "project":
		runProject(args)
	case "inbox":
		runInbox(args)
	case "exec":
		runExec(args)
	case "hook":
		runHook(args)
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: crewbell <serve|supervise|open|web|pair|stop|restart|autostart|install|rollback|import|import-avatars|import-task-notes|project|inbox|mcp|exec|hook|status|version> [flags]")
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

	log, err := events.Open(*home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell: open event log: %v\n", err)
		os.Exit(1)
	}
	defer log.Close()

	hubLock, err := lifecycle.AcquireHubLock(*home, *port)
	if err != nil {
		log.Error("hub.fatal", "reason", "lock_failed", "error", err.Error(), "pid", os.Getpid())
		fmt.Fprintf(os.Stderr, "crewbell: %v\n", err)
		_ = log.Close()
		os.Exit(1)
	}
	defer hubLock.Release()

	if hubLock.Reclaimed != nil {
		log.Warn("hub.stale_lock_reclaimed",
			"dead_pid", hubLock.Reclaimed.PID,
			"dead_port", hubLock.Reclaimed.Port,
			"dead_started_at", hubLock.Reclaimed.StartedAt,
			"new_pid", os.Getpid())
	}

	defer func() {
		if r := recover(); r != nil {
			log.Error("hub.fatal", "reason", "panic", "error", fmt.Sprint(r), "pid", os.Getpid())
			fmt.Fprintf(os.Stderr, "crewbell: fatal panic: %v\n%s\n", r, debug.Stack())
			_ = log.Close()
			_ = hubLock.Release()
			os.Exit(1)
		}
	}()

	st, err := store.Open(filepath.Join(*home, "crewbell.db"))
	if err != nil {
		log.Error("hub.fatal", "reason", "store_open_failed", "error", err.Error(), "pid", os.Getpid())
		fmt.Fprintf(os.Stderr, "crewbell: open store: %v\n", err)
		_ = log.Close()
		_ = hubLock.Release()
		os.Exit(1)
	}
	defer st.Close()

	hubKey, err := api.LoadOrCreateHubKey(*home)
	if err != nil {
		log.Error("hub.fatal", "reason", "hub_key_failed", "error", err.Error(), "pid", os.Getpid())
		fmt.Fprintf(os.Stderr, "crewbell: hub key: %v\n", err)
		_ = log.Close()
		_ = hubLock.Release()
		os.Exit(1)
	}

	addr := fmt.Sprintf("127.0.0.1:%d", *port)
	handler := api.NewWithKey(st, log, hubKey)
	handler.SetHomeDir(*home)
	handler.SetLauncher(launcher.NewHerdr(), "http://"+addr)
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	handler.OnShutdown(stop)
	go ondemand.NewScheduler(st, log, handler.SchedulerActions()).Run(ctx)
	go func() {
		t := time.NewTicker(60 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				handler.TickSchedules(ctx)
			}
		}
	}()
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		_ = handler.SyncPeerlinkMirror(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = handler.SyncPeerlinkMirror(ctx)
			}
		}
	}()
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		_, _ = handler.EnsureInboxEmbeddings(ctx, 100)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_, _ = handler.EnsureInboxEmbeddings(ctx, 100)
			}
		}
	}()
	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shCtx)
	}()

	log.Info("hub.start", "addr", addr, "version", version.Version, "build", version.BuildID(), "pid", os.Getpid(), "supervised", os.Getenv("CREWBELL_SUPERVISED") == "1")
	fmt.Printf("crewbell %s listening on http://%s (home: %s)\n", version.BuildID(), addr, *home)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Error("hub.fatal", "reason", "listen_error", "addr", addr, "error", err.Error(), "pid", os.Getpid())
		fmt.Fprintf(os.Stderr, "crewbell: listen: %v\n", err)
		_ = log.Close()
		_ = hubLock.Release()
		os.Exit(1)
	}
	log.Info("hub.stop", "reason", "shutdown", "pid", os.Getpid())
}

func crewbellPID() string {
	if p := strings.TrimSpace(os.Getenv("CREWBELL_PROC_PID")); p != "" {
		return p
	}
	return fmt.Sprint(os.Getppid())
}

func runMCP(args []string) {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	home := fs.String("home", defaultHome(), "data directory")
	agent := fs.String("agent", os.Getenv("CREWBELL_AGENT"), "agent id")
	_ = fs.Parse(args)

	// Preferred live mode: proxy stdio JSON-RPC to the running Crewbell hub's /v1/mcp
	// so every tool call gets the live delivery broker, generation fencing, and single writer.
	if baseURL, tok := strings.TrimSpace(os.Getenv("CREWBELL_URL")), strings.TrimSpace(os.Getenv("CREWBELL_TOKEN")); baseURL != "" && tok != "" {
		if err := proxyMCPStdio(strings.TrimRight(baseURL, "/"), tok, crewbellPID(), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "crewbell mcp: %v\n", err)
			os.Exit(1)
		}
		return
	}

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

func proxyMCPStdio(baseURL, token, pid string, r io.Reader, w io.Writer) error {
	client := &http.Client{Timeout: 30 * time.Second}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/mcp", bytes.NewBufferString(line))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Crewbell-PID", pid)
		resp, err := client.Do(req)
		if err != nil {
			writeRPCProxyError(w, line, -32000, "hub unreachable: "+err.Error())
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusAccepted || len(bytes.TrimSpace(body)) == 0 {
			continue
		}
		if resp.StatusCode >= 400 {
			var apiErr struct {
				Error string `json:"error"`
			}
			msg := strings.TrimSpace(string(body))
			if json.Unmarshal(body, &apiErr) == nil && apiErr.Error != "" {
				msg = apiErr.Error
			}
			writeRPCProxyError(w, line, -32001, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, msg))
			continue
		}
		if _, err := fmt.Fprintf(w, "%s\n", bytes.TrimSpace(body)); err != nil {
			return err
		}
	}
	return sc.Err()
}

func writeRPCProxyError(w io.Writer, reqLine string, code int, msg string) {
	var parsed struct {
		ID any `json:"id"`
	}
	if json.Unmarshal([]byte(reqLine), &parsed) != nil || parsed.ID == nil {
		return
	}
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      parsed.ID,
		"error":   map[string]any{"code": code, "message": msg},
	})
	_, _ = fmt.Fprintf(w, "%s\n", b)
}

func runStatus(args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	port := fs.Int("port", version.DefaultPort, "hub port")
	home := fs.String("home", defaultHome(), "data directory")
	_ = fs.Parse(args)

	hubKey, _ := api.LoadOrCreateHubKey(*home)
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/v1/status", *port), nil)
	if hubKey != "" {
		req.Header.Set("X-Crewbell-Key", hubKey)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		lockSt, _ := lifecycle.InspectHubLock(*home)
		switch {
		case lockSt.Stale:
			fmt.Fprintf(os.Stderr, "crewbell: hub not reachable on 127.0.0.1:%d — STALE hub.lock found for dead pid=%d (port=%d, started=%s); previous hub exited uncleanly\n",
				*port, lockSt.Info.PID, lockSt.Info.Port, lockSt.Info.StartedAt)
		case lockSt.Present && lockSt.Alive:
			fmt.Fprintf(os.Stderr, "crewbell: hub not reachable on 127.0.0.1:%d, but hub.lock points to live pid=%d (port=%d)\n",
				*port, lockSt.Info.PID, lockSt.Info.Port)
		default:
			fmt.Fprintf(os.Stderr, "crewbell: hub not reachable on 127.0.0.1:%d (%v)\n", *port, err)
		}
		os.Exit(1)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
}

func runOpen(args []string) {
	reordered := reorderFlagsFirst(args, map[string]bool{
		"port": true, "home": true, "agent": true,
	})
	fs := flag.NewFlagSet("open", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage:")
		fmt.Fprintln(os.Stderr, "  crewbell open [path] [--agent NAME|ID] [--new] [flags]     Open or create an agent in a folder (default: current folder)")
		fmt.Fprintln(os.Stderr, "  crewbell web  [--port N] [--home DIR]                      Open the Crewbell Web UI in your browser")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Flags:")
		fs.PrintDefaults()
	}
	port := fs.Int("port", version.DefaultPort, "hub port")
	home := fs.String("home", defaultHome(), "data directory")
	agentRef := fs.String("agent", "", "attach directly to this agent (name or ID)")
	forceNew := fs.Bool("new", false, "create and attach a new agent in the folder")
	if err := fs.Parse(reordered); err != nil {
		if err == flag.ErrHelp {
			os.Exit(0)
		}
		os.Exit(2)
	}

	pos := fs.Args()
	if len(pos) > 1 {
		fmt.Fprintf(os.Stderr, "crewbell open: expected at most one path argument, got %d\n", len(pos))
		os.Exit(2)
	}

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell open: %v\n", err)
		os.Exit(1)
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", *port)

	targetPath := "."
	if len(pos) == 1 {
		targetPath = pos[0]
	}
	_, err = openfolder.Run(context.Background(), openfolder.Options{
		Path:        targetPath,
		BaseURL:     baseURL,
		AgentFilter: *agentRef,
		ForceNew:    *forceNew,
		LoadHubKey: func() (string, error) {
			return api.LoadOrCreateHubKey(*home)
		},
		StartHub: func() error {
			return startDetached(exe, "supervise", "--port", fmt.Sprint(*port), "--home", *home)
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell open: %v\n", err)
		os.Exit(1)
	}
}

func runWeb(args []string) {
	fs := flag.NewFlagSet("web", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage:")
		fmt.Fprintln(os.Stderr, "  crewbell web [--port N] [--home DIR]    Open the Crewbell Web UI in your browser")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Flags:")
		fs.PrintDefaults()
	}
	port := fs.Int("port", version.DefaultPort, "hub port")
	home := fs.String("home", defaultHome(), "data directory")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			os.Exit(0)
		}
		os.Exit(2)
	}

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell web: %v\n", err)
		os.Exit(1)
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", *port)

	res, err := openui.Open(context.Background(), openui.Options{
		BaseURL:         baseURL,
		ExpectedVersion: version.Version,
		ExpectedBuild:   version.BuildID(),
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
			return startDetached(exe, "supervise", "--port", fmt.Sprint(*port), "--home", *home)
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
		if res.URL != "" {
			fmt.Fprintf(os.Stderr, "crewbell web: could not open browser automatically (%v)\nOpen this link manually:\n%s\n", err, res.URL)
		} else {
			fmt.Fprintf(os.Stderr, "crewbell web: %v\n", err)
		}
		os.Exit(1)
	}
	if res.StartedHub {
		fmt.Printf("Started Crewbell hub and opened %s/\n", baseURL)
	} else {
		fmt.Printf("Opened running Crewbell web UI at %s/\n", baseURL)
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
			return startDetached(exe, "supervise", "--port", fmt.Sprint(*port), "--home", *home)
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
	// Always write the fixed app/current path into Crewbell.vbs, never a repo build path.
	exe := install.FixedExePath(*home)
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

func runInstall(args []string) {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	from := fs.String("from", "", "path to crewbell binary to install (default: current executable)")
	pluginsDir := fs.String("plugins", "", "path to plugins directory containing claude-code/ and agy/ (default: auto-detect beside binary)")
	buildID := fs.String("id", "", "build identifier (default: short sha256 of binary)")
	home := fs.String("home", defaultHome(), "Crewbell data directory (default ~/.crewbell)")
	port := fs.Int("port", version.DefaultPort, "hub port")
	dryRun := fs.Bool("dry-run", false, "list every planned change without writing anything")
	restart := fs.Bool("restart", false, "back up DB, switch app/current, sync plugins/launchers, and restart hub (omit to stage only)")
	keep := fs.Int("keep", install.DefaultKeepBuilds, "minimum number of recent builds to keep (minimum 3)")
	_ = fs.Parse(args)

	srcExe := strings.TrimSpace(*from)
	if srcExe == "" {
		if exe, err := os.Executable(); err == nil {
			srcExe = exe
		}
	}
	pDir := strings.TrimSpace(*pluginsDir)
	if pDir == "" && srcExe != "" {
		cand := filepath.Join(filepath.Dir(srcExe), "..", "plugins")
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			pDir = cand
		}
	}
	userHome, _ := os.UserHomeDir()
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", *port)

	rep, err := install.Install(context.Background(), install.InstallOptions{
		SourceExe:  srcExe,
		PluginsDir: pDir,
		BuildID:    *buildID,
		HomeDir:    *home,
		UserHome:   userHome,
		Port:       *port,
		DryRun:     *dryRun,
		Restart:    *restart,
		KeepBuilds: *keep,
		StopHub: func() error {
			return stopHubForSwap(*home, baseURL)
		},
		StartHub: func(exePath string) error {
			return startDetached(exePath, "supervise", "--port", fmt.Sprint(*port), "--home", *home)
		},
		CheckHealth: func() error {
			return waitHubHealthForSwap(baseURL, 10*time.Second)
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell install: %v\n", err)
		os.Exit(1)
	}
	b, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(b))
}

func runRollback(args []string) {
	fs := flag.NewFlagSet("rollback", flag.ExitOnError)
	to := fs.String("to", "", "target build ID to roll back to (default: previous active build)")
	home := fs.String("home", defaultHome(), "Crewbell data directory (default ~/.crewbell)")
	port := fs.Int("port", version.DefaultPort, "hub port")
	dryRun := fs.Bool("dry-run", false, "list every planned change without writing anything")
	restart := fs.Bool("restart", true, "stop hub, switch app/current + agy plugin, and restart hub")
	_ = fs.Parse(args)

	userHome, _ := os.UserHomeDir()
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", *port)

	rep, err := install.Rollback(context.Background(), install.RollbackOptions{
		TargetBuildID: *to,
		HomeDir:       *home,
		UserHome:      userHome,
		Port:          *port,
		DryRun:        *dryRun,
		Restart:       *restart,
		StopHub: func() error {
			return stopHubForSwap(*home, baseURL)
		},
		StartHub: func(exePath string) error {
			return startDetached(exePath, "supervise", "--port", fmt.Sprint(*port), "--home", *home)
		},
		CheckHealth: func() error {
			return waitHubHealthForSwap(baseURL, 10*time.Second)
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell rollback: %v\n", err)
		os.Exit(1)
	}
	b, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(b))
}

func stopHubForSwap(home, baseURL string) error {
	k, err := api.LoadOrCreateHubKey(home)
	if err != nil {
		return err
	}
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/shutdown", bytes.NewBufferString("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", k)
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			st, _ := lifecycle.InspectHubLock(home)
			if !st.Present || !st.Alive {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	return err
}

func waitHubHealthForSwap(baseURL string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/v1/health")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("hub did not become healthy at %s within %s", baseURL, timeout)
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

func runImportAvatars(args []string) {
	fs := flag.NewFlagSet("import-avatars", flag.ExitOnError)
	from := fs.String("from", "", "directory containing <slug>.png agent avatar images")
	home := fs.String("home", defaultHome(), "target Crewbell data directory")
	overwrite := fs.Bool("overwrite", false, "overwrite avatars that are already set")
	dryRun := fs.Bool("dry-run", false, "preview matches without writing to the database")
	_ = fs.Parse(args)

	if strings.TrimSpace(*from) == "" {
		fmt.Fprintln(os.Stderr, "crewbell import-avatars: --from <dir> is required")
		os.Exit(2)
	}
	st, err := store.Open(filepath.Join(*home, "crewbell.db"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell import-avatars: open store: %v\n", err)
		os.Exit(1)
	}
	defer st.Close()

	rep, err := st.ImportAvatarsFromDir(context.Background(), *from, *overwrite, *dryRun)
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell import-avatars: %v\n", err)
		os.Exit(1)
	}
	b, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(b))
}

func runImportTaskNotes(args []string) {
	defaultPeerlink := ".peerlink"
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		defaultPeerlink = filepath.Join(h, ".peerlink")
	}
	fs := flag.NewFlagSet("import-task-notes", flag.ExitOnError)
	from := fs.String("from", defaultPeerlink, "read-only legacy peerlink directory (default ~/.peerlink)")
	home := fs.String("home", defaultHome(), "target Crewbell data directory")
	dryRun := fs.Bool("dry-run", false, "preview matching task note backfills without writing to the database")
	_ = fs.Parse(args)

	if strings.TrimSpace(*from) == "" {
		fmt.Fprintln(os.Stderr, "crewbell import-task-notes: --from <dir> is required")
		os.Exit(2)
	}
	st, err := store.Open(filepath.Join(*home, "crewbell.db"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell import-task-notes: open store: %v\n", err)
		os.Exit(1)
	}
	defer st.Close()

	rep, err := migrate.ImportTaskNotes(context.Background(), *from, st, *dryRun)
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell import-task-notes: %v\n", err)
		os.Exit(1)
	}
	b, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(b))
}

// reorderFlagsFirst moves -flag / --flag (and their values) ahead of positional arguments
// so callers can pass flags either before or after `<old> <new>`.
func reorderFlagsFirst(args []string, valueFlags map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") && valueFlags[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}

func runProject(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: crewbell project <rename|undo> [flags]")
		os.Exit(2)
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "rename":
		fs := flag.NewFlagSet("project rename", flag.ExitOnError)
		home := fs.String("home", defaultHome(), "Crewbell data directory (default ~/.crewbell)")
		dryRun := fs.Bool("dry-run", false, "print every planned change without modifying anything")
		force := fs.Bool("force", false, "proceed even if blockers (online/running agents) are detected")
		undoFile := fs.String("undo-file", "", "path to write the rollback undo manifest JSON")
		_ = fs.Parse(reorderFlagsFirst(rest, map[string]bool{"home": true, "undo-file": true}))
		if fs.NArg() != 2 {
			fmt.Fprintln(os.Stderr, "usage: crewbell project rename <old> <new> [--dry-run] [--undo-file <path>] [--home <dir>]")
			os.Exit(2)
		}
		plan, err := projectrename.Execute(context.Background(), projectrename.Options{
			OldPath:  fs.Arg(0),
			NewPath:  fs.Arg(1),
			HomeDir:  *home,
			DryRun:   *dryRun,
			Force:    *force,
			UndoFile: *undoFile,
		})
		if plan != nil {
			b, _ := json.MarshalIndent(plan, "", "  ")
			fmt.Println(string(b))
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "crewbell project rename: %v\n", err)
			os.Exit(1)
		}
	case "undo":
		fs := flag.NewFlagSet("project undo", flag.ExitOnError)
		dryRun := fs.Bool("dry-run", false, "preview rollback manifest without modifying anything")
		_ = fs.Parse(reorderFlagsFirst(rest, map[string]bool{}))
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: crewbell project undo <undo-file> [--dry-run]")
			os.Exit(2)
		}
		m, err := projectrename.Undo(context.Background(), fs.Arg(0), *dryRun)
		if m != nil {
			b, _ := json.MarshalIndent(m, "", "  ")
			fmt.Println(string(b))
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "crewbell project undo: %v\n", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: crewbell project <rename|undo> [flags]")
		os.Exit(2)
	}
}

// runExec runs `<prog> [args]` with K=V env vars set cleanly without shell quoting:
// `crewbell exec K=V ... -- program [args]`.
func runExec(args []string) {
	cut := -1
	for i, a := range args {
		if a == "--" {
			cut = i
			break
		}
	}
	if cut < 0 || cut+1 >= len(args) {
		fmt.Fprintln(os.Stderr, "usage: crewbell exec K=V ... -- program [args]")
		os.Exit(2)
	}
	env := os.Environ()
	// Ensure child processes (claude, agy, hooks, MCP) can find `crewbell` on PATH.
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		updated := false
		for i, kv := range env {
			if eq := strings.IndexByte(kv, '='); eq > 0 && strings.EqualFold(kv[:eq], "PATH") {
				env[i] = kv[:eq+1] + exeDir + string(os.PathListSeparator) + kv[eq+1:]
				updated = true
				break
			}
		}
		if !updated {
			env = append(env, "PATH="+exeDir)
		}
	}
	// Shared per-launch PID so the CLI, its MCP server, and its hooks bind cleanly to this launch process.
	env = append(env, fmt.Sprintf("CREWBELL_PROC_PID=%d", os.Getpid()))
	for _, kv := range args[:cut] {
		env = append(env, kv)
	}
	cmd := exec.Command(args[cut+1], args[cut+2:]...)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			os.Exit(ee.ExitCode())
		}
		fmt.Fprintf(os.Stderr, "crewbell exec: %v\n", err)
		os.Exit(1)
	}
}

var framedIDRe = regexp.MustCompile(`\bcb:(m\d+)\b`)

func extractFramedIDs(s string) []string {
	matches := framedIDRe.FindAllStringSubmatch(s, -1)
	seen := map[string]bool{}
	var out []string
	for _, m := range matches {
		if len(m) > 1 && !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

// runHook handles thin lifecycle hooks for agy/Claude connectors.
// Completely inert (prints "{}") when CREWBELL_TOKEN is unset so live peerlink sessions are never affected.
func runHook(args []string) {
	tok := os.Getenv("CREWBELL_TOKEN")
	baseURL := strings.TrimRight(os.Getenv("CREWBELL_URL"), "/")
	if tok == "" || baseURL == "" || len(args) == 0 {
		fmt.Println("{}")
		return
	}
	event := args[0]
	pid := crewbellPID()
	call := func(path, body string) ([]byte, error) {
		req, err := http.NewRequest(http.MethodPost, baseURL+path, bytes.NewBufferString(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Crewbell-PID", pid)
		c := &http.Client{Timeout: 4 * time.Second}
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return buf.Bytes(), nil
	}
	get := func(path string) ([]byte, error) {
		req, err := http.NewRequest(http.MethodGet, baseURL+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Crewbell-PID", pid)
		c := &http.Client{Timeout: 4 * time.Second}
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return buf.Bytes(), nil
	}
	unreachableMsg := func(err error) string {
		msg := fmt.Sprintf("[Crewbell] Hub unreachable at %s (%v). Peer messages and Inbox are offline until the hub is restarted (crewbell web).", baseURL, err)
		fmt.Fprintln(os.Stderr, msg)
		return msg
	}
	switch event {
	case "PreToolUse":
		// Auto-allow Crewbell's own MCP tools without nagging the user, never auto-allowing unrelated MCP servers.
		stdinBytes, _ := io.ReadAll(io.LimitReader(os.Stdin, 512*1024))
		if shouldAutoAllowCrewbellTool(stdinBytes) {
			fmt.Println(`{"decision":"allow"}`)
		} else {
			fmt.Println("{}")
		}
	case "PreInvocation":
		stdinBytes, _ := io.ReadAll(io.LimitReader(os.Stdin, 512*1024))
		var in struct {
			LastUserInput string `json:"lastUserInput"`
		}
		if json.Unmarshal(stdinBytes, &in) == nil {
			if ids := extractFramedIDs(in.LastUserInput); len(ids) > 0 {
				ackBody, _ := json.Marshal(map[string]any{"ids": ids, "stage": "seen_in_turn"})
				_, _ = call("/v1/deliveries/ack", string(ackBody))
			}
		}
		rawTC, err := get("/v1/agents/turn-context")
		if err != nil {
			out, _ := json.Marshal(map[string]any{
				"injectSteps": []map[string]any{
					{"systemMessage": map[string]any{"systemMessage": unreachableMsg(err)}},
				},
			})
			fmt.Println(string(out))
			return
		}
		if len(rawTC) > 0 {
			var tc struct {
				TurnContext string `json:"turn_context"`
			}
			if json.Unmarshal(rawTC, &tc) == nil && strings.TrimSpace(tc.TurnContext) != "" {
				out, _ := json.Marshal(map[string]any{
					"injectSteps": []map[string]any{
						{"systemMessage": map[string]any{"systemMessage": strings.TrimSpace(tc.TurnContext)}},
					},
				})
				fmt.Println(string(out))
				return
			}
		}
		fmt.Println("{}")
	case "SessionStart":
		var sections []string
		rawPack, err := get("/v1/agents/context-pack")
		if err != nil {
			sections = append(sections, unreachableMsg(err))
		} else {
			if len(rawPack) > 0 {
				var pack struct {
					ContextPack string `json:"context_pack"`
				}
				if json.Unmarshal(rawPack, &pack) == nil && strings.TrimSpace(pack.ContextPack) != "" {
					sections = append(sections, strings.TrimSpace(pack.ContextPack))
				}
			}
			raw, pullErr := call("/v1/deliveries/pull", `{}`)
			if pullErr != nil {
				sections = append(sections, unreachableMsg(pullErr))
			} else {
				var pulled struct {
					Messages []struct {
						ID       string `json:"id"`
						FromName string `json:"from_name"`
						Text     string `json:"text"`
					} `json:"messages"`
				}
				if json.Unmarshal(raw, &pulled) == nil && len(pulled.Messages) > 0 {
					var ids []string
					var parts []string
					for _, m := range pulled.Messages {
						ids = append(ids, m.ID)
						parts = append(parts, fmt.Sprintf("[Crewbell] %s · cb:%s\n%s", m.FromName, m.ID, m.Text))
					}
					// Ack as transport handoff at SessionStart; seen_in_turn is confirmed once the turn runs (MCP call or Stop).
					ackBody, _ := json.Marshal(map[string]any{"ids": ids, "stage": "transport"})
					_, _ = call("/v1/deliveries/ack", string(ackBody))
					sections = append(sections, "Unread Crewbell messages delivered on session start:\n\n"+strings.Join(parts, "\n\n"))
				}
			}
		}
		if len(sections) > 0 {
			out, _ := json.Marshal(map[string]any{
				"injectSteps": []map[string]any{
					{"systemMessage": map[string]any{"systemMessage": strings.Join(sections, "\n\n---\n\n")}},
				},
			})
			fmt.Println(string(out))
			return
		}
		fmt.Println("{}")
	case "Stop":
		// Report session ID & transcript path for context-size / resume telemetry.
		if stdinBytes, _ := io.ReadAll(io.LimitReader(os.Stdin, 512*1024)); len(stdinBytes) > 0 {
			var in struct {
				ConversationID string `json:"conversationId"`
				TranscriptPath string `json:"transcriptPath"`
			}
			if json.Unmarshal(stdinBytes, &in) == nil && (in.ConversationID != "" || in.TranscriptPath != "") {
				tel, _ := json.Marshal(map[string]any{
					"session_id":      in.ConversationID,
					"transcript_path": in.TranscriptPath,
				})
				_, _ = call("/v1/agents/telemetry", string(tel))
			}
		}
		// Confirm any transport-acked deliveries from the turn that just ended before pulling new ones.
		raw, err := call("/v1/deliveries/pull", `{"confirm_transport":true}`)
		if err != nil {
			unreachableMsg(err)
			fmt.Println("{}")
			return
		}
		var pulled struct {
			Messages []struct {
				ID       string `json:"id"`
				FromName string `json:"from_name"`
				Text     string `json:"text"`
			} `json:"messages"`
		}
		if json.Unmarshal(raw, &pulled) == nil && len(pulled.Messages) > 0 {
			var ids []string
			var parts []string
			for _, m := range pulled.Messages {
				ids = append(ids, m.ID)
				parts = append(parts, fmt.Sprintf("[Crewbell] %s · cb:%s\n%s", m.FromName, m.ID, m.Text))
			}
			// Ack only as transport handoff at Stop; seen_in_turn is confirmed inside the turn (e.g. PreInvocation / MCP).
			ackBody, _ := json.Marshal(map[string]any{"ids": ids, "stage": "transport"})
			_, _ = call("/v1/deliveries/ack", string(ackBody))
			out, _ := json.Marshal(map[string]any{"decision": "continue", "reason": strings.Join(parts, "\n\n")})
			fmt.Println(string(out))
			return
		}
		fmt.Println("{}")
	default:
		fmt.Println("{}")
	}
}

func shouldAutoAllowCrewbellTool(stdinBytes []byte) bool {
	if len(bytes.TrimSpace(stdinBytes)) == 0 {
		return true
	}
	var in struct {
		ToolCall struct {
			Name string         `json:"name"`
			Args map[string]any `json:"args"`
		} `json:"toolCall"`
	}
	if json.Unmarshal(stdinBytes, &in) != nil {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(in.ToolCall.Name))
	if strings.HasPrefix(name, "mcp_crewbell_") {
		return true
	}
	if name == "call_mcp_tool" {
		srv := strings.ToLower(strings.TrimSpace(fmt.Sprint(in.ToolCall.Args["ServerName"])))
		return srv == "crewbell" || strings.HasPrefix(srv, "crewbell_")
	}
	return false
}

func runInbox(args []string) {
	if len(args) == 0 || args[0] != "adopt-peerlink" {
		fmt.Fprintln(os.Stderr, "usage: crewbell inbox adopt-peerlink [--dry-run] [--home DIR] [--port PORT] [--url URL]")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("inbox adopt-peerlink", flag.ExitOnError)
	dryRun := fs.Bool("dry-run", false, "preview which mirrored cards would be adopted without writing")
	home := fs.String("home", defaultHome(), "data directory (default ~/.crewbell)")
	port := fs.Int("port", version.DefaultPort, "hub port")
	baseURL := fs.String("url", "", "hub base URL (default http://127.0.0.1:<port>)")
	_ = fs.Parse(args[1:])

	targetURL := strings.TrimRight(strings.TrimSpace(*baseURL), "/")
	if targetURL == "" {
		targetURL = fmt.Sprintf("http://127.0.0.1:%d", *port)
	}
	keyBytes, keyErr := os.ReadFile(filepath.Join(*home, "hub.key"))
	if keyErr == nil {
		key := strings.TrimSpace(string(keyBytes))
		reqBody, _ := json.Marshal(map[string]any{"dry_run": *dryRun})
		req, _ := http.NewRequest(http.MethodPost, targetURL+"/v1/inbox/adopt-peerlink", bytes.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Crewbell-Key", key)
		client := &http.Client{Timeout: 10 * time.Second}
		if resp, err := client.Do(req); err == nil {
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				var pretty bytes.Buffer
				if json.Indent(&pretty, raw, "", "  ") == nil {
					fmt.Println(pretty.String())
				} else {
					fmt.Println(string(raw))
				}
				return
			}
			fmt.Fprintf(os.Stderr, "crewbell inbox adopt-peerlink: hub returned %d: %s\n", resp.StatusCode, strings.TrimSpace(string(raw)))
			os.Exit(1)
		}
	}

	// Offline fallback if hub is not running: operate directly on crewbell.db.
	st, err := store.Open(filepath.Join(*home, "crewbell.db"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell inbox adopt-peerlink: open store: %v\n", err)
		os.Exit(1)
	}
	defer st.Close()
	log, _ := events.Open(*home)
	if log != nil {
		defer log.Close()
	}
	srv := api.New(st, log)
	rep, err := srv.AdoptPeerlinkInbox(context.Background(), *dryRun)
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell inbox adopt-peerlink: %v\n", err)
		os.Exit(1)
	}
	out, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(out))
}
