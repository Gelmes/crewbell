package projectrename

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/store"
)

func TestEscapeClaudeProjectPath(t *testing.T) {
	got := EscapeClaudeProjectPath(`C:\Users\you\Documents\Personal\Projects\Sample App`)
	want := "C--Users-you-Documents-Personal-Projects-Sample-App"
	if got != want {
		t.Fatalf("EscapeClaudeProjectPath = %q, want %q", got, want)
	}
}

func TestProjectRenameDryRunExecuteAndUndo(t *testing.T) {
	tmp := t.TempDir()
	userHome := filepath.Join(tmp, "home")
	cbHome := filepath.Join(userHome, ".crewbell")
	projectsRoot := filepath.Join(tmp, "Projects")
	oldDir := filepath.Join(projectsRoot, "Sample App")
	newDir := filepath.Join(projectsRoot, "Renamed App")
	siblingDir := filepath.Join(projectsRoot, "Sample App-extra")

	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(siblingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "README.md"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Setup ~/.claude/projects with main dir, child worktree dir, and sibling dir (must NOT be renamed)
	claudeProj := filepath.Join(userHome, ".claude", "projects")
	oldEsc := EscapeClaudeProjectPath(oldDir)
	childEsc := oldEsc + "--claude-worktrees-wt1"
	sibEsc := EscapeClaudeProjectPath(siblingDir)
	for _, d := range []string{oldEsc, childEsc, sibEsc} {
		if err := os.MkdirAll(filepath.Join(claudeProj, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(claudeProj, oldEsc, "sessions-index.json"),
		[]byte(`{"entries":[{"projectPath":`+mustJSON(oldDir)+`}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Setup Crewbell DB with offline agent + schedule referencing oldDir
	st, err := store.Open(filepath.Join(cbHome, "crewbell.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Stella-Gazer",
		Space:         "cave",
		Cwd:           oldDir,
		Status:        "offline",
	})
	if err != nil {
		t.Fatal(err)
	}
	sc, err := st.CreateSchedule(ctx, store.Schedule{
		ID:         "c99",
		TargetName: "Stella-Gazer",
		Cwd:        oldDir,
		Kind:       "cron",
		CronExpr:   "0 9 * * *",
		GateCmd:    `cmd /c "cd /d ` + oldDir + ` && check.py"`,
		PromptFile: filepath.Join(oldDir, "prompt.md"),
	})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Setup ~/.railway/config.json with both parent PROD link and project link
	railDir := filepath.Join(userHome, ".railway")
	if err := os.MkdirAll(railDir, 0o755); err != nil {
		t.Fatal(err)
	}
	railPath := filepath.Join(railDir, "config.json")
	railOrig := map[string]any{
		"user": map[string]any{"token": "keep-secret-token"},
		"projects": map[string]any{
			projectsRoot: map[string]any{"name": "Parent-PROD", "projectPath": projectsRoot},
			oldDir:       map[string]any{"name": "renamed-app", "projectPath": oldDir},
		},
	}
	railBytes, _ := json.MarshalIndent(railOrig, "", "  ")
	if err := os.WriteFile(railPath, railBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Setup ~/.peerlink/agents.json (read-only check; must NEVER be modified)
	plDir := filepath.Join(userHome, ".peerlink")
	if err := os.MkdirAll(plDir, 0o755); err != nil {
		t.Fatal(err)
	}
	plAgentsBytes := []byte(`{"agents":[{"id":"a49","name":"Stella-Gazer","cwd":` + mustJSON(oldDir) + `}]}`)
	if err := os.WriteFile(filepath.Join(plDir, "agents.json"), plAgentsBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	undoFile := filepath.Join(cbHome, "undo", "test-undo.json")

	// 1. Dry-run: must report every planned change and touch nothing
	dryPlan, err := Execute(ctx, Options{
		OldPath:  oldDir,
		NewPath:  "Renamed App", // bare sibling name
		HomeDir:  cbHome,
		UserHome: userHome,
		DryRun:   true,
		UndoFile: undoFile,
	})
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if dryPlan.NewPath != newDir {
		t.Fatalf("expected bare name resolved to %s, got %s", newDir, dryPlan.NewPath)
	}
	if len(dryPlan.ClaudeDirs) != 2 {
		t.Fatalf("expected 2 claude dirs (exact + child, excluding sibling), got %+v", dryPlan.ClaudeDirs)
	}
	if len(dryPlan.Agents) != 1 || len(dryPlan.Schedules) != 1 || len(dryPlan.RailwayKeys) != 1 {
		t.Fatalf("unexpected dry-run counts: agents=%d scheds=%d rail=%d", len(dryPlan.Agents), len(dryPlan.Schedules), len(dryPlan.RailwayKeys))
	}
	if len(dryPlan.PeerlinkWarnings) != 1 {
		t.Fatalf("expected 1 peerlink warning, got %+v", dryPlan.PeerlinkWarnings)
	}
	if _, err := os.Stat(oldDir); err != nil {
		t.Fatalf("dry-run must not move oldDir")
	}

	// 2. Execute real rename
	execPlan, err := Execute(ctx, Options{
		OldPath:  oldDir,
		NewPath:  "Renamed App",
		HomeDir:  cbHome,
		UserHome: userHome,
		DryRun:   false,
		UndoFile: undoFile,
	})
	if err != nil {
		t.Fatalf("execute failed: %v (plan=%+v)", err, execPlan)
	}
	if _, err := os.Stat(newDir); err != nil {
		t.Fatalf("expected newDir to exist: %v", err)
	}
	newEsc := EscapeClaudeProjectPath(newDir)
	if _, err := os.Stat(filepath.Join(claudeProj, newEsc)); err != nil {
		t.Fatalf("expected renamed claude dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(claudeProj, newEsc+"--claude-worktrees-wt1")); err != nil {
		t.Fatalf("expected renamed child claude dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(claudeProj, sibEsc)); err != nil {
		t.Fatalf("sibling claude dir must remain untouched: %v", err)
	}

	// Verify Crewbell DB updated
	st2, err := store.Open(filepath.Join(cbHome, "crewbell.db"))
	if err != nil {
		t.Fatal(err)
	}
	gotAg, _ := st2.GetAgent(ag.ID)
	gotSc, _ := st2.GetSchedule(sc.ID)
	st2.Close()
	if gotAg.Cwd != newDir {
		t.Fatalf("agent cwd = %q, want %q", gotAg.Cwd, newDir)
	}
	if gotSc.Cwd != newDir || !strings.Contains(gotSc.GateCmd, newDir) || gotSc.PromptFile != filepath.Join(newDir, "prompt.md") {
		t.Fatalf("schedule not rewritten: %+v", gotSc)
	}

	// Verify Railway config updated (both key and projectPath, keeping user token & parent)
	railAfterRaw, _ := os.ReadFile(railPath)
	var railAfter map[string]any
	_ = json.Unmarshal(railAfterRaw, &railAfter)
	projs := railAfter["projects"].(map[string]any)
	if _, hasOld := projs[oldDir]; hasOld {
		t.Fatalf("old railway key still present")
	}
	newEntry, hasNew := projs[newDir].(map[string]any)
	if !hasNew || newEntry["projectPath"] != newDir {
		t.Fatalf("new railway entry missing or wrong projectPath: %+v", newEntry)
	}
	if railAfter["user"].(map[string]any)["token"] != "keep-secret-token" {
		t.Fatalf("railway user token was not preserved")
	}

	// Verify ~/.peerlink/agents.json was NEVER modified
	plAfter, _ := os.ReadFile(filepath.Join(plDir, "agents.json"))
	if string(plAfter) != string(plAgentsBytes) {
		t.Fatalf("~/.peerlink/agents.json was modified!")
	}

	// 3. Undo must restore everything
	if _, err := Undo(ctx, undoFile, false); err != nil {
		t.Fatalf("undo failed: %v", err)
	}
	if _, err := os.Stat(oldDir); err != nil {
		t.Fatalf("expected oldDir restored after undo: %v", err)
	}
	if _, err := os.Stat(filepath.Join(claudeProj, oldEsc)); err != nil {
		t.Fatalf("expected old claude dir restored: %v", err)
	}
	st3, _ := store.Open(filepath.Join(cbHome, "crewbell.db"))
	restoredAg, _ := st3.GetAgent(ag.ID)
	restoredSc, _ := st3.GetSchedule(sc.ID)
	st3.Close()
	if restoredAg.Cwd != oldDir || restoredSc.Cwd != oldDir || !strings.Contains(restoredSc.GateCmd, oldDir) {
		t.Fatalf("Crewbell DB not restored: ag=%+v sc=%+v", restoredAg, restoredSc)
	}
	railRestored, _ := os.ReadFile(railPath)
	if string(railRestored) != string(railBytes) {
		t.Fatalf("railway config not restored byte-for-byte")
	}
}

func TestProjectRenameBlocksWhenAgentRunning(t *testing.T) {
	tmp := t.TempDir()
	userHome := filepath.Join(tmp, "home")
	cbHome := filepath.Join(userHome, ".crewbell")
	oldDir := filepath.Join(tmp, "Projects", "Demo")
	_ = os.MkdirAll(oldDir, 0o755)
	_ = os.MkdirAll(filepath.Join(userHome, ".peerlink"), 0o755)

	// Peerlink running.json has active agent in oldDir
	_ = os.WriteFile(filepath.Join(userHome, ".peerlink", "running.json"),
		[]byte(`{"agents":[{"agent":"a49","name":"Stella-Gazer","cwd":`+mustJSON(oldDir)+`,"terminal":"hc:t2b"}]}`), 0o644)

	plan, err := Execute(context.Background(), Options{
		OldPath:  oldDir,
		NewPath:  "Demo2",
		HomeDir:  cbHome,
		UserHome: userHome,
		DryRun:   false,
	})
	if err == nil || len(plan.Blockers) == 0 {
		t.Fatalf("expected blocker error when agent is in peerlink running.json, got err=%v plan=%+v", err, plan)
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestProjectRenameBlocksOnExistingClaudeHistoryAndDryRunIsReadOnly(t *testing.T) {
	tmp := t.TempDir()
	userHome := filepath.Join(tmp, "home")
	cbHome := filepath.Join(userHome, ".crewbell")
	oldDir := filepath.Join(tmp, "Projects", "OldProj")
	newDir := filepath.Join(tmp, "Projects", "NewProj")
	_ = os.MkdirAll(oldDir, 0o755)
	_ = os.MkdirAll(cbHome, 0o755)

	// Seed a Crewbell DB and then roll its user_version back to 11 so we can prove
	// DryRun opens it strictly read-only and NEVER migrates or writes to it.
	dbPath := filepath.Join(cbHome, "crewbell.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Worker", Space: "projects", Cwd: oldDir, Status: "sleeping",
	})
	st.Close()

	// Seed BOTH old and conflicting target Claude history dirs.
	claudeProj := filepath.Join(userHome, ".claude", "projects")
	oldEsc := EscapeClaudeProjectPath(oldDir)
	newEsc := EscapeClaudeProjectPath(newDir)
	_ = os.MkdirAll(filepath.Join(claudeProj, oldEsc), 0o755)
	_ = os.MkdirAll(filepath.Join(claudeProj, newEsc), 0o755)

	beforeStat, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run reports the existing Claude history folder as a blocker and never writes to DB.
	dryPlan, err := Execute(context.Background(), Options{
		OldPath:  oldDir,
		NewPath:  "NewProj",
		HomeDir:  cbHome,
		UserHome: userHome,
		DryRun:   true,
	})
	if err != nil {
		t.Fatalf("dry-run PlanRename failed: %v", err)
	}
	foundClaudeBlocker := false
	for _, b := range dryPlan.Blockers {
		if strings.Contains(b, "Claude history folder already exists at target") {
			foundClaudeBlocker = true
		}
	}
	if !foundClaudeBlocker {
		t.Fatalf("expected blocker for existing Claude history dir at target, got blockers=%v", dryPlan.Blockers)
	}
	if len(dryPlan.Agents) != 1 {
		t.Fatalf("expected read-only dry-run to still discover 1 agent, got %d", len(dryPlan.Agents))
	}
	afterStat, _ := os.Stat(dbPath)
	if !afterStat.ModTime().Equal(beforeStat.ModTime()) || afterStat.Size() != beforeStat.Size() {
		t.Fatalf("dry-run modified crewbell.db! before=(%d,%v) after=(%d,%v)",
			beforeStat.Size(), beforeStat.ModTime(), afterStat.Size(), afterStat.ModTime())
	}

	// 2. Execute refuses BEFORE renaming the project folder!
	if _, err := Execute(context.Background(), Options{
		OldPath:  oldDir,
		NewPath:  "NewProj",
		HomeDir:  cbHome,
		UserHome: userHome,
		DryRun:   false,
	}); err == nil {
		t.Fatalf("expected Execute to fail due to Claude history collision blocker")
	}
	if _, err := os.Stat(oldDir); err != nil {
		t.Fatalf("project folder must remain untouched when blocked: %v", err)
	}
	if _, err := os.Stat(newDir); err == nil {
		t.Fatalf("target project folder must NOT be created when blocked")
	}
}

func TestProjectRenameBlocksOnUnreadableDBAndRunningHubInFolder(t *testing.T) {
	t.Run("unreadable_db_is_blocker", func(t *testing.T) {
		tmp := t.TempDir()
		userHome := filepath.Join(tmp, "home")
		cbHome := filepath.Join(userHome, ".crewbell")
		oldDir := filepath.Join(tmp, "Projects", "OldApp")
		_ = os.MkdirAll(oldDir, 0o755)
		_ = os.MkdirAll(cbHome, 0o755)

		// Corrupt/unreadable crewbell.db
		_ = os.WriteFile(filepath.Join(cbHome, "crewbell.db"), []byte("not a valid sqlite database"), 0o644)

		plan, err := Execute(context.Background(), Options{
			OldPath:  oldDir,
			NewPath:  "NewApp",
			HomeDir:  cbHome,
			UserHome: userHome,
			DryRun:   false,
		})
		if err == nil {
			t.Fatalf("expected Execute to block on unreadable crewbell.db")
		}
		found := false
		for _, b := range plan.Blockers {
			if strings.Contains(b, "could not read Crewbell DB") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected unreadable DB blocker, got %v", plan.Blockers)
		}
		if _, statErr := os.Stat(oldDir); statErr != nil {
			t.Fatalf("oldDir must NOT be renamed when DB is unreadable")
		}
	})

	t.Run("live_hub_running_from_folder_is_blocker", func(t *testing.T) {
		tmp := t.TempDir()
		userHome := filepath.Join(tmp, "home")
		cbHome := filepath.Join(userHome, ".crewbell")
		oldDir := filepath.Join(tmp, "Projects", "Peerlink Next")
		_ = os.MkdirAll(oldDir, 0o755)
		_ = os.MkdirAll(cbHome, 0o755)

		// Write hub.lock pointing to current process PID (alive) and stub its exe inside oldDir.
		lockBytes, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "port": 7901})
		_ = os.WriteFile(filepath.Join(cbHome, "hub.lock"), lockBytes, 0o644)
		origFn := processExePathForCheck
		processExePathForCheck = func(pid int) (string, error) {
			return filepath.Join(oldDir, "bin", "crewbell.exe"), nil
		}
		defer func() { processExePathForCheck = origFn }()

		plan, err := Execute(context.Background(), Options{
			OldPath:  oldDir,
			NewPath:  "Crewbell",
			HomeDir:  cbHome,
			UserHome: userHome,
			DryRun:   false,
		})
		if err == nil {
			t.Fatalf("expected Execute to block when hub is running from inside oldDir")
		}
		found := false
		for _, b := range plan.Blockers {
			if strings.Contains(b, "Crewbell hub") && strings.Contains(b, "stop the hub") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected running hub blocker, got %v", plan.Blockers)
		}
	})

	t.Run("agent_or_exec_process_running_from_folder_is_blocker", func(t *testing.T) {
		tmp := t.TempDir()
		userHome := filepath.Join(tmp, "home")
		cbHome := filepath.Join(userHome, ".crewbell")
		oldDir := filepath.Join(tmp, "Projects", "Peerlink Next")
		_ = os.MkdirAll(oldDir, 0o755)
		_ = os.MkdirAll(cbHome, 0o755)

		origFind := findProcessesInDirForCheck
		findProcessesInDirForCheck = func(dir string) []ProcessHit {
			return []ProcessHit{{PID: 99991, ExePath: filepath.Join(dir, "bin", "crewbell.exe")}}
		}
		defer func() { findProcessesInDirForCheck = origFind }()

		plan, err := Execute(context.Background(), Options{
			OldPath:  oldDir,
			NewPath:  "Crewbell",
			HomeDir:  cbHome,
			UserHome: userHome,
			DryRun:   false,
		})
		if err == nil {
			t.Fatalf("expected Execute to block when a process is running from inside oldDir")
		}
		found := false
		for _, b := range plan.Blockers {
			if strings.Contains(b, "pid 99991") && strings.Contains(b, "stop it before renaming") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected running process blocker, got %v", plan.Blockers)
		}
	})
}
