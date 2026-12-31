package launcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	// ErrTerminalNotReady indicates the terminal never reached idle/done before timeout or exited;
	// no text was typed, so retrying once ready is safe.
	ErrTerminalNotReady = errors.New("terminal not ready")
	// ErrTerminalBlocked indicates the terminal reported a blocked state (e.g. startup dialog);
	// no text was typed.
	ErrTerminalBlocked = errors.New("terminal blocked")
	// ErrTerminalNotFound indicates the terminal no longer exists (e.g. `hc get` returned not_found).
	ErrTerminalNotFound = errors.New("terminal not found")
	// ErrSendUncertain indicates `hc send` ran and failed/timed out after readiness, so it is unknown
	// whether text was already typed into the terminal; callers must NOT blindly retry.
	ErrSendUncertain = errors.New("terminal send outcome uncertain")
	// ErrTerminalNameTaken indicates a terminal with this agent's name already exists in the backend.
	ErrTerminalNameTaken = errors.New("terminal name already taken")
	// ErrConversationNotFound indicates the CLI itself explicitly reported that the requested
	// saved conversation does not exist (never returned for hc spawn/folder/server errors).
	ErrConversationNotFound = errors.New("conversation not found")
)

// Spec describes an approved agent launch.
type Spec struct {
	SpawnID        string
	AgentID        string
	Name           string
	Space          string
	Dir            string
	CLIKind        string // "claude", "agy", or "mcp"
	Token          string
	BaseURL        string
	CrewbellEx     string // path to crewbell binary (for `crewbell exec`)
	ResumeID       string
	Model          string
	Effort         string
	PermissionMode string // "ask" (default) or "full_auto"
}

// Handle identifies a launched terminal/process.
type Handle struct {
	Backend     string   `json:"backend"`
	TerminalRef string   `json:"terminal_ref,omitempty"`
	Command     []string `json:"command,omitempty"`
}

// Backend is a pluggable terminal/process launcher (herdr, tmux, test recorder, etc.).
type Backend interface {
	Name() string
	Available() bool
	Launch(ctx context.Context, sp Spec) (Handle, error)
}

