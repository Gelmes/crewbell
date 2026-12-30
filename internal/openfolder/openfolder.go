package openfolder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

// ErrCancelled is returned internally when the user cancels an interactive prompt (Esc / Ctrl+C / q).
var ErrCancelled = errors.New("cancelled")

// DetachHintLine is printed immediately before attaching the terminal to an agent.
const DetachHintLine = `ctrl+\ leaves the terminal and the agent keeps running.`

// OSC7501Clear clears any OSC 7501 program status (e.g. "working") on the outer terminal
// after an attached session ends, so Herdr stops showing a dead or detached tab as active.
const OSC7501Clear = "\x1b]7501;state=clear\x1b\\"

func clearOuterTerminalStatus(out io.Writer) {
	if out == nil {
		return
	}
	_, _ = io.WriteString(out, OSC7501Clear)
}

// Options configures a `crewbell open <path>` invocation.
type Options struct {
	Path         string
	BaseURL      string
	HubKey       string
	LoadHubKey   func() (string, error)
	StartHub     func() error
	AgentFilter  string // --agent <name|id>
	ForceNew     bool   // --new
	HCPath       string
	HerdrAppPath string

	In         *os.File
	Out        io.Writer
	ErrOut     io.Writer
	HTTPClient *http.Client

	// Overrides for testing (nil = real environment detection / real hc).
	IsTTY                *bool
	InHCTerminal         *bool
	HCTerminalID         string
	PromptChoice         func(title string, items []string) (int, error)
	PromptLine           func(prompt, defaultVal string) (string, error)
	PromptConfirm        func(prompt string, defaultYes bool) (bool, error)
	WaitTerminalUp       func(ctx context.Context, terminalRef string) error
	CheckTerminalLive    func(ctx context.Context, terminalRef string) (bool, error)
	Attach               func(ctx context.Context, terminalRef string) error
	WaitAsleepPrompt     func(ctx context.Context) error
	ReattachPollInterval time.Duration
	RunHerdrApp          func(ctx context.Context, args ...string) ([]byte, error)
}

// Result describes what Run did.
type Result struct {
	Folder        string
	Action        string // attached | created_and_attached | listed | cancelled
	AgentID       string
	AgentName     string
	TerminalRef   string
	StartedHub    bool
	StartedAgent  bool
	CreatedAgent  bool
	NearestParent string
}

