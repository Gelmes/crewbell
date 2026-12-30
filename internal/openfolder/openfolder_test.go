package openfolder

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

func boolPtr(b bool) *bool { return &b }

type scratchHub struct {
	st  *store.Store
	srv *api.Server
	ts  *httptest.Server
	rec *launcher.RecordBackend
	key string
}

func newScratchHub(t *testing.T) *scratchHub {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	log, _ := events.Open("")
	srv := api.New(st, log)
	rec := &launcher.RecordBackend{}
	ts := httptest.NewServer(srv)
	srv.SetLauncher(rec, ts.URL)
	t.Cleanup(func() {
		ts.Close()
		_ = st.Close()
	})
	return &scratchHub{st: st, srv: srv, ts: ts, rec: rec, key: srv.HubKey()}
}

func baseOpts(hub *scratchHub, path string, out *bytes.Buffer) Options {
	return Options{
		Path:         path,
		BaseURL:      hub.ts.URL,
		HubKey:       hub.key,
		Out:          out,
		ErrOut:       out,
		IsTTY:        boolPtr(true),
		InHCTerminal: boolPtr(false),
		WaitTerminalUp: func(_ context.Context, _ string) error {
			return nil
		},
	}
}

func TestOpenFolderPathVariantsAndJunction(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()

	root := t.TempDir()
	projDir := filepath.Join(root, "My Cool App")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonProj, err := CanonicalDir(projDir)
	if err != nil {
		t.Fatal(err)
	}

	ag, err := hub.st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Roger",
		Space:         "projects",
		Cwd:           canonProj,
		Status:        "online",
		TerminalRef:   "t77",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Trailing slash + different case on Windows.
	testPaths := []string{
		projDir + string(os.PathSeparator),
	}
	if runtime.GOOS == "windows" {
		testPaths = append(testPaths, strings.ToUpper(projDir)+`\`)
		junc := filepath.Join(root, "cool-junction")
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", junc, projDir).CombinedOutput(); err == nil {
			testPaths = append(testPaths, junc)
		} else {
			t.Logf("skipping junction subcase: %v (%s)", err, string(out))
		}
	}

	// Relative path via chdir.
	origWD, _ := os.Getwd()
	if err := os.Chdir(projDir); err == nil {
		defer os.Chdir(origWD)
		testPaths = append(testPaths, ".")
	}

	for _, p := range testPaths {
		var out bytes.Buffer
		attachedRef := ""
		opts := baseOpts(hub, p, &out)
		opts.PromptChoice = func(title string, items []string) (int, error) {
			if len(items) != 2 || !strings.Contains(items[0], "Roger (online)") || items[1] != "Start a new agent" {
				t.Fatalf("path %q: unexpected menu items %v (title=%q)", p, items, title)
			}
			return 0, nil
		}
		opts.Attach = func(_ context.Context, ref string) error {
			attachedRef = ref
			return nil
		}
		res, err := Run(ctx, opts)
		if err != nil {
			t.Fatalf("path %q: unexpected error: %v", p, err)
		}
		if res.AgentID != ag.ID || attachedRef != "t77" || res.StartedAgent {
			t.Fatalf("path %q: expected direct attach to t77 without restart, got res=%+v attached=%q", p, res, attachedRef)
		}
		if !strings.Contains(out.String(), DetachHintLine) {
			t.Fatalf("path %q: missing detach hint in output: %s", p, out.String())
		}
	}

	// Unknown path -> clear error.
	var errOut bytes.Buffer
	if _, err := Run(ctx, baseOpts(hub, filepath.Join(root, "does-not-exist"), &errOut)); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected clear error for unknown path, got %v", err)
	}

	// File path (not a directory) -> clear error.
	filePath := filepath.Join(root, "readme.txt")
	_ = os.WriteFile(filePath, []byte("hi"), 0o644)
	if _, err := Run(ctx, baseOpts(hub, filePath, &errOut)); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("expected clear error for non-directory path, got %v", err)
	}
}

func TestOpenFolderFiltersHeldAndRetiredAndStartsSleeping(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()

	dir := t.TempDir()
	_, _ = hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "Convene", Space: "cave", Cwd: dir, Status: "online", TerminalRef: "t10"})
	slp, _ := hub.st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Opeen Queen", Space: "cave", Cwd: dir, Status: "sleeping",
		CLIKind: "claude", LastConversationID: "conv-queen-123", RunStyle: "workday",
	})
	_, _ = hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "HeldCopy", Space: "cave", Cwd: dir, Status: "held"})
	_, _ = hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "RetiredOne", Space: "cave", Cwd: dir, Status: "offline", RetiredAt: 1700000000})

	var out bytes.Buffer
	var attachedRef string
	opts := baseOpts(hub, dir, &out)
	opts.PromptChoice = func(_ string, items []string) (int, error) {
		// Only Convene (online), Opeen Queen (sleeping), and Start a new agent — NO HeldCopy or RetiredOne.
		if len(items) != 3 {
			t.Fatalf("expected 3 menu items, got %v", items)
		}
		joined := strings.Join(items, " | ")
		if strings.Contains(joined, "HeldCopy") || strings.Contains(joined, "RetiredOne") {
			t.Fatalf("held/retired agents must never appear: %v", items)
		}
		if !strings.Contains(items[0], "Convene (online)") || !strings.Contains(items[1], "Opeen Queen (sleeping)") {
			t.Fatalf("unexpected menu ordering: %v", items)
		}
		return 1, nil // pick sleeping Opeen Queen
	}
	opts.Attach = func(_ context.Context, ref string) error {
		attachedRef = ref
		return nil
	}

	res, err := Run(ctx, opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.AgentID != slp.ID || !res.StartedAgent || attachedRef == "" {
		t.Fatalf("expected sleeping agent to start and attach, got res=%+v attached=%q", res, attachedRef)
	}
	if len(hub.rec.Launched) != 1 || hub.rec.Launched[0].ResumeID != "conv-queen-123" {
		t.Fatalf("expected 1 launch resuming saved conversation conv-queen-123, got %+v", hub.rec.Launched)
	}
	if !strings.Contains(out.String(), DetachHintLine) {
		t.Fatalf("missing detach hint in output: %s", out.String())
	}

	// Second concurrent/repeat open for Opeen Queen must NOT launch a second copy!
	var out2 bytes.Buffer
	opts2 := baseOpts(hub, dir, &out2)
	opts2.AgentFilter = slp.ID
	opts2.Attach = func(_ context.Context, _ string) error { return nil }
	if _, err := Run(ctx, opts2); err != nil {
		t.Fatalf("second open failed: %v", err)
	}
	if len(hub.rec.Launched) != 1 {
		t.Fatalf("must NEVER launch a second copy; launched=%d", len(hub.rec.Launched))
	}
}

func TestOpenFolderConcurrentStartNeverLaunchesTwice(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()
	dir := t.TempDir()
	ag, _ := hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "SlowStart", Space: "projects", Cwd: dir, Status: "offline", CLIKind: "claude"})

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var out bytes.Buffer
			opts := baseOpts(hub, dir, &out)
			opts.AgentFilter = ag.ID
			opts.Attach = func(_ context.Context, _ string) error { return nil }
			_, errs[idx] = Run(ctx, opts)
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent open %d failed: %v", i, e)
		}
	}
	if len(hub.rec.Launched) != 1 {
		t.Fatalf("concurrent open launched %d copies, want exactly 1", len(hub.rec.Launched))
	}
}

func TestOpenFolderCancelChangesNothing(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()
	dir := t.TempDir()
	_, _ = hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "Roger", Space: "projects", Cwd: dir, Status: "sleeping"})

	var out bytes.Buffer
	attached := false
	opts := baseOpts(hub, dir, &out)
	opts.PromptChoice = func(_ string, _ []string) (int, error) { return -1, ErrCancelled }
	opts.Attach = func(_ context.Context, _ string) error { attached = true; return nil }

	res, err := Run(ctx, opts)
	if err != nil {
		t.Fatalf("cancel should not error: %v", err)
	}
	if res.Action != "cancelled" || attached || len(hub.rec.Launched) != 0 {
		t.Fatalf("cancel must change nothing: res=%+v attached=%v launched=%d", res, attached, len(hub.rec.Launched))
	}
}

func TestOpenFolderNewAgentUsesDefaultAskPermissionMode(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, "NewProject")
	_ = os.MkdirAll(dir, 0o755)

	var out bytes.Buffer
	attachedRef := ""
	opts := baseOpts(hub, dir, &out)
	opts.ForceNew = true
	opts.PromptLine = func(prompt, defaultVal string) (string, error) {
		if defaultVal != "NewProject" {
			t.Fatalf("expected default agent name NewProject, got %q", defaultVal)
		}
		return "Sparky", nil
	}
	opts.PromptChoice = func(_ string, items []string) (int, error) {
		if len(items) != 2 || items[0] != "Claude" || items[1] != "agy" {
			t.Fatalf("unexpected runtime choices: %v", items)
		}
		return 1, nil // choose agy
	}
	opts.Attach = func(_ context.Context, ref string) error {
		attachedRef = ref
		return nil
	}

	res, err := Run(ctx, opts)
	if err != nil {
		t.Fatalf("new agent flow failed: %v", err)
	}
	if !res.CreatedAgent || res.Action != "created_and_attached" || attachedRef == "" {
		t.Fatalf("unexpected result: %+v", res)
	}
	created, err := hub.st.GetAgent(res.AgentID)
	if err != nil {
		t.Fatal(err)
	}
	if created.CanonicalName != "Sparky" || created.CLIKind != "agy" || created.PermissionMode != "ask" {
		t.Fatalf("expected Sparky/agy/ask, got %+v", created)
	}
	if len(hub.rec.Launched) != 1 || hub.rec.Launched[0].PermissionMode != "ask" {
		t.Fatalf("launched agent must use default permission mode 'ask', got %+v", hub.rec.Launched)
	}
}

func TestOpenFolderNoAgentNamesNearestParentWithoutAutoPicking(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()
	root := t.TempDir()
	child := filepath.Join(root, "Subfolder", "Deep")
	_ = os.MkdirAll(child, 0o755)

	_, _ = hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "Ken Johnson", Space: "projects", Cwd: root, Status: "online"})
	_, _ = hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "Levee Loop", Space: "projects", Cwd: root, Status: "sleeping"})

	var out bytes.Buffer
	opts := baseOpts(hub, child, &out)
	opts.PromptChoice = func(_ string, items []string) (int, error) {
		if len(items) != 1 || items[0] != "Start a new agent" {
			t.Fatalf("must offer only 'Start a new agent' (never auto-pick parent), got %v", items)
		}
		return -1, ErrCancelled
	}

	res, err := Run(ctx, opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Action != "cancelled" || res.NearestParent == "" {
		t.Fatalf("expected cancelled with NearestParent set, got %+v", res)
	}
	txt := out.String()
	if !strings.Contains(txt, "No agent found in") || !strings.Contains(txt, "Nearest parent with agents:") || !strings.Contains(txt, "Ken Johnson") || !strings.Contains(txt, "Levee Loop") {
		t.Fatalf("output missing expected nearest-parent hint:\n%s", txt)
	}
	if len(hub.rec.Launched) != 0 {
		t.Fatalf("must not launch parent agents")
	}
}

func TestOpenFolderNonTTYListsAndExitsWithoutStarting(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()
	dir := t.TempDir()
	_, _ = hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "Roger", Space: "projects", Cwd: dir, Status: "sleeping"})

	var out bytes.Buffer
	opts := baseOpts(hub, dir, &out)
	opts.IsTTY = boolPtr(false)
	opts.Attach = func(_ context.Context, _ string) error {
		t.Fatalf("non-TTY must never attach")
		return nil
	}

	res, err := Run(ctx, opts)
	if err != nil {
		t.Fatalf("non-TTY failed: %v", err)
	}
	if res.Action != "listed" || len(hub.rec.Launched) != 0 {
		t.Fatalf("expected listed with 0 launches, got res=%+v launched=%d", res, len(hub.rec.Launched))
	}
	if !strings.Contains(out.String(), "Roger (sleeping") {
		t.Fatalf("expected Roger in non-TTY output, got:\n%s", out.String())
	}
}

func TestOpenFolderAllowsNestingInsideHCTerminalAndDetectsSelfAttach(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()
	dir := t.TempDir()
	ag, _ := hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "Roger", Space: "projects", Cwd: dir, Status: "online", TerminalRef: "t1"})

	// 1. Inside a DIFFERENT hc terminal (t5g): shows menu and attaches to t1 normally.
	var out bytes.Buffer
	attachedRef := ""
	opts := baseOpts(hub, dir, &out)
	opts.InHCTerminal = boolPtr(true)
	opts.HCTerminalID = "t5g"
	opts.PromptChoice = func(_ string, items []string) (int, error) {
		if len(items) < 1 || !strings.Contains(items[0], "Roger (online)") {
			t.Fatalf("expected Roger in menu inside hc terminal, got %v", items)
		}
		return 0, nil
	}
	opts.Attach = func(_ context.Context, ref string) error {
		attachedRef = ref
		return nil
	}
	res, err := Run(ctx, opts)
	if err != nil {
		t.Fatalf("nesting inside a different hc terminal should succeed, got err=%v", err)
	}
	if res.Action != "attached" || attachedRef != "t1" {
		t.Fatalf("expected attached to t1, got res=%+v attachedRef=%q", res, attachedRef)
	}

	// 2. Inside the SAME hc terminal (t1 == Roger's terminal): prints friendly message and exits 0 without attaching.
	var selfOut bytes.Buffer
	selfAttached := false
	selfOpts := baseOpts(hub, dir, &selfOut)
	selfOpts.InHCTerminal = boolPtr(true)
	selfOpts.HCTerminalID = "t1"
	selfOpts.AgentFilter = ag.ID
	selfOpts.Attach = func(_ context.Context, _ string) error {
		selfAttached = true
		return nil
	}
	selfRes, err := Run(ctx, selfOpts)
	if err != nil {
		t.Fatalf("self-attach check should exit 0 (nil error), got err=%v", err)
	}
	if selfRes.Action != "already_in_terminal" || selfAttached {
		t.Fatalf("expected already_in_terminal without attach, got res=%+v attached=%v", selfRes, selfAttached)
	}
	if !strings.Contains(selfOut.String(), "You're already in Roger's terminal") {
		t.Fatalf("expected friendly self-terminal message, got: %q", selfOut.String())
	}

	// 3. Non-TTY inside an hc terminal still prints the list and exits 0 without starting/attaching.
	var nonTTYOut bytes.Buffer
	nonTTYOpts := baseOpts(hub, dir, &nonTTYOut)
	nonTTYOpts.IsTTY = boolPtr(false)
	nonTTYOpts.InHCTerminal = boolPtr(true)
	nonTTYOpts.HCTerminalID = "t5f"
	res3, err := Run(ctx, nonTTYOpts)
	if err != nil {
		t.Fatalf("non-TTY inside hc terminal should list and succeed, got err=%v", err)
	}
	if res3.Action != "listed" || !strings.Contains(nonTTYOut.String(), "Roger (online") {
		t.Fatalf("expected listed Roger in non-TTY hc output, got res=%+v out=%s", res3, nonTTYOut.String())
	}
}

func TestOpenFolderDotIgnoresStalePWDEnvVar(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()
	staleDir := t.TempDir()
	realDir := t.TempDir()
	canonReal, _ := CanonicalDir(realDir)

	_, _ = hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "TheoriesAgent", Space: "projects", Cwd: staleDir, Status: "online", TerminalRef: "t10"})
	_, _ = hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "StorageAgent", Space: "projects", Cwd: canonReal, Status: "online", TerminalRef: "t11"})

	origWD, _ := os.Getwd()
	if err := os.Chdir(realDir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(origWD)
	t.Setenv("PWD", staleDir)

	var out bytes.Buffer
	opts := baseOpts(hub, ".", &out)
	opts.IsTTY = boolPtr(false)
	res, err := Run(ctx, opts)
	if err != nil {
		t.Fatalf("open '.' with stale PWD failed: %v", err)
	}
	if NormalizeForCompare(res.Folder) != NormalizeForCompare(canonReal) {
		t.Fatalf("expected real cwd %q, got %q", canonReal, res.Folder)
	}
	if !strings.Contains(out.String(), "StorageAgent") || strings.Contains(out.String(), "TheoriesAgent") {
		t.Fatalf("expected StorageAgent from real cwd, not TheoriesAgent from stale PWD; out:\n%s", out.String())
	}
}

func TestOpenFolderHubDownOffersStart(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	// Start a scratch hub only when StartHub is called.
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	rec := &launcher.RecordBackend{}
	ts := httptest.NewUnstartedServer(srv)
	defer ts.Close()

	// 1. User declines starting hub -> cancelled cleanly.
	var out1 bytes.Buffer
	res1, err := Run(ctx, Options{
		Path:          dir,
		BaseURL:       "http://127.0.0.1:1", // unreachable
		Out:           &out1,
		ErrOut:        &out1,
		IsTTY:         boolPtr(true),
		InHCTerminal:  boolPtr(false),
		StartHub:      func() error { t.Fatalf("should not start hub when declined"); return nil },
		PromptConfirm: func(_ string, _ bool) (bool, error) { return false, nil },
	})
	if err != nil || res1.Action != "cancelled" {
		t.Fatalf("expected cancelled when hub start declined, got (%+v, %v)", res1, err)
	}

	// 2. User accepts -> StartHub starts the scratch server, then we list/cancel cleanly.
	var out2 bytes.Buffer
	hubStarted := false
	// Reserve a closed address first, then point BaseURL at ts.URL after starting via a tiny dynamic wrapper.
	// Use a dedicated httptest server started inside StartHub by toggling a readiness gate.
	ready := false
	gateTS := httptest.NewServer(srv)
	defer gateTS.Close()
	srv.SetLauncher(rec, gateTS.URL)
	// Simulate hub down until StartHub flips `ready`, using a custom RoundTripper.
	client := gateTS.Client()
	origRT := client.Transport
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !ready {
			return nil, context.DeadlineExceeded
		}
		return origRT.RoundTrip(r)
	})

	res2, err := Run(ctx, Options{
		Path:          dir,
		BaseURL:       gateTS.URL,
		HubKey:        srv.HubKey(),
		HTTPClient:    client,
		Out:           &out2,
		ErrOut:        &out2,
		IsTTY:         boolPtr(true),
		InHCTerminal:  boolPtr(false),
		PromptConfirm: func(_ string, _ bool) (bool, error) { return true, nil },
		StartHub: func() error {
			hubStarted = true
			ready = true
			return nil
		},
		PromptChoice: func(_ string, _ []string) (int, error) { return -1, ErrCancelled },
	})
	if err != nil || !hubStarted || !res2.StartedHub {
		t.Fatalf("expected hub to start on confirmation, got res=%+v hubStarted=%v err=%v", res2, hubStarted, err)
	}
	_ = time.Millisecond
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOpenFolderAgentFilterRejectsHeldAndAmbiguous(t *testing.T) {
	hub := newScratchHub(t)
	ctx := context.Background()
	dir1 := t.TempDir()
	dir2 := t.TempDir()

	held, _ := hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "HeldOne", Space: "cave", Cwd: dir1, Status: "held"})
	a1, _ := hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "Twin", Space: "alpha", Cwd: dir1, Status: "online", TerminalRef: "t1"})
	a2, _ := hub.st.CreateAgent(ctx, store.Agent{CanonicalName: "Twin", Space: "beta", Cwd: dir2, Status: "online", TerminalRef: "t2"})

	// Explicit held ID rejected.
	var out bytes.Buffer
	opts := baseOpts(hub, dir1, &out)
	opts.AgentFilter = held.ID
	if _, err := Run(ctx, opts); err == nil || !strings.Contains(err.Error(), "held") {
		t.Fatalf("expected held rejection, got %v", err)
	}

	// Name matching Twin in dir1 resolves unambiguously to dir1's Twin (a1).
	attached := ""
	opts2 := baseOpts(hub, dir1, &out)
	opts2.AgentFilter = "Twin"
	opts2.Attach = func(_ context.Context, ref string) error { attached = ref; return nil }
	if res, err := Run(ctx, opts2); err != nil || res.AgentID != a1.ID || attached != "t1" {
		t.Fatalf("expected folder-local Twin %s, got res=%+v attached=%q err=%v", a1.ID, res, attached, err)
	}

	// From a third folder, Twin is ambiguous -> returns error listing both IDs.
	dir3 := t.TempDir()
	opts3 := baseOpts(hub, dir3, &out)
	opts3.AgentFilter = "Twin"
	if _, err := Run(ctx, opts3); err == nil || !strings.Contains(err.Error(), a1.ID) || !strings.Contains(err.Error(), a2.ID) {
		t.Fatalf("expected ambiguity error listing %s and %s, got %v", a1.ID, a2.ID, err)
	}
}

type deadTerminalLauncher struct {
	mu       sync.Mutex
	deadRefs map[string]bool
	launches []launcher.Spec
	nextRef  string
}

var _ launcher.Controller = (*deadTerminalLauncher)(nil)

func (d *deadTerminalLauncher) Name() string    { return "fake-ctrl" }
func (d *deadTerminalLauncher) Available() bool { return true }
func (d *deadTerminalLauncher) Launch(_ context.Context, sp launcher.Spec) (launcher.Handle, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.launches = append(d.launches, sp)
	return launcher.Handle{Backend: "fake-ctrl", TerminalRef: d.nextRef}, nil
}
func (d *deadTerminalLauncher) Inspect(_ context.Context, ref string) (launcher.TerminalInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.deadRefs[ref] {
		return launcher.TerminalInfo{}, launcher.ErrTerminalNotFound
	}
	return launcher.TerminalInfo{State: "live", Status: "idle"}, nil
}
func (d *deadTerminalLauncher) Send(_ context.Context, _, _ string) error      { return nil }
func (d *deadTerminalLauncher) Read(_ context.Context, _ string) (string, error) { return "", nil }
func (d *deadTerminalLauncher) Keys(_ context.Context, _ string, _ ...string) error { return nil }
func (d *deadTerminalLauncher) Stop(_ context.Context, _ string) error         { return nil }

func TestOpenFolderRelaunchesWhenOnlineAgentTerminalDied(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctrl := &deadTerminalLauncher{
		deadRefs: map[string]bool{"t5q": true},
		nextRef:  "t99",
	}
	srv.SetLauncher(ctrl, ts.URL)

	ctx := context.Background()
	dir := t.TempDir()
	// Agent DB still says status="online" with stale terminal_ref="t5q", whose terminal died.
	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName:      "Roger",
		Space:              "projects",
		Cwd:                dir,
		CLIKind:            "claude",
		Status:             "online",
		TerminalRef:        "t5q",
		LastConversationID: "conv-roger-1",
	})
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	attachedRef := ""
	res, err := Run(ctx, Options{
		Path:         dir,
		BaseURL:      ts.URL,
		HubKey:       srv.HubKey(),
		Out:          &out,
		ErrOut:       &out,
		IsTTY:        boolPtr(true),
		InHCTerminal: boolPtr(false),
		AgentFilter:  ag.ID,
		WaitTerminalUp: func(_ context.Context, ref string) error {
			if ref == "t5q" {
				t.Fatalf("must not wait on dead terminal t5q")
			}
			return nil
		},
		Attach: func(_ context.Context, ref string) error {
			attachedRef = ref
			return nil
		},
	})
	if err != nil {
		t.Fatalf("expected relaunch of dead online agent, got err: %v", err)
	}
	if !res.StartedAgent || attachedRef != "t99" || res.TerminalRef != "t99" {
		t.Fatalf("expected relaunched terminal t99, got res=%+v attachedRef=%q", res, attachedRef)
	}
	if len(ctrl.launches) != 1 || ctrl.launches[0].ResumeID != "conv-roger-1" {
		t.Fatalf("expected 1 relaunch resuming conv-roger-1, got %+v", ctrl.launches)
	}
}
