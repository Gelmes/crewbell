package install

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/projectrename"
	"github.com/crewbell/crewbell/internal/store"
)

func makeFakeBuildSource(t *testing.T, dir, label string) (exePath, pluginsDir string) {
	t.Helper()
	exePath = filepath.Join(dir, label+"-"+exeName())
	if err := os.WriteFile(exePath, []byte("fake-binary-"+label), 0o755); err != nil {
		t.Fatal(err)
	}
	pluginsDir = filepath.Join(dir, "plugins-"+label)
	_ = os.MkdirAll(filepath.Join(pluginsDir, "claude-code"), 0o755)
	_ = os.MkdirAll(filepath.Join(pluginsDir, "agy", "rules"), 0o755)
	_ = os.WriteFile(filepath.Join(pluginsDir, "claude-code", "marker.txt"), []byte("claude-"+label), 0o644)
	_ = os.WriteFile(filepath.Join(pluginsDir, "agy", "rules", "AGENTS.md"), []byte("agy-"+label), 0o644)
	return exePath, pluginsDir
}

func TestInstallDryRunAndStageOnlyWriteNothingLive(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	userHome := filepath.Join(tmp, "user")
	cbHome := filepath.Join(userHome, ".crewbell")
	_ = os.MkdirAll(cbHome, 0o755)

	st, err := store.Open(filepath.Join(cbHome, "crewbell.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	exe1, plugs1 := makeFakeBuildSource(t, tmp, "b1")

	// 1. --dry-run writes NOTHING at all.
	dryRep, err := Install(ctx, InstallOptions{
		SourceExe:  exe1,
		PluginsDir: plugs1,
		BuildID:    "build1",
		HomeDir:    cbHome,
		UserHome:   userHome,
		DryRun:     true,
		Restart:    true,
	})
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if !dryRep.DryRun || len(dryRep.Changes) < 4 {
		t.Fatalf("expected detailed dry-run changes, got %+v", dryRep)
	}
	if _, err := os.Stat(FixedAppDir(cbHome)); !os.IsNotExist(err) {
		t.Fatalf("dry-run must NOT create app dir")
	}

	// 2. Stage-only (Restart=false) creates builds/build1 but does NOT create app/current or touch ~/.gemini.
	stageRep, err := Install(ctx, InstallOptions{
		SourceExe:  exe1,
		PluginsDir: plugs1,
		BuildID:    "build1",
		HomeDir:    cbHome,
		UserHome:   userHome,
		DryRun:     false,
		Restart:    false,
	})
	if err != nil {
		t.Fatalf("stage-only install failed: %v", err)
	}
	if !stageRep.StagedOnly {
		t.Fatalf("expected StagedOnly=true")
	}
	if _, err := os.Stat(filepath.Join(stageRep.BuildDir, "bin", exeName())); err != nil {
		t.Fatalf("staged binary missing: %v", err)
	}
	if _, err := os.Lstat(FixedCurrentLink(cbHome)); !os.IsNotExist(err) {
		t.Fatalf("stage-only must NOT create app/current junction")
	}
	if _, err := os.Stat(filepath.Join(userHome, ".gemini")); !os.IsNotExist(err) {
		t.Fatalf("stage-only must NOT touch ~/.gemini")
	}
}

func TestInstallSwitchRollbackAndDBMinReaderGuard(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	userHome := filepath.Join(tmp, "user")
	cbHome := filepath.Join(userHome, ".crewbell")
	_ = os.MkdirAll(cbHome, 0o755)

	dbPath := filepath.Join(cbHome, "crewbell.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	exe1, plugs1 := makeFakeBuildSource(t, tmp, "b1")
	exe2, plugs2 := makeFakeBuildSource(t, tmp, "b2")

	// 1. Install build1 (schema v14) with Restart=true.
	rep1, err := Install(ctx, InstallOptions{
		SourceExe:     exe1,
		PluginsDir:    plugs1,
		BuildID:       "aaa1111",
		SchemaVersion: 14,
		HomeDir:       cbHome,
		UserHome:      userHome,
		Restart:       true,
		StopHub:       func() error { return nil },
		StartHub:      func(string) error { return nil },
		CheckHealth:   func() error { return nil },
		FindProcessesInDir: func(string) []projectrename.ProcessHit {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("install build1 failed: %v", err)
	}
	if !rep1.Restarted || !rep1.AgyPluginSynced || !rep1.LaunchersUpdated || rep1.BackupPath == "" {
		t.Fatalf("unexpected rep1: %+v", rep1)
	}
	if _, err := os.Stat(rep1.BackupPath); err != nil {
		t.Fatalf("DB backup file missing: %v", err)
	}
	// Verify ResolveRealExePath turns app/current/bin/crewbell.exe into app/builds/aaa1111/bin/crewbell.exe.
	resolved := ResolveRealExePath(FixedExePath(cbHome))
	if !strings.Contains(strings.ToLower(resolved), "aaa1111") {
		t.Fatalf("expected ResolveRealExePath to point into builds/aaa1111, got %q", resolved)
	}

	// 2. Install build2 (schema v15) with Restart=true.
	rep2, err := Install(ctx, InstallOptions{
		SourceExe:     exe2,
		PluginsDir:    plugs2,
		BuildID:       "bbb2222",
		SchemaVersion: 15,
		HomeDir:       cbHome,
		UserHome:      userHome,
		Restart:       true,
		StopHub:       func() error { return nil },
		StartHub:      func(string) error { return nil },
		CheckHealth:   func() error { return nil },
		FindProcessesInDir: func(string) []projectrename.ProcessHit {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("install build2 failed: %v", err)
	}
	agyRules, _ := os.ReadFile(filepath.Join(userHome, ".gemini", "config", "plugins", "crewbell", "rules", "AGENTS.md"))
	if string(agyRules) != "agy-b2" {
		t.Fatalf("expected agy plugin synced to b2, got %q", string(agyRules))
	}

	// 3. Rollback --dry-run writes nothing.
	rbDry, err := Rollback(ctx, RollbackOptions{
		HomeDir: cbHome, UserHome: userHome, DryRun: true, Restart: true,
	})
	if err != nil || !rbDry.DryRun || rbDry.ToBuildID != "aaa1111" {
		t.Fatalf("rollback dry-run failed: %+v err=%v", rbDry, err)
	}
	if target, _ := ReadLinkTarget(FixedCurrentLink(cbHome)); !strings.Contains(strings.ToLower(target), "bbb2222") {
		t.Fatalf("rollback dry-run must NOT switch junction; target=%q", target)
	}

	// 4. Rollback switches exe + plugins + ~/.gemini agy plugin copy back to aaa1111 together!
	rbRep, err := Rollback(ctx, RollbackOptions{
		HomeDir:     cbHome,
		UserHome:    userHome,
		Restart:     true,
		StopHub:     func() error { return nil },
		StartHub:    func(string) error { return nil },
		CheckHealth: func() error { return nil },
	})
	if err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	if rbRep.ToBuildID != "aaa1111" || !rbRep.AgyPluginSynced || !rbRep.Restarted {
		t.Fatalf("unexpected rollback report: %+v", rbRep)
	}
	agyRulesAfter, _ := os.ReadFile(filepath.Join(userHome, ".gemini", "config", "plugins", "crewbell", "rules", "AGENTS.md"))
	if string(agyRulesAfter) != "agy-b1" {
		t.Fatalf("expected agy plugin restored to b1 on rollback, got %q", string(agyRulesAfter))
	}

	// 5. Simulate a breaking migration raising db_min_reader_version to 15 -> rollback to aaa1111 (v14) MUST refuse BEFORE switching!
	// First switch back to bbb2222, then raise db_min_reader_version to 15.
	_, _ = Rollback(ctx, RollbackOptions{TargetBuildID: "bbb2222", HomeDir: cbHome, UserHome: userHome})
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = st2.SetConfig(ctx, store.MinReaderConfigKey, "15")
	st2.Close()

	rbBlocked, err := Rollback(ctx, RollbackOptions{
		TargetBuildID: "aaa1111",
		HomeDir:       cbHome,
		UserHome:      userHome,
		Restart:       true,
	})
	if err == nil || !strings.Contains(err.Error(), "requires schema >= v15") {
		t.Fatalf("expected rollback refused due to db_min_reader_version=15, got err=%v rep=%+v", err, rbBlocked)
	}
	if rbBlocked.SuggestedBackup != rep2.BackupPath {
		t.Fatalf("expected SuggestedBackup=%q, got %q", rep2.BackupPath, rbBlocked.SuggestedBackup)
	}
	// Junction MUST still point to bbb2222 (refused BEFORE switching!).
	if target, _ := ReadLinkTarget(FixedCurrentLink(cbHome)); !strings.Contains(strings.ToLower(target), "bbb2222") {
		t.Fatalf("failed rollback must NOT switch junction; target=%q", target)
	}
}

func TestInstallPruneKeepsAtLeastThreeAndNeverDeletesInUseBuild(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	userHome := filepath.Join(tmp, "user")
	cbHome := filepath.Join(userHome, ".crewbell")
	_ = os.MkdirAll(cbHome, 0o755)

	inUseBuild := "b1"
	for _, id := range []string{"b1", "b2", "b3", "b4", "b5"} {
		exe, plugs := makeFakeBuildSource(t, tmp, id)
		rep, err := Install(ctx, InstallOptions{
			SourceExe:  exe,
			PluginsDir: plugs,
			BuildID:    id,
			HomeDir:    cbHome,
			UserHome:   userHome,
			Restart:    true,
			KeepBuilds: 3,
			FindProcessesInDir: func(dir string) []projectrename.ProcessHit {
				if strings.HasSuffix(strings.ToLower(dir), string(os.PathSeparator)+inUseBuild) {
					return []projectrename.ProcessHit{{PID: 77777, ExePath: filepath.Join(dir, "bin", exeName())}}
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("install %s failed: %v", id, err)
		}
		if id == "b5" {
			// b1 must be skipped (in use), b2 pruned, b3/b4/b5 kept.
			if _, err := os.Stat(filepath.Join(FixedAppDir(cbHome), "builds", "b1")); err != nil {
				t.Fatalf("in-use build b1 must NEVER be deleted")
			}
			if _, err := os.Stat(filepath.Join(FixedAppDir(cbHome), "builds", "b2")); !os.IsNotExist(err) {
				t.Fatalf("unused old build b2 should have been pruned; rep=%+v", rep)
			}
			for _, kept := range []string{"b3", "b4", "b5"} {
				if _, err := os.Stat(filepath.Join(FixedAppDir(cbHome), "builds", kept)); err != nil {
					t.Fatalf("expected last 3 build %s to be kept", kept)
				}
			}
		}
	}
}