// Run executes the `crewbell open <path>` flow.
func Run(ctx context.Context, opts Options) (Result, error) {
	if opts.In == nil {
		opts.In = os.Stdin
	}
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.ErrOut == nil {
		opts.ErrOut = os.Stderr
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if strings.TrimSpace(opts.HCPath) == "" {
		opts.HCPath = launcher.NewHerdr().HCPath
		if opts.HCPath == "" {
			opts.HCPath = "hc"
		}
	}

	// 1. Resolve and validate target folder path (always uses OS process cwd via filepath.Abs, never $PWD).
	folder, err := CanonicalDir(opts.Path)
	if err != nil {
		return Result{}, err
	}
	res := Result{Folder: folder}

	isTTY := IsInteractiveTTY(opts.In)
	if opts.IsTTY != nil {
		isTTY = *opts.IsTTY
	}

	promptChoice := opts.PromptChoice
	if promptChoice == nil {
		promptChoice = func(title string, items []string) (int, error) {
			return defaultPromptChoice(opts.In, opts.Out, title, items)
		}
	}
	promptLine := opts.PromptLine
	if promptLine == nil {
		promptLine = func(prompt, defaultVal string) (string, error) {
			return defaultPromptLine(opts.In, opts.Out, prompt, defaultVal)
		}
	}
	promptConfirm := opts.PromptConfirm
	if promptConfirm == nil {
		promptConfirm = func(prompt string, defaultYes bool) (bool, error) {
			return defaultPromptConfirm(opts.In, opts.Out, prompt, defaultYes)
		}
	}

	// 3. Ensure hub is reachable (or offer to start it if interactive).
	if !hubHealthy(ctx, opts.HTTPClient, opts.BaseURL) {
		if !isTTY {
			return res, fmt.Errorf("Crewbell hub is not running at %s", opts.BaseURL)
		}
		if opts.StartHub == nil {
			return res, fmt.Errorf("Crewbell hub is not running at %s", opts.BaseURL)
		}
		ok, err := promptConfirm(fmt.Sprintf("Crewbell hub is not running at %s. Start it now?", opts.BaseURL), true)
		if err != nil {
			if errors.Is(err, ErrCancelled) {
				res.Action = "cancelled"
				return res, nil
			}
			return res, err
		}
		if !ok {
			res.Action = "cancelled"
			return res, nil
		}
		fmt.Fprintln(opts.Out, "Starting Crewbell hub…")
		if err := opts.StartHub(); err != nil {
			return res, fmt.Errorf("start hub: %w", err)
		}
		if err := waitHubHealthy(ctx, opts.HTTPClient, opts.BaseURL, 10*time.Second); err != nil {
			return res, err
		}
		res.StartedHub = true
	}

	hubKey := strings.TrimSpace(opts.HubKey)
	if hubKey == "" && opts.LoadHubKey != nil {
		hubKey, err = opts.LoadHubKey()
		if err != nil {
			return res, fmt.Errorf("load hub key: %w", err)
		}
	}

	// 4. Fetch agents from hub and filter out held & retired agents.
	allAgents, err := fetchAgents(ctx, opts.HTTPClient, opts.BaseURL, hubKey)
	if err != nil {
		return res, err
	}
	eligible := make([]store.Agent, 0, len(allAgents))
	for _, a := range allAgents {
		if a.RetiredAt != 0 || strings.EqualFold(strings.TrimSpace(a.Status), "held") {
			continue
		}
		eligible = append(eligible, a)
	}

	folderKey := NormalizeForCompare(folder)
	var matches []store.Agent
	for _, a := range eligible {
		if NormalizeForCompare(a.Cwd) == folderKey {
			matches = append(matches, a)
		}
	}
	sortAgentsForMenu(matches)

	var nearestParentDir string
	var nearestParentAgents []store.Agent
	if len(matches) == 0 {
		nearestParentDir, nearestParentAgents = findNearestParentAgents(folder, eligible)
		res.NearestParent = nearestParentDir
	}

	// 5. Non-TTY: print the list and exit without starting or creating anything.
	if !isTTY {
		printFolderListing(opts.Out, folder, matches, nearestParentDir, nearestParentAgents)
		res.Action = "listed"
		return res, nil
	}

	// 6. --agent <name|id> direct selection.
	if ref := strings.TrimSpace(opts.AgentFilter); ref != "" {
		chosen, err := resolveOpenAgentFilter(ref, matches, eligible, allAgents)
		if err != nil {
			return res, err
		}
		return attachAgentFlow(ctx, opts, hubKey, chosen, res)
	}

	// 7. --new direct new-agent flow.
	if opts.ForceNew {
		return createAndAttachFlow(ctx, opts, hubKey, folder, matches, nearestParentAgents, allAgents, promptChoice, promptLine, res)
	}

	// 8. Interactive picker.
	if len(matches) > 0 {
		title := fmt.Sprintf("Agent found in %s:", folder)
		if len(matches) > 1 {
			title = fmt.Sprintf("Agents found in %s:", folder)
		}
		items := make([]string, 0, len(matches)+1)
		for _, a := range matches {
			items = append(items, fmt.Sprintf("%s (%s)", a.CanonicalName, displayStatus(a.Status)))
		}
		items = append(items, "Start a new agent")

		idx, err := promptChoice(title, items)
		if err != nil {
			if errors.Is(err, ErrCancelled) {
				res.Action = "cancelled"
				return res, nil
			}
			return res, err
		}
		if idx == len(matches) {
			return createAndAttachFlow(ctx, opts, hubKey, folder, matches, nearestParentAgents, allAgents, promptChoice, promptLine, res)
		}
		return attachAgentFlow(ctx, opts, hubKey, matches[idx], res)
	}

	// 9. No agent in this folder: say so, name nearest parent if any (never auto-pick), offer new agent.
	fmt.Fprintf(opts.Out, "No agent found in %s.\n", folder)
	if nearestParentDir != "" {
		names := make([]string, 0, len(nearestParentAgents))
		for _, a := range nearestParentAgents {
			names = append(names, fmt.Sprintf("%s (%s)", a.CanonicalName, displayStatus(a.Status)))
		}
		fmt.Fprintf(opts.Out, "Nearest parent with agents: %s (%s)\n", nearestParentDir, strings.Join(names, ", "))
	}
	idx, err := promptChoice("", []string{"Start a new agent"})
	if err != nil {
		if errors.Is(err, ErrCancelled) {
			res.Action = "cancelled"
			return res, nil
		}
		return res, err
	}
	if idx == 0 {
		return createAndAttachFlow(ctx, opts, hubKey, folder, matches, nearestParentAgents, allAgents, promptChoice, promptLine, res)
	}
	res.Action = "cancelled"
	return res, nil
}

func attachAgentFlow(ctx context.Context, opts Options, hubKey string, ag store.Agent, res Result) (Result, error) {
	// Always call /v1/agents/{id}/start first rather than trusting cached status="online":
	// if the terminal is live, StartAgent returns already_online with the live ref without
	// launching a second copy; if the terminal died or exited, StartAgent clears the stale
	// ref and relaunches the agent cleanly.
	if !strings.EqualFold(strings.TrimSpace(ag.Status), "online") {
		fmt.Fprintf(opts.Out, "Starting %s (%s)…\n", ag.CanonicalName, ag.ID)
	}
	termRef, stStatus, err := startAgentViaHub(ctx, opts.HTTPClient, opts.BaseURL, hubKey, ag.ID)
	if err != nil {
		return res, fmt.Errorf("start agent %s (%s): %w", ag.CanonicalName, ag.ID, err)
	}
	started := stStatus == "started"
	if termRef == "" {
		termRef, err = waitForAgentTerminalRef(ctx, opts.HTTPClient, opts.BaseURL, hubKey, ag.ID, 15*time.Second)
		if err != nil {
			return res, err
		}
	}

	// Self-attach and direct-loop check when running inside an hc terminal.
	currentTermID := resolveCurrentHCTerminalID(opts)
	if currentTermID != "" {
		if strings.EqualFold(termRef, currentTermID) {
			fmt.Fprintf(opts.Out, "You're already in %s's terminal.\n", ag.CanonicalName)
			res.AgentID = ag.ID
			res.AgentName = ag.CanonicalName
			res.TerminalRef = termRef
			res.StartedAgent = started
			res.Action = "already_in_terminal"
			return res, nil
		}
		if opts.Attach == nil && isHCTerminalAttachedTo(ctx, opts.HCPath, termRef, currentTermID) {
			return res, fmt.Errorf("%s's terminal (%s) is already attached to this terminal (%s); refusing to create an attach loop", ag.CanonicalName, termRef, currentTermID)
		}
	}

	waitFn := opts.WaitTerminalUp
	if waitFn == nil {
		waitFn = func(c context.Context, ref string) error {
			return waitHCTerminalLive(c, opts.HCPath, ref, 15*time.Second)
		}
	}
	checkLiveFn := opts.CheckTerminalLive
	if checkLiveFn == nil {
		if opts.Attach != nil {
			checkLiveFn = func(context.Context, string) (bool, error) { return true, nil }
		} else {
			checkLiveFn = func(c context.Context, ref string) (bool, error) {
				return isHCTerminalLive(c, opts.HCPath, ref)
			}
		}
	}
	attachFn := opts.Attach
	if attachFn == nil {
		attachFn = func(c context.Context, ref string) error {
			return runHCAttach(c, opts.HCPath, ref, opts.In, opts.Out, opts.ErrOut)
		}
	}
	waitAsleepFn := opts.WaitAsleepPrompt
	if waitAsleepFn == nil {
		waitAsleepFn = func(c context.Context) error {
			return waitEnterOrCancel(c, opts.In)
		}
	}
	pollInterval := opts.ReattachPollInterval
	if pollInterval <= 0 {
		pollInterval = 1500 * time.Millisecond
	}

	restoreTab := renameHerdrTabForAttach(ctx, opts, currentTermID, ag.CanonicalName)
	defer restoreTab()
	defer clearOuterTerminalStatus(opts.Out)

	res.AgentID = ag.ID
	res.AgentName = ag.CanonicalName
	res.StartedAgent = started
	if res.CreatedAgent {
		res.Action = "created_and_attached"
	} else {
		res.Action = "attached"
	}

	for {
		if err := waitFn(ctx, termRef); err != nil {
			return res, fmt.Errorf("wait for terminal %s: %w", termRef, err)
		}
		res.TerminalRef = termRef
		fmt.Fprintln(opts.Out, DetachHintLine)

		attachErr := attachFn(ctx, termRef)
		// Always clear outer OSC 7501 status right after attach ends (sleep, kill, ctrl+\ detach, or error).
		clearOuterTerminalStatus(opts.Out)

		if ctx.Err() != nil {
			if attachErr != nil {
				return res, attachErr
			}
			return res, nil
		}

		// If the target terminal is still live, the user detached with ctrl+\ (or attach errored on a live terminal).
		// Never prompt or auto-reattach after a ctrl+\ detach.
		// If hc get errors (e.g. transient slowness), retry once and if it still fails, leave cleanly.
		live, liveErr := checkLiveFn(ctx, termRef)
		if liveErr != nil {
			select {
			case <-ctx.Done():
				return res, nil
			case <-time.After(250 * time.Millisecond):
			}
			live, liveErr = checkLiveFn(ctx, termRef)
			if liveErr != nil {
				if attachErr != nil {
					return res, fmt.Errorf("attach to %s (%s): %w", ag.CanonicalName, termRef, attachErr)
				}
				return res, nil
			}
		}
		if live {
			if attachErr != nil {
				return res, fmt.Errorf("attach to %s (%s): %w", ag.CanonicalName, termRef, attachErr)
			}
			return res, nil
		}

		// The target terminal ended (agent went to sleep, stopped, or was killed).
		cur, found := fetchAgentByID(ctx, opts.HTTPClient, opts.BaseURL, hubKey, ag.ID)
		if found && cur.RetiredAt != 0 {
			fmt.Fprintf(opts.Out, "\n%s has been retired.\n", ag.CanonicalName)
			return res, nil
		}
		if found && strings.EqualFold(strings.TrimSpace(cur.Status), "online") {
			newRef := strings.TrimSpace(cur.TerminalRef)
			if newRef != "" {
				if newLive, _ := checkLiveFn(ctx, newRef); newLive {
					fmt.Fprintf(opts.Out, "\n%s restarted — re-attaching…\n", ag.CanonicalName)
					termRef = newRef
					continue
				}
			}
		}

		fmt.Fprintf(opts.Out, "\n%s is asleep. Press Enter to start them again, or close this tab.\n", ag.CanonicalName)

		action, newRef, err := waitAsleepOrReattach(ctx, opts, hubKey, ag.ID, termRef, pollInterval, checkLiveFn, waitAsleepFn)
		if err != nil {
			if errors.Is(err, ErrCancelled) || ctx.Err() != nil {
				return res, nil
			}
			return res, err
		}
		switch action {
		case "reattach":
			fmt.Fprintf(opts.Out, "\n%s started — re-attaching…\n", ag.CanonicalName)
			termRef = newRef
			continue
		case "retired":
			fmt.Fprintf(opts.Out, "\n%s has been retired.\n", ag.CanonicalName)
			return res, nil
		case "start":
			fmt.Fprintf(opts.Out, "Starting %s (%s)…\n", ag.CanonicalName, ag.ID)
			startedRef, st, err := startAgentViaHub(ctx, opts.HTTPClient, opts.BaseURL, hubKey, ag.ID)
			if err != nil {
				return res, fmt.Errorf("start agent %s (%s): %w", ag.CanonicalName, ag.ID, err)
			}
			if st == "started" {
				res.StartedAgent = true
			}
			if startedRef == "" {
				startedRef, err = waitForAgentTerminalRef(ctx, opts.HTTPClient, opts.BaseURL, hubKey, ag.ID, 15*time.Second)
				if err != nil {
					return res, err
				}
			}
			termRef = startedRef
			continue
		default:
			return res, nil
		}
	}
}

func waitAsleepOrReattach(
	ctx context.Context,
	opts Options,
	hubKey, agentID, deadTermRef string,
	pollInterval time.Duration,
	checkLiveFn func(ctx context.Context, terminalRef string) (bool, error),
	waitAsleepFn func(ctx context.Context) error,
) (action string, newTermRef string, err error) {
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type promptRes struct{ err error }
	promptCh := make(chan promptRes, 1)
	go func() {
		promptCh <- promptRes{err: waitAsleepFn(waitCtx)}
	}()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			cancel()
			return "", "", ctx.Err()
		case pr := <-promptCh:
			cancel()
			if pr.err != nil {
				return "", "", pr.err
			}
			return "start", "", nil
		case <-ticker.C:
			cur, found := fetchAgentByID(waitCtx, opts.HTTPClient, opts.BaseURL, hubKey, agentID)
			if !found {
				continue
			}
			if cur.RetiredAt != 0 {
				cancel()
				<-promptCh
				return "retired", "", nil
			}
			if strings.EqualFold(strings.TrimSpace(cur.Status), "online") {
				ref := strings.TrimSpace(cur.TerminalRef)
				if ref != "" {
					if live, _ := checkLiveFn(waitCtx, ref); live {
						cancel()
						<-promptCh
						return "reattach", ref, nil
					}
				}
			}
		}
	}
}

