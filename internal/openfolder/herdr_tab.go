package openfolder

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/store"
)

const (
	herdrTabTimeout   = 2 * time.Second
	herdrTabWaitDelay = 200 * time.Millisecond
)

type herdrAppList struct {
	Spaces []herdrAppSpace `json:"spaces"`
}

type herdrAppSpace struct {
	ID      string        `json:"id"`
	Name    string        `json:"name"`
	Machine string        `json:"machine"`
	Tabs    []herdrAppTab `json:"tabs"`
}

type herdrAppTab struct {
	ID        string             `json:"id"`
	Name      string             `json:"name"`
	Terminals []herdrAppTerminal `json:"terminals"`
}

type herdrAppTerminal struct {
	Terminal string `json:"terminal"`
}

func resolveHerdrAppPath(override string) string {
	if p := strings.TrimSpace(override); p != "" {
		return p
	}
	if p, err := exec.LookPath("herdr-app"); err == nil && p != "" {
		return p
	}
	if runtime.GOOS == "windows" {
		if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
			cand := filepath.Join(localAppData, "Programs", "herdr-app", "herdr-app.exe")
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand
			}
		}
	}
	return ""
}

func herdrAppRunner(opts Options) func(ctx context.Context, args ...string) ([]byte, error) {
	if opts.RunHerdrApp != nil {
		return opts.RunHerdrApp
	}
	// Never touch a real desktop Herdr window during unit tests that stub Attach without a HerdrApp hook.
	if opts.Attach != nil && strings.TrimSpace(opts.HerdrAppPath) == "" {
		return nil
	}
	bin := resolveHerdrAppPath(opts.HerdrAppPath)
	if bin == "" {
		return nil
	}
	return func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, bin, args...)
		// Bound how long cmd.Output waits for inherited stdout/stderr pipes to close if a child lingers.
		cmd.WaitDelay = herdrTabWaitDelay
		return cmd.Output()
	}
}

func listHerdrTabs(ctx context.Context, runFn func(context.Context, ...string) ([]byte, error)) (herdrAppList, error) {
	c, cancel := context.WithTimeout(ctx, herdrTabTimeout)
	defer cancel()
	raw, err := runFn(c, "ls")
	if err != nil {
		return herdrAppList{}, err
	}
	var list herdrAppList
	if err := json.Unmarshal(raw, &list); err != nil {
		return herdrAppList{}, err
	}
	return list, nil
}

func findHerdrTabForTerminal(list herdrAppList, termID string) (herdrAppTab, int, bool) {
	termID = strings.TrimSpace(termID)
	if termID == "" {
		return herdrAppTab{}, -1, false
	}
	for _, sp := range list.Spaces {
		for idx, tab := range sp.Tabs {
			for _, t := range tab.Terminals {
				if strings.EqualFold(strings.TrimSpace(t.Terminal), termID) {
					return tab, idx, true
				}
			}
		}
	}
	return herdrAppTab{}, -1, false
}

func findHerdrTabByID(list herdrAppList, tabID string) (herdrAppTab, bool) {
	for _, sp := range list.Spaces {
		for _, tab := range sp.Tabs {
			if tab.ID == tabID {
				return tab, true
			}
		}
	}
	return herdrAppTab{}, false
}

// isUnnamedHerdrTab reports whether a Herdr tab has no custom name (either empty
// or matching its 1-based position number in the space).
func isUnnamedHerdrTab(name string, zeroBasedIdx int) bool {
	n := strings.TrimSpace(name)
	return n == "" || n == strconv.Itoa(zeroBasedIdx+1)
}

// isKnownAgentTabName reports whether name matches any known agent's canonical name
// (e.g. a leftover tab name from a previously killed `crewbell open`).
func isKnownAgentTabName(name string, knownAgents []store.Agent) bool {
	n := strings.TrimSpace(name)
	if n == "" {
		return false
	}
	for _, a := range knownAgents {
		if strings.EqualFold(n, strings.TrimSpace(a.CanonicalName)) {
			return true
		}
	}
	return false
}

func callHerdrTabRename(ctx context.Context, runFn func(context.Context, ...string) ([]byte, error), tabID, newName string) error {
	tabID = strings.TrimSpace(tabID)
	if tabID == "" {
		return nil
	}
	payload, err := json.Marshal(map[string]string{
		"id":   tabID,
		"name": newName,
	})
	if err != nil {
		return err
	}
	c, cancel := context.WithTimeout(ctx, herdrTabTimeout)
	defer cancel()
	_, err = runFn(c, "do", "tab.rename", string(payload))
	return err
}

// renameHerdrTabForAttach renames the current Herdr app tab to agentName on a best-effort
// basis just before attaching, and returns a restore function to run on detach.
//
// Rules:
//   - Only renames the tab holding currentTermID (always passing its explicit id); never touches spaces.
//   - Leaves tabs with multiple terminals (split panes) alone.
//   - Leaves tabs that already have a custom name alone; a tab name matching a known agent's name counts as ours.
//   - On restore, returns the tab to its number (name: "") ONLY if its name is still agentName.
//   - Best effort with short timeouts: missing herdr-app, no matching tab, or any error is ignored.
func renameHerdrTabForAttach(ctx context.Context, opts Options, currentTermID, agentName string, knownAgents []store.Agent) func() {
	noop := func() {}
	currentTermID = strings.TrimSpace(currentTermID)
	targetName := strings.TrimSpace(agentName)
	if currentTermID == "" || targetName == "" {
		return noop
	}
	runFn := herdrAppRunner(opts)
	if runFn == nil {
		return noop
	}
	list, err := listHerdrTabs(ctx, runFn)
	if err != nil {
		return noop
	}
	tab, idx, found := findHerdrTabForTerminal(list, currentTermID)
	if !found || strings.TrimSpace(tab.ID) == "" {
		return noop
	}
	// Leave split-pane tabs alone.
	if len(tab.Terminals) != 1 {
		return noop
	}
	// Leave tabs that already have a custom name alone; unnamed tabs and leftover known-agent names count as ours.
	if !isUnnamedHerdrTab(tab.Name, idx) && !isKnownAgentTabName(tab.Name, knownAgents) {
		return noop
	}
	if strings.TrimSpace(tab.Name) != targetName {
		if err := callHerdrTabRename(ctx, runFn, tab.ID, targetName); err != nil {
			return noop
		}
	}
	tabID := tab.ID
	return func() {
		// Use a fresh context so detach/interrupt does not cancel the best-effort restore.
		bg := context.Background()
		curList, err := listHerdrTabs(bg, runFn)
		if err != nil {
			return
		}
		curTab, ok := findHerdrTabByID(curList, tabID)
		if !ok {
			return
		}
		if strings.TrimSpace(curTab.Name) != targetName {
			return
		}
		_ = callHerdrTabRename(bg, runFn, tabID, "")
	}
}