// TerminalInfo holds live metadata from the terminal backend (`hc get`).
type TerminalInfo struct {
	State     string            `json:"state"`
	Status    string            `json:"status"`               // idle | working | done | blocked | ""
	StatusMsg string            `json:"status_msg,omitempty"` // e.g. "1 shell still running"
	Cwd       string            `json:"cwd,omitempty"`
	Argv      []string          `json:"argv,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
	Turn      int               `json:"turn"`
	PID       int               `json:"pid"`
}

var shellStillRunningRe = regexp.MustCompile(`(?i)^\d+ shells? still running$`)

// IsShellStillRunningReady reports whether a terminal's reported status means the agent's
// turn is finished and only background shell(s) remain running (e.g. hc status state="working",
// msg="1 shell still running"). Such a terminal is ready to receive a message.
func IsShellStillRunningReady(status, msg string) bool {
	if !strings.EqualFold(strings.TrimSpace(status), "working") {
		return false
	}
	return shellStillRunningRe.MatchString(strings.TrimSpace(msg))
}

// Waker is an optional interface implemented by launchers that can nudge an idle terminal.
type Waker interface {
	Send(ctx context.Context, terminalRef, text string) error
}

// ReadyWaker is an optional interface implemented by launchers that can separate waiting for
// readiness from typing, so callers can re-check delivery state right before typing.
type ReadyWaker interface {
	Waker
	WaitReady(ctx context.Context, terminalRef string) (string, error)
	SendReady(ctx context.Context, terminalRef, readyState, text string) error
}

// Controller is an optional interface for reading, sending keys, inspecting, and stopping terminals.
type Controller interface {
	Waker
	Read(ctx context.Context, terminalRef string) (string, error)
	Keys(ctx context.Context, terminalRef string, keys ...string) error
	Stop(ctx context.Context, terminalRef string) error
	Inspect(ctx context.Context, terminalRef string) (TerminalInfo, error)
}

// TerminalFinder is an optional interface for looking up an existing terminal by agent name
// (used to adopt an already-running terminal when Launch reports ErrTerminalNameTaken).
type TerminalFinder interface {
	FindByName(ctx context.Context, name string) (TerminalInfo, string, error)
}

// HerdrBackend launches approved agents inside a detached herdr terminal (`hc run`),
// passing CREWBELL_* env vars cleanly through `crewbell exec K=V -- <cli>` with no shell quoting.
type HerdrBackend struct {
	HCPath          string
	ClaudePath      string
	AgyPath         string
	ClaudePluginDir string
	RunCmd          func(ctx context.Context, name string, args ...string) ([]byte, error)
}

func NewHerdr() *HerdrBackend {
	hc, _ := exec.LookPath("hc")
	cl, _ := exec.LookPath("claude")
	ag, _ := exec.LookPath("agy")
	if ag == "" {
		if home, err := os.UserHomeDir(); err == nil {
			for _, cand := range []string{
				filepath.Join(home, ".gemini", "bin", "agy.exe"),
				filepath.Join(home, ".gemini", "bin", "agy"),
			} {
				if _, err := os.Stat(cand); err == nil {
					ag = cand
					break
				}
			}
		}
	}
	return &HerdrBackend{
		HCPath:          hc,
		ClaudePath:      cl,
		AgyPath:         ag,
		ClaudePluginDir: resolveClaudePluginDir(),
		RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			hideChildWindow(cmd)
			return cmd.CombinedOutput()
		},
	}
}

func resolveClaudePluginDir() string {
	if env := strings.TrimSpace(os.Getenv("CREWBELL_CLAUDE_PLUGIN_DIR")); env != "" {
		return env
	}
	var cands []string
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		cands = append(cands,
			filepath.Join(dir, "..", "plugins", "claude-code"),
			filepath.Join(dir, "plugins", "claude-code"),
		)
	}
	if cwd, err := os.Getwd(); err == nil {
		cands = append(cands, filepath.Join(cwd, "plugins", "claude-code"))
	}
	for _, c := range cands {
		abs, err := filepath.Abs(c)
		if err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(abs, ".claude-plugin", "plugin.json")); err == nil {
			return abs
		}
	}
	return ""
}

func (h *HerdrBackend) Name() string    { return "herdr" }
func (h *HerdrBackend) Available() bool { return h.HCPath != "" }

var invalidHCNameRe = regexp.MustCompile(`[^a-z0-9_-]+`)

func sanitizeHCName(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = invalidHCNameRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if s == "" {
		s = "agent"
	}
	if len(s) > 32 {
		s = s[:32]
	}
	return s
}

// BuildArgv constructs the exact `hc run` argument vector without invoking it (pure, testable).
func (h *HerdrBackend) BuildArgv(sp Spec) ([]string, error) {
	if !h.Available() {
		return nil, fmt.Errorf("herdr (hc) is not installed on PATH")
	}
	cliBin, cliArgs, err := h.cliCommand(sp)
	if err != nil {
		return nil, err
	}
	cb := sp.CrewbellEx
	if cb == "" {
		cb = "crewbell"
	}
	argv := []string{
		"run", "--bg", "--json", "--no-parent", "--outlive-parent", "--no-notify",
		"--cwd", sp.Dir,
		"--name", sanitizeHCName(sp.Name),
		"--label", "crewbell.agent=" + sp.AgentID,
		"--label", "crewbell.space=" + sp.Space,
		"--",
		cb, "exec",
		"CREWBELL_AGENT=" + sp.AgentID,
		"CREWBELL_TOKEN=" + sp.Token,
		"CREWBELL_URL=" + sp.BaseURL,
	}
	if strings.TrimSpace(sp.Model) != "" {
		argv = append(argv, "CREWBELL_MODEL="+strings.TrimSpace(sp.Model))
	}
	if strings.TrimSpace(sp.Effort) != "" {
		argv = append(argv, "CREWBELL_EFFORT="+strings.TrimSpace(sp.Effort))
	}
	argv = append(argv, "--", cliBin)
	argv = append(argv, cliArgs...)
	return argv, nil
}

func (h *HerdrBackend) cliCommand(sp Spec) (string, []string, error) {
	fullAuto := strings.EqualFold(strings.TrimSpace(sp.PermissionMode), "full_auto")
	switch strings.ToLower(sp.CLIKind) {
	case "agy":
		if h.AgyPath == "" {
			return "", nil, fmt.Errorf("agy is not installed on PATH")
		}
		args := []string{"--no-server"}
		if fullAuto {
			args = append(args, "--dangerously-skip-permissions")
		}
		if sp.ResumeID != "" {
			args = append(args, "--conversation", strings.TrimPrefix(sp.ResumeID, "agy-"))
		}
		return h.AgyPath, args, nil
	default: // "claude"
		if h.ClaudePath == "" {
			return "", nil, fmt.Errorf("claude is not installed on PATH")
		}
		var args []string
		if h.ClaudePluginDir != "" {
			args = append(args, "--plugin-dir", h.ClaudePluginDir)
		}
		if fullAuto {
			args = append(args, "--dangerously-skip-permissions")
		}
		if strings.TrimSpace(sp.Model) != "" {
			args = append(args, "--model", strings.TrimSpace(sp.Model))
		}
		if strings.TrimSpace(sp.Effort) != "" {
			args = append(args, "--effort", strings.TrimSpace(sp.Effort))
		}
		if sp.ResumeID != "" {
			args = append(args, "--resume", sp.ResumeID)
		}
		return h.ClaudePath, args, nil
	}
}

func (h *HerdrBackend) Launch(ctx context.Context, sp Spec) (Handle, error) {
	argv, err := h.BuildArgv(sp)
	if err != nil {
		return Handle{}, err
	}
	out, err := h.RunCmd(ctx, h.HCPath, argv...)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(strings.ToLower(msg), "name_taken") {
			return Handle{}, fmt.Errorf("%w: %s", ErrTerminalNameTaken, msg)
		}
		return Handle{}, fmt.Errorf("hc run failed: %w (%s)", err, msg)
	}
	ref := strings.TrimSpace(string(out))
	var parsed struct {
		Address string `json:"address"`
	}
	if json.Unmarshal(out, &parsed) == nil && parsed.Address != "" {
		ref = parsed.Address
	}
	return Handle{Backend: h.Name(), TerminalRef: ref, Command: append([]string{h.HCPath}, argv...)}, nil
}

// WaitReady polls `hc get` until the terminal is idle/done, or returns ErrTerminalNotReady / ErrTerminalBlocked / ErrTerminalNotFound.
func (h *HerdrBackend) WaitReady(ctx context.Context, terminalRef string) (string, error) {
	if !h.Available() || strings.TrimSpace(terminalRef) == "" {
		return "", nil
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	return h.waitUntilReady(ctx, terminalRef)
}

// SendReady types text into an already-ready terminal (using `--if idle` when readyState=="idle").
func (h *HerdrBackend) SendReady(ctx context.Context, terminalRef, readyState, text string) error {
	if !h.Available() || strings.TrimSpace(terminalRef) == "" {
		return nil
	}
	args := []string{"send", terminalRef, text}
	if readyState == "idle" {
		args = []string{"send", "--if", "idle", terminalRef, text}
	}
	out, err := h.RunCmd(ctx, h.HCPath, args...)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if isHCNotFound(out, err) {
			return fmt.Errorf("%w: %w (%s)", ErrTerminalNotReady, ErrTerminalNotFound, msg)
		}
		// If `hc send` explicitly refused before typing (not idle, blocked, or "nothing was typed"), treat as not ready (safe).
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "not idle") || strings.Contains(lower, "blocked") || strings.Contains(lower, "nothing was typed") {
			return fmt.Errorf("%w: %v (%s)", ErrTerminalNotReady, err, msg)
		}
		return fmt.Errorf("%w: %v (%s)", ErrSendUncertain, err, msg)
	}
	return nil
}

// Send waits until a live herdr terminal's CLI is ready (idle/done) before typing,
// avoiding startup ConPTY races and dropped first prompts.
func (h *HerdrBackend) Send(ctx context.Context, terminalRef, text string) error {
	if !h.Available() || strings.TrimSpace(terminalRef) == "" {
		return nil
	}
	readyState, err := h.WaitReady(ctx, terminalRef)
	if err != nil {
		return err
	}
	return h.SendReady(ctx, terminalRef, readyState, text)
}

func (h *HerdrBackend) Read(ctx context.Context, terminalRef string) (string, error) {
	if !h.Available() || strings.TrimSpace(terminalRef) == "" {
		return "", fmt.Errorf("terminal unavailable")
	}
	out, err := h.RunCmd(ctx, h.HCPath, "read", terminalRef)
	return string(out), err
}

func (h *HerdrBackend) Keys(ctx context.Context, terminalRef string, keys ...string) error {
	if !h.Available() || strings.TrimSpace(terminalRef) == "" || len(keys) == 0 {
		return nil
	}
	args := append([]string{"keys", terminalRef}, keys...)
	_, err := h.RunCmd(ctx, h.HCPath, args...)
	return err
}

func (h *HerdrBackend) Stop(ctx context.Context, terminalRef string) error {
	if !h.Available() || strings.TrimSpace(terminalRef) == "" {
		return nil
	}
	_, _ = h.RunCmd(ctx, h.HCPath, "kill", terminalRef)
	_, err := h.RunCmd(ctx, h.HCPath, "rm", terminalRef)
	return err
}

func isHCNotFound(out []byte, err error) bool {
	if len(out) > 0 {
		var errEnv struct {
			Error *struct {
				Kind string `json:"kind"`
			} `json:"error"`
		}
		if json.Unmarshal(out, &errEnv) == nil && errEnv.Error != nil && strings.EqualFold(errEnv.Error.Kind, "not_found") {
			return true
		}
		// Only fall back to substring matching when hc exited with an error;
		// a successful hc get JSON includes title, name, and status.msg which may
		// contain the words "no terminal " or "not_found" in normal text.
		if err != nil {
			low := strings.ToLower(string(out))
			if strings.Contains(low, `"not_found"`) || strings.Contains(low, "no terminal ") {
				return true
			}
		}
	}
	if err != nil {
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "not_found") || strings.Contains(low, "no terminal ") {
			return true
		}
	}
	return false
}

func (h *HerdrBackend) Inspect(ctx context.Context, terminalRef string) (TerminalInfo, error) {
	if !h.Available() || strings.TrimSpace(terminalRef) == "" {
		return TerminalInfo{}, fmt.Errorf("terminal unavailable")
	}
	out, err := h.RunCmd(ctx, h.HCPath, "get", terminalRef)
	if err != nil {
		if isHCNotFound(out, err) {
			return TerminalInfo{State: "not_found"}, fmt.Errorf("%w: %s", ErrTerminalNotFound, strings.TrimSpace(string(out)))
		}
		return TerminalInfo{}, err
	}
	if isHCNotFound(out, nil) {
		return TerminalInfo{State: "not_found"}, ErrTerminalNotFound
	}
	var raw struct {
		State  string `json:"state"`
		Turn   int    `json:"turn"`
		PID    int    `json:"pid"`
		Status *struct {
			State string `json:"state"`
			Msg   string `json:"msg"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return TerminalInfo{}, err
	}
	ti := TerminalInfo{State: raw.State, Turn: raw.Turn, PID: raw.PID}
	if raw.Status != nil {
		ti.Status = strings.ToLower(raw.Status.State)
		ti.StatusMsg = strings.TrimSpace(raw.Status.Msg)
	}
	return ti, nil
}