func fetchAgentByID(ctx context.Context, client *http.Client, baseURL, hubKey, agentID string) (store.Agent, bool) {
	agents, err := fetchAgents(ctx, client, baseURL, hubKey)
	if err != nil {
		return store.Agent{}, false
	}
	for _, a := range agents {
		if a.ID == agentID {
			return a, true
		}
	}
	return store.Agent{}, false
}

func createAndAttachFlow(
	ctx context.Context,
	opts Options,
	hubKey, folder string,
	folderAgents, parentAgents, allAgents []store.Agent,
	promptChoice func(title string, items []string) (int, error),
	promptLine func(prompt, defaultVal string) (string, error),
	res Result,
) (Result, error) {
	space := "default"
	if len(folderAgents) > 0 && strings.TrimSpace(folderAgents[0].Space) != "" {
		space = folderAgents[0].Space
	} else if len(parentAgents) > 0 && strings.TrimSpace(parentAgents[0].Space) != "" {
		space = parentAgents[0].Space
	}

	defaultName := suggestAgentName(folder, space, allAgents)
	name, err := promptLine("Agent name", defaultName)
	if err != nil {
		if errors.Is(err, ErrCancelled) {
			res.Action = "cancelled"
			return res, nil
		}
		return res, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = defaultName
	}

	rtIdx, err := promptChoice("Choose runtime:", []string{"Claude", "agy"})
	if err != nil {
		if errors.Is(err, ErrCancelled) {
			res.Action = "cancelled"
			return res, nil
		}
		return res, err
	}
	cliKind := "claude"
	if rtIdx == 1 {
		cliKind = "agy"
	}

	// Always create with the DEFAULT permission mode ("ask"), NEVER "full_auto".
	created, err := createAgentViaHub(ctx, opts.HTTPClient, opts.BaseURL, hubKey, store.Agent{
		CanonicalName:  name,
		Space:          space,
		Cwd:            folder,
		CLIKind:        cliKind,
		PermissionMode: "ask",
		RunStyle:       "workday",
	})
	if err != nil {
		return res, fmt.Errorf("create agent %q: %w", name, err)
	}
	res.CreatedAgent = true
	return attachAgentFlow(ctx, opts, hubKey, created, res)
}

