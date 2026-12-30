package openfolder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/crewbell/crewbell/internal/store"
)

type fakeHerdrApp struct {
	mu       sync.Mutex
	spaces   []herdrAppSpace
	calls    [][]string
	renames  []map[string]string
	lsErr    error
	renameEr error
}

func (f *fakeHerdrApp) run(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := append([]string(nil), args...)
	f.calls = append(f.calls, cp)
	if len(args) >= 1 && args[0] == "ls" {
		if f.lsErr != nil {
			return nil, f.lsErr
		}
		return json.Marshal(herdrAppList{Spaces: f.spaces})
	}
	if len(args) >= 3 && args[0] == "do" && args[1] == "tab.rename" {
		if f.renameEr != nil {
			return nil, f.renameEr
		}
		var payload map[string]string
		if err := json.Unmarshal([]byte(args[2]), &payload); err != nil {
			return nil, err
		}
		f.renames = append(f.renames, payload)
		id := payload["id"]
		name := payload["name"]
		for si := range f.spaces {
			for ti := range f.spaces[si].Tabs {
				if f.spaces[si].Tabs[ti].ID == id {
					if name == "" {
						f.spaces[si].Tabs[ti].Name = string(rune('1' + ti))
					} else {
						f.spaces[si].Tabs[ti].Name = name
					}
				}
			}
		}
		return []byte(`{"ok":true}`), nil
	}
	return nil, errors.New("unexpected herdr-app command: " + strings.Join(args, " "))
}

func TestHerdrTabRenameAndRestoreUnnamedTab(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()

	dir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonDir, err := CanonicalDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = hub.st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Insta-Graham", Space: "projects", Cwd: canonDir,
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}

	app := &fakeHerdrApp{
		spaces: []herdrAppSpace{
			{
				ID:   "sp1",
				Name: "Workers",
				Tabs: []herdrAppTab{
					{ID: "tb1", Name: "Ken", Terminals: []herdrAppTerminal{{Terminal: "t7"}}},
					{ID: "tb2", Name: "2", Terminals: []herdrAppTerminal{{Terminal: "t60"}}},
				},
			},
		},
	}

	var out bytes.Buffer
	opts := baseOpts(hub, dir, &out)
	opts.AgentFilter = "Insta-Graham"
	opts.InHCTerminal = boolPtr(true)
	opts.HCTerminalID = "t60"
	opts.RunHerdrApp = app.run
	nameDuringAttach := ""
	opts.Attach = func(_ context.Context, _ string) error {
		app.mu.Lock()
		nameDuringAttach = app.spaces[0].Tabs[1].Name
		app.mu.Unlock()
		return nil
	}

	res, err := Run(ctx, opts)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Action != "attached" {
		t.Fatalf("expected attached, got %q", res.Action)
	}
	if nameDuringAttach != "Insta-Graham" {
		t.Fatalf("expected tab name during attach to be Insta-Graham, got %q", nameDuringAttach)
	}

	app.mu.Lock()
	defer app.mu.Unlock()
	if len(app.renames) != 2 {
		t.Fatalf("expected 2 tab.rename calls (set + restore), got %d: %+v", len(app.renames), app.renames)
	}
	if app.renames[0]["id"] != "tb2" || app.renames[0]["name"] != "Insta-Graham" {
		t.Fatalf("unexpected set rename payload: %+v", app.renames[0])
	}
	if app.renames[1]["id"] != "tb2" || app.renames[1]["name"] != "" {
		t.Fatalf("unexpected restore rename payload: %+v", app.renames[1])
	}
	if app.spaces[0].Name != "Workers" {
		t.Fatalf("space name must never be touched, got %q", app.spaces[0].Name)
	}
}