// FindByName looks up an existing herdr terminal by its agent name (`hc get <name>`).
func (h *HerdrBackend) FindByName(ctx context.Context, name string) (TerminalInfo, string, error) {
	if !h.Available() {
		return TerminalInfo{}, "", fmt.Errorf("hc not available")
	}
	clean := sanitizeHCName(name)
	if clean == "" {
		return TerminalInfo{}, "", ErrTerminalNotFound
	}
	out, err := h.RunCmd(ctx, h.HCPath, "get", clean)
	if err != nil {
		if isHCNotFound(out, err) {
			return TerminalInfo{}, "", fmt.Errorf("%w: %s", ErrTerminalNotFound, clean)
		}
		return TerminalInfo{}, "", fmt.Errorf("hc get %s: %w (%s)", clean, err, strings.TrimSpace(string(out)))
	}
	var raw struct {
		Address string            `json:"address"`
		State   string            `json:"state"`
		Cwd     string            `json:"cwd"`
		Argv    []string          `json:"argv"`
		Labels  map[string]string `json:"labels"`
		Turn    int               `json:"turn"`
		PID     int               `json:"pid"`
		Status  *struct {
			State string `json:"state"`
			Msg   string `json:"msg"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return TerminalInfo{}, "", err
	}
	ti := TerminalInfo{
		State:  raw.State,
		Cwd:    raw.Cwd,
		Argv:   raw.Argv,
		Labels: raw.Labels,
		Turn:   raw.Turn,
		PID:    raw.PID,
	}
	if raw.Status != nil {
		ti.Status = strings.ToLower(raw.Status.State)
		ti.StatusMsg = strings.TrimSpace(raw.Status.Msg)
	}
	return ti, strings.TrimSpace(raw.Address), nil
}

func (h *HerdrBackend) waitUntilReady(ctx context.Context, terminalRef string) (string, error) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	lastStatus := ""
	for {
		out, err := h.RunCmd(ctx, h.HCPath, "get", terminalRef)
		if err != nil && isHCNotFound(out, err) {
			return "", fmt.Errorf("%w: %w: terminal %s", ErrTerminalNotReady, ErrTerminalNotFound, terminalRef)
		}
		if err == nil {
			if isHCNotFound(out, nil) {
				return "", fmt.Errorf("%w: %w: terminal %s", ErrTerminalNotReady, ErrTerminalNotFound, terminalRef)
			}
			var info struct {
				State  string `json:"state"`
				Status *struct {
					State string `json:"state"`
					Msg   string `json:"msg"`
				} `json:"status"`
			}
			if json.Unmarshal(out, &info) == nil {
				if info.State != "" && info.State != "live" {
					return "", fmt.Errorf("%w: terminal %s is not live (state=%s)", ErrTerminalNotReady, terminalRef, info.State)
				}
				if info.Status != nil {
					st := strings.ToLower(strings.TrimSpace(info.Status.State))
					lastStatus = st
					switch st {
					case "idle", "done":
						return st, nil
					case "working":
						if IsShellStillRunningReady(st, info.Status.Msg) {
							return "shell_running", nil
						}
					case "blocked":
						return st, fmt.Errorf("%w: terminal %s is blocked", ErrTerminalBlocked, terminalRef)
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return lastStatus, fmt.Errorf("%w: terminal %s not ready before timeout (last_status=%s): %w", ErrTerminalNotReady, terminalRef, lastStatus, ctx.Err())
		case <-ticker.C:
		}
	}
}

// RecordBackend records approved launches in memory (used in tests and dry-run mode).
type RecordBackend struct {
	Launched []Spec
}

func (r *RecordBackend) Name() string    { return "record" }
func (r *RecordBackend) Available() bool { return true }
func (r *RecordBackend) Launch(_ context.Context, sp Spec) (Handle, error) {
	r.Launched = append(r.Launched, sp)
	return Handle{Backend: "record", TerminalRef: "rec-" + sp.AgentID}, nil
}