func resolveOpenAgentFilter(ref string, folderMatches, eligible, all []store.Agent) (store.Agent, error) {
	// 1. Exact ID match.
	for _, a := range all {
		if a.ID == ref {
			if a.RetiredAt != 0 {
				return store.Agent{}, fmt.Errorf("agent %s (%s) is retired", a.CanonicalName, a.ID)
			}
			if strings.EqualFold(strings.TrimSpace(a.Status), "held") {
				return store.Agent{}, fmt.Errorf("agent %s (%s) is held and cannot be opened here", a.CanonicalName, a.ID)
			}
			return a, nil
		}
	}
	// 2. Name match in the target folder first.
	var inFolder []store.Agent
	for _, a := range folderMatches {
		if strings.EqualFold(strings.TrimSpace(a.CanonicalName), ref) {
			inFolder = append(inFolder, a)
		}
	}
	if len(inFolder) == 1 {
		return inFolder[0], nil
	}
	if len(inFolder) > 1 {
		return store.Agent{}, ambiguousError(ref, inFolder)
	}
	// 3. Name match across all eligible (non-held, non-retired) agents.
	var anywhere []store.Agent
	for _, a := range eligible {
		if strings.EqualFold(strings.TrimSpace(a.CanonicalName), ref) {
			anywhere = append(anywhere, a)
		}
	}
	if len(anywhere) == 1 {
		return anywhere[0], nil
	}
	if len(anywhere) > 1 {
		return store.Agent{}, ambiguousError(ref, anywhere)
	}
	return store.Agent{}, fmt.Errorf("no live agent found matching %q", ref)
}