func TestHerdrTabLeavesNamedAndSplitTabsAlone(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()

	dir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonDir, _ := CanonicalDir(dir)
	_, err := hub.st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Scout", Space: "projects", Cwd: canonDir,
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		termID string
		tabs   []herdrAppTab
	}{
		{
			name:   "already named tab",
			termID: "t19",
			tabs: []herdrAppTab{
				{ID: "tb1", Name: "Tel Aviv", Terminals: []herdrAppTerminal{{Terminal: "t19"}}},
			},
		},
		{
			name:   "split pane tab",
			termID: "t3x",
			tabs: []herdrAppTab{
				{ID: "tb1", Name: "1", Terminals: []herdrAppTerminal{{Terminal: "t3x"}, {Terminal: "t4j"}}},
			},
		},
		{
			name:   "no matching terminal",
			termID: "t999",
			tabs: []herdrAppTab{
				{ID: "tb1", Name: "1", Terminals: []herdrAppTerminal{{Terminal: "t19"}}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &fakeHerdrApp{
				spaces: []herdrAppSpace{{ID: "sp1", Name: "Workers", Tabs: tc.tabs}},
			}
			var out bytes.Buffer
			opts := baseOpts(hub, dir, &out)
			opts.AgentFilter = "Scout"
			opts.InHCTerminal = boolPtr(true)
			opts.HCTerminalID = tc.termID
			opts.RunHerdrApp = app.run
			opts.Attach = func(_ context.Context, _ string) error { return nil }

			res, err := Run(ctx, opts)
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}
			if res.Action != "attached" {
				t.Fatalf("expected attached, got %q", res.Action)
			}
			app.mu.Lock()
			n := len(app.renames)
			app.mu.Unlock()
			if n != 0 {
				t.Fatalf("expected 0 tab.rename calls for %s, got %d", tc.name, n)
			}
		})
	}
}

func TestHerdrTabDoesNotOverwriteUserRenameDuringAttach(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()

	dir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonDir, _ := CanonicalDir(dir)
	_, err := hub.st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Scout", Space: "projects", Cwd: canonDir,
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}

	app := &fakeHerdrApp{
		spaces: []herdrAppSpace{
			{
				ID:   "sp1",
				Name: "Workers",
				Tabs: []herdrAppTab{
					{ID: "tb1", Name: "1", Terminals: []herdrAppTerminal{{Terminal: "t60"}}},
				},
			},
		},
	}

	var out bytes.Buffer
	opts := baseOpts(hub, dir, &out)
	opts.AgentFilter = "Scout"
	opts.InHCTerminal = boolPtr(true)
	opts.HCTerminalID = "t60"
	opts.RunHerdrApp = app.run
	opts.Attach = func(_ context.Context, _ string) error {
		// Simulate user renaming the tab while attached.
		app.mu.Lock()
		app.spaces[0].Tabs[0].Name = "Owner Custom"
		app.mu.Unlock()
		return nil
	}

	res, err := Run(ctx, opts)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Action != "attached" {
		t.Fatalf("expected attached, got %q", res.Action)
	}

	app.mu.Lock()
	defer app.mu.Unlock()
	if len(app.renames) != 1 {
		t.Fatalf("expected only initial rename (no restore overwrite), got %d: %+v", len(app.renames), app.renames)
	}
	if app.spaces[0].Tabs[0].Name != "Owner Custom" {
		t.Fatalf("expected user custom name preserved, got %q", app.spaces[0].Tabs[0].Name)
	}
}