func ambiguousError(ref string, matches []store.Agent) error {
	parts := make([]string, 0, len(matches))
	for _, a := range matches {
		parts = append(parts, fmt.Sprintf("%s (%s, %s)", a.ID, a.Space, displayStatus(a.Status)))
	}
	return fmt.Errorf("multiple agents match %q (%s); specify an agent ID with --agent", ref, strings.Join(parts, ", "))
}

func findNearestParentAgents(folder string, eligible []store.Agent) (string, []store.Agent) {
	byDir := make(map[string][]store.Agent)
	for _, a := range eligible {
		k := NormalizeForCompare(a.Cwd)
		if k != "" {
			byDir[k] = append(byDir[k], a)
		}
	}
	cur := filepath.Clean(folder)
	for {
		parent := filepath.Dir(cur)
		if parent == cur || parent == "" {
			return "", nil
		}
		pk := NormalizeForCompare(parent)
		if list := byDir[pk]; len(list) > 0 {
			out := append([]store.Agent(nil), list...)
			sortAgentsForMenu(out)
			return parent, out
		}
		cur = parent
	}
}

func sortAgentsForMenu(list []store.Agent) {
	rank := func(status string) int {
		switch strings.ToLower(strings.TrimSpace(status)) {
		case "online":
			return 0
		case "sleeping":
			return 1
		default:
			return 2
		}
	}
	sort.Slice(list, func(i, j int) bool {
		ri, rj := rank(list[i].Status), rank(list[j].Status)
		if ri != rj {
			return ri < rj
		}
		ni, nj := strings.ToLower(list[i].CanonicalName), strings.ToLower(list[j].CanonicalName)
		if ni != nj {
			return ni < nj
		}
		return list[i].ID < list[j].ID
	})
}

func displayStatus(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "offline"
	}
	return s
}

func suggestAgentName(folder, space string, all []store.Agent) string {
	base := strings.TrimSpace(filepath.Base(folder))
	if base == "" || base == "." || base == string(os.PathSeparator) || strings.HasSuffix(base, ":") {
		base = "agent"
	}
	taken := make(map[string]bool)
	spLower := strings.ToLower(strings.TrimSpace(space))
	for _, a := range all {
		if a.RetiredAt != 0 {
			continue
		}
		if strings.ToLower(strings.TrimSpace(a.Space)) == spLower {
			taken[strings.ToLower(strings.TrimSpace(a.CanonicalName))] = true
		}
	}
	if !taken[strings.ToLower(base)] {
		return base
	}
	for n := 2; n < 100; n++ {
		cand := fmt.Sprintf("%s-%d", base, n)
		if !taken[strings.ToLower(cand)] {
			return cand
		}
	}
	return base + "-new"
}

func printFolderListing(out io.Writer, folder string, matches []store.Agent, nearestParent string, parentAgents []store.Agent) {
	if len(matches) == 0 {
		fmt.Fprintf(out, "No agent found in %s.\n", folder)
		if nearestParent != "" {
			names := make([]string, 0, len(parentAgents))
			for _, a := range parentAgents {
				names = append(names, fmt.Sprintf("%s (%s)", a.CanonicalName, displayStatus(a.Status)))
			}
			fmt.Fprintf(out, "Nearest parent with agents: %s (%s)\n", nearestParent, strings.Join(names, ", "))
		}
		return
	}
	fmt.Fprintf(out, "Agents in %s:\n", folder)
	for i, a := range matches {
		fmt.Fprintf(out, "  %d. %s (%s, %s)\n", i+1, a.CanonicalName, displayStatus(a.Status), a.ID)
	}
}