func TestHerdrTabBestEffortOnErrorAndRestoresOnAttachError(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()

	dir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonDir, _ := CanonicalDir(dir)
	_, err := hub.st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Scout", Space: "projects", Cwd: canonDir,
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. herdr-app ls failure must NOT block open.
	appErr := &fakeHerdrApp{lsErr: errors.New("herdr-app not running")}
	var out bytes.Buffer
	opts := baseOpts(hub, dir, &out)
	opts.AgentFilter = "Scout"
	opts.InHCTerminal = boolPtr(true)
	opts.HCTerminalID = "t60"
	opts.RunHerdrApp = appErr.run
	opts.Attach = func(_ context.Context, _ string) error { return nil }
	res1, err := Run(ctx, opts)
	if err != nil {
		t.Fatalf("herdr-app error must not fail open: %v", err)
	}
	if res1.Action != "attached" {
		t.Fatalf("expected attached, got %q", res1.Action)
	}

	// 2. Attach error still restores the tab name via defer.
	app := &fakeHerdrApp{
		spaces: []herdrAppSpace{
			{
				ID:   "sp1",
				Name: "Workers",
				Tabs: []herdrAppTab{
					{ID: "tb1", Name: "1", Terminals: []herdrAppTerminal{{Terminal: "t60"}}},
				},
			},
		},
	}
	opts2 := baseOpts(hub, dir, &out)
	opts2.AgentFilter = "Scout"
	opts2.InHCTerminal = boolPtr(true)
	opts2.HCTerminalID = "t60"
	opts2.RunHerdrApp = app.run
	opts2.Attach = func(_ context.Context, _ string) error { return errors.New("attach failed") }
	if _, err := Run(ctx, opts2); err == nil {
		t.Fatal("expected attach error")
	}
	app.mu.Lock()
	defer app.mu.Unlock()
	if len(app.renames) != 2 || app.renames[1]["name"] != "" {
		t.Fatalf("expected restore rename even when attach fails, got %+v", app.renames)
	}
}

func TestHerdrTabKnownAgentNameCountsAsOurs(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()

	dir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonDir, _ := CanonicalDir(dir)
	_, _ = hub.st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Scout", Space: "projects", Cwd: canonDir,
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	_, _ = hub.st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Insta-Graham", Space: "projects", Cwd: canonDir,
		CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})

	// 1. Tab left named "Scout" (from a killed crewbell open) -> opening "Insta-Graham" renames & restores to "".
	app1 := &fakeHerdrApp{
		spaces: []herdrAppSpace{{
			ID: "sp1", Name: "Workers",
			Tabs: []herdrAppTab{{ID: "tb1", Name: "Scout", Terminals: []herdrAppTerminal{{Terminal: "t60"}}}},
		}},
	}
	var out bytes.Buffer
	opts1 := baseOpts(hub, dir, &out)
	opts1.AgentFilter = "Insta-Graham"
	opts1.InHCTerminal = boolPtr(true)
	opts1.HCTerminalID = "t60"
	opts1.RunHerdrApp = app1.run
	nameDuring := ""
	opts1.Attach = func(_ context.Context, _ string) error {
		app1.mu.Lock()
		nameDuring = app1.spaces[0].Tabs[0].Name
		app1.mu.Unlock()
		return nil
	}
	if _, err := Run(ctx, opts1); err != nil {
		t.Fatalf("Run 1 failed: %v", err)
	}
	if nameDuring != "Insta-Graham" {
		t.Fatalf("expected tab renamed to Insta-Graham, got %q", nameDuring)
	}
	app1.mu.Lock()
	if len(app1.renames) != 2 || app1.renames[0]["name"] != "Insta-Graham" || app1.renames[1]["name"] != "" {
		t.Fatalf("expected set+restore renames for stale known-agent tab, got %+v", app1.renames)
	}
	app1.mu.Unlock()

	// 2. Tab left named "Insta-Graham" -> re-opening "Insta-Graham" skips redundant set-rename and restores to "" on detach.
	app2 := &fakeHerdrApp{
		spaces: []herdrAppSpace{{
			ID: "sp1", Name: "Workers",
			Tabs: []herdrAppTab{{ID: "tb1", Name: "Insta-Graham", Terminals: []herdrAppTerminal{{Terminal: "t60"}}}},
		}},
	}
	opts2 := baseOpts(hub, dir, &out)
	opts2.AgentFilter = "Insta-Graham"
	opts2.InHCTerminal = boolPtr(true)
	opts2.HCTerminalID = "t60"
	opts2.RunHerdrApp = app2.run
	opts2.Attach = func(_ context.Context, _ string) error { return nil }
	if _, err := Run(ctx, opts2); err != nil {
		t.Fatalf("Run 2 failed: %v", err)
	}
	app2.mu.Lock()
	if len(app2.renames) != 1 || app2.renames[0]["name"] != "" {
		t.Fatalf("expected only restore rename when tab already has agent name, got %+v", app2.renames)
	}
	app2.mu.Unlock()
}