// --- Hub HTTP helpers ---

func hubHealthy(ctx context.Context, client *http.Client, baseURL string) bool {
	c, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(c, http.MethodGet, strings.TrimRight(baseURL, "/")+"/v1/health", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func waitHubHealthy(ctx context.Context, client *http.Client, baseURL string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if hubHealthy(ctx, client, baseURL) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return fmt.Errorf("Crewbell hub at %s did not become ready within %s", baseURL, timeout)
}

func fetchAgents(ctx context.Context, client *http.Client, baseURL, hubKey string) ([]store.Agent, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/v1/agents", nil)
	if err != nil {
		return nil, err
	}
	if hubKey != "" {
		req.Header.Set("X-Crewbell-Key", hubKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list agents: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("list agents (%d): %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out struct {
		Agents []store.Agent `json:"agents"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode agents: %w", err)
	}
	return out.Agents, nil
}

func createAgentViaHub(ctx context.Context, client *http.Client, baseURL, hubKey string, ag store.Agent) (store.Agent, error) {
	body, err := json.Marshal(ag)
	if err != nil {
		return store.Agent{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/v1/agents", bytes.NewReader(body))
	if err != nil {
		return store.Agent{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if hubKey != "" {
		req.Header.Set("X-Crewbell-Key", hubKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return store.Agent{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return store.Agent{}, fmt.Errorf("hub returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var created store.Agent
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		return store.Agent{}, err
	}
	return created, nil
}

func startAgentViaHub(ctx context.Context, client *http.Client, baseURL, hubKey, agentID string) (termRef, status string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/v1/agents/"+agentID+"/start", bytes.NewBufferString("{}"))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if hubKey != "" {
		req.Header.Set("X-Crewbell-Key", hubKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("hub returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var parsed struct {
		Status   string `json:"status"`
		Terminal string `json:"terminal"`
		Handle   *struct {
			TerminalRef string `json:"terminal_ref"`
		} `json:"handle"`
	}
	if err := json.Unmarshal(b, &parsed); err != nil {
		return "", "", fmt.Errorf("decode start response: %w", err)
	}
	ref := strings.TrimSpace(parsed.Terminal)
	if ref == "" && parsed.Handle != nil {
		ref = strings.TrimSpace(parsed.Handle.TerminalRef)
	}
	return ref, parsed.Status, nil
}

func waitForAgentTerminalRef(ctx context.Context, client *http.Client, baseURL, hubKey, agentID string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		agents, err := fetchAgents(ctx, client, baseURL, hubKey)
		if err == nil {
			for _, a := range agents {
				if a.ID == agentID && strings.TrimSpace(a.TerminalRef) != "" {
					return strings.TrimSpace(a.TerminalRef), nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("timed out waiting for agent %s terminal ref", agentID)
}

func isHCNotFoundOutput(out []byte, err error) bool {
	if len(out) > 0 {
		var errEnv struct {
			Error *struct {
				Kind string `json:"kind"`
			} `json:"error"`
		}
		if json.Unmarshal(out, &errEnv) == nil && errEnv.Error != nil && strings.EqualFold(errEnv.Error.Kind, "not_found") {
			return true
		}
		low := strings.ToLower(string(out))
		if strings.Contains(low, `"not_found"`) || strings.Contains(low, "no terminal ") {
			return true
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

func isHCTerminalLive(ctx context.Context, hcPath, terminalRef string) (bool, error) {
	c, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(c, hcPath, "get", terminalRef, "--json").CombinedOutput()
	if err != nil {
		if isHCNotFoundOutput(out, err) {
			return false, nil
		}
		return false, err
	}
	var info struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return false, err
	}
	return strings.EqualFold(strings.TrimSpace(info.State), "live"), nil
}

func waitHCTerminalLive(ctx context.Context, hcPath, terminalRef string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, cancel := context.WithTimeout(ctx, 2*time.Second)
		out, err := exec.CommandContext(c, hcPath, "get", terminalRef, "--json").Output()
		cancel()
		if err == nil {
			var info struct {
				State string `json:"state"`
			}
			if json.Unmarshal(out, &info) == nil && (info.State == "" || info.State == "live") {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return fmt.Errorf("terminal %s did not become live within %s", terminalRef, timeout)
}

func runHCAttach(ctx context.Context, hcPath, terminalRef string, in *os.File, out, errOut io.Writer) error {
	cmd := exec.CommandContext(ctx, hcPath, "attach", terminalRef)
	cmd.Stdin = in
	cmd.Stdout = out
	cmd.Stderr = errOut
	return cmd.Run()
}

func resolveCurrentHCTerminalID(opts Options) string {
	if opts.InHCTerminal != nil && !*opts.InHCTerminal {
		return ""
	}
	if id := strings.TrimSpace(opts.HCTerminalID); id != "" {
		return id
	}
	if id := strings.TrimSpace(os.Getenv("HC_TERMINAL_ID")); id != "" {
		return id
	}
	return strings.TrimSpace(os.Getenv("HERDR_TERMINAL"))
}

// isHCTerminalAttachedTo checks `hc get <targetRef>` foreground.argv as a best-effort
// guard against a direct two-terminal attach loop (hc get does not expose an attachment graph).
func isHCTerminalAttachedTo(ctx context.Context, hcPath, targetRef, selfRef string) bool {
	c, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(c, hcPath, "get", targetRef).Output()
	if err != nil {
		return false
	}
	var info struct {
		Foreground *struct {
			Argv []string `json:"argv"`
		} `json:"foreground"`
	}
	if json.Unmarshal(out, &info) != nil || info.Foreground == nil {
		return false
	}
	argv := info.Foreground.Argv
	for i := 0; i < len(argv)-1; i++ {
		if strings.EqualFold(strings.TrimSpace(argv[i]), "attach") {
			for j := i + 1; j < len(argv); j++ {
				if strings.EqualFold(strings.TrimSpace(argv[j]), selfRef) {
					return true
				}
			}
		}
	}
	return false
}
