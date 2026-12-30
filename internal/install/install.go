package install

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/projectrename"
	"github.com/crewbell/crewbell/internal/store"
	_ "modernc.org/sqlite"
)

const DefaultKeepBuilds = 3

// FixedAppDir returns <home>/app (e.g. %USERPROFILE%\.crewbell\app).
func FixedAppDir(homeDir string) string {
	return filepath.Join(homeDir, "app")
}

// FixedCurrentLink returns <home>/app/current.
func FixedCurrentLink(homeDir string) string {
	return filepath.Join(FixedAppDir(homeDir), "current")
}

// FixedExePath returns <home>/app/current/bin/crewbell[.exe].
func FixedExePath(homeDir string) string {
	return filepath.Join(FixedCurrentLink(homeDir), "bin", exeName())
}

// BuildMeta is stored at <home>/app/builds/<buildID>/meta.json.
type BuildMeta struct {
	BuildID          string `json:"build_id"`
	SchemaVersion    int    `json:"schema_version"`
	SHA256           string `json:"sha256"`
	InstalledAt      string `json:"installed_at"`
	PreUpgradeBackup string `json:"pre_upgrade_backup,omitempty"`
}

// History tracks installed builds in <home>/app/history.json.
type History struct {
	ActiveBuildID string   `json:"active_build_id"`
	History       []string `json:"history"` // most-recent-last list of activated build IDs
}

// InstallOptions configures `crewbell install`.
type InstallOptions struct {
	SourceExe     string
	PluginsDir    string // directory containing claude-code/ and agy/ (optional)
	BuildID       string // optional; defaults to short sha256
	SchemaVersion int    // optional; defaults to store.CurrentSchemaVersion
	HomeDir       string // Crewbell data dir (default ~/.crewbell)
	UserHome      string // OS user home dir (for ~/.gemini and ~/.local/bin)
	Port          int
	DryRun        bool
	Restart       bool // false = stage only (never switches app/current or touches live state)
	KeepBuilds    int  // minimum 3

	// Test/CLI hooks
	StopHub            func() error
	StartHub           func(exePath string) error
	CheckHealth        func() error
	FindProcessesInDir func(dir string) []projectrename.ProcessHit
}

// InstallReport summarizes what `crewbell install` did (or would do on --dry-run).
type InstallReport struct {
	DryRun             bool     `json:"dry_run"`
	StagedOnly         bool     `json:"staged_only"`
	BuildID            string   `json:"build_id"`
	BuildDir           string   `json:"build_dir"`
	CurrentLink        string   `json:"current_link"`
	BackupPath         string   `json:"backup_path,omitempty"`
	AgyPluginSynced    bool     `json:"agy_plugin_synced"`
	LaunchersUpdated   bool     `json:"launchers_updated"`
	Restarted          bool     `json:"restarted"`
	PrunedBuilds       []string `json:"pruned_builds,omitempty"`
	SkippedInUseBuilds []string `json:"skipped_in_use_builds,omitempty"`
	Changes            []string `json:"changes"`
}

// RollbackOptions configures `crewbell rollback`.
type RollbackOptions struct {
	TargetBuildID string // optional; defaults to previous active build in history.json
	HomeDir       string
	UserHome      string
	Port          int
	DryRun        bool
	Restart       bool

	StopHub     func() error
	StartHub    func(exePath string) error
	CheckHealth func() error
}

// RollbackReport summarizes what `crewbell rollback` did (or would do on --dry-run).
type RollbackReport struct {
	DryRun              bool     `json:"dry_run"`
	FromBuildID         string   `json:"from_build_id,omitempty"`
	ToBuildID           string   `json:"to_build_id"`
	BuildDir            string   `json:"build_dir"`
	CurrentLink         string   `json:"current_link"`
	AgyPluginSynced     bool     `json:"agy_plugin_synced"`
	Restarted           bool     `json:"restarted"`
	DBUserVersion       int      `json:"db_user_version,omitempty"`
	DBMinReader         int      `json:"db_min_reader,omitempty"`
	TargetSchemaVersion int      `json:"target_schema_version,omitempty"`
	SuggestedBackup     string   `json:"suggested_backup,omitempty"`
	Changes             []string `json:"changes"`
}

// Install stages a Crewbell build into <home>/app/builds/<buildID>/.
// When Restart=false, it ONLY stages the build and leaves app/current, ~/.gemini, launchers, and the DB untouched.
// When Restart=true, it backs up crewbell.db, stops the hub, switches app/current, syncs ~/.gemini's agy plugin copy
// and ~/.local/bin launchers, starts the hub, and prunes old builds (keeping >=3 and never deleting in-use builds).
func Install(ctx context.Context, opts InstallOptions) (InstallReport, error) {
	if strings.TrimSpace(opts.SourceExe) == "" {
		return InstallReport{}, fmt.Errorf("source executable is required")
	}
	if strings.TrimSpace(opts.HomeDir) == "" {
		return InstallReport{}, fmt.Errorf("home directory is required")
	}
	if opts.SchemaVersion <= 0 {
		opts.SchemaVersion = store.CurrentSchemaVersion
	}
	if opts.KeepBuilds < DefaultKeepBuilds {
		opts.KeepBuilds = DefaultKeepBuilds
	}
	if opts.FindProcessesInDir == nil {
		opts.FindProcessesInDir = projectrename.FindProcessesInDir
	}

	sha, err := fileSHA256(opts.SourceExe)
	if err != nil {
		return InstallReport{}, fmt.Errorf("read source binary %s: %w", opts.SourceExe, err)
	}
	buildID := sanitizeBuildID(opts.BuildID)
	if buildID == "" {
		buildID = sha[:12]
	}

	appDir := FixedAppDir(opts.HomeDir)
	buildsDir := filepath.Join(appDir, "builds")
	buildDir := filepath.Join(buildsDir, buildID)
	currentLink := FixedCurrentLink(opts.HomeDir)
	fixedExe := FixedExePath(opts.HomeDir)

	rep := InstallReport{
		DryRun:      opts.DryRun,
		StagedOnly:  !opts.Restart,
		BuildID:     buildID,
		BuildDir:    buildDir,
		CurrentLink: currentLink,
	}

	rep.Changes = append(rep.Changes, fmt.Sprintf("stage binary %s -> %s", opts.SourceExe, filepath.Join(buildDir, "bin", exeName())))
	if opts.PluginsDir != "" {
		rep.Changes = append(rep.Changes, fmt.Sprintf("stage plugins from %s -> %s", opts.PluginsDir, filepath.Join(buildDir, "plugins")))
	}
	if opts.Restart {
		dbPath := filepath.Join(opts.HomeDir, "crewbell.db")
		if _, err := os.Stat(dbPath); err == nil {
			backupPath := filepath.Join(opts.HomeDir, fmt.Sprintf("crewbell.db.bak-%s-before-%s", time.Now().Format("20060102-150405"), buildID))
			rep.BackupPath = backupPath
			rep.Changes = append(rep.Changes, fmt.Sprintf("backup database %s -> %s", dbPath, backupPath))
		}
		rep.Changes = append(rep.Changes, fmt.Sprintf("switch junction %s -> %s", currentLink, buildDir))
		if opts.UserHome != "" {
			agyTarget := filepath.Join(opts.UserHome, ".gemini", "config", "plugins", "crewbell")
			rep.Changes = append(rep.Changes, fmt.Sprintf("sync agy plugin copy -> %s (pointing to %s)", agyTarget, fixedExe))
			rep.Changes = append(rep.Changes, fmt.Sprintf("update launchers in %s -> %s", filepath.Join(opts.UserHome, ".local", "bin"), fixedExe))
		}
		rep.Changes = append(rep.Changes, fmt.Sprintf("restart hub from %s", fixedExe))
	} else {
		rep.Changes = append(rep.Changes, "stage-only (no --restart): app/current, ~/.gemini, launchers, and hub left unchanged")
	}

	if opts.DryRun {
		return rep, nil
	}

	// 1. Stage immutable build directory (stage to temp dir then rename so it is never half-written).
	if _, err := os.Stat(buildDir); os.IsNotExist(err) {
		if err := os.MkdirAll(buildsDir, 0o755); err != nil {
			return rep, err
		}
		stageDir := filepath.Join(buildsDir, ".staging-"+buildID+"-"+fmt.Sprint(time.Now().UnixNano()))
		if err := os.MkdirAll(filepath.Join(stageDir, "bin"), 0o755); err != nil {
			return rep, err
		}
		if err := copyFile(opts.SourceExe, filepath.Join(stageDir, "bin", exeName()), 0o755); err != nil {
			_ = os.RemoveAll(stageDir)
			return rep, fmt.Errorf("copy binary: %w", err)
		}
		if opts.PluginsDir != "" {
			for _, sub := range []string{"claude-code", "agy"} {
				srcSub := filepath.Join(opts.PluginsDir, sub)
				if fi, sErr := os.Stat(srcSub); sErr == nil && fi.IsDir() {
					if err := copyDir(srcSub, filepath.Join(stageDir, "plugins", sub)); err != nil {
						_ = os.RemoveAll(stageDir)
						return rep, fmt.Errorf("copy plugin %s: %w", sub, err)
					}
				}
			}
		}
		meta := BuildMeta{
			BuildID:          buildID,
			SchemaVersion:    opts.SchemaVersion,
			SHA256:           sha,
			InstalledAt:      time.Now().UTC().Format(time.RFC3339),
			PreUpgradeBackup: rep.BackupPath,
		}
		if err := writeJSONFile(filepath.Join(stageDir, "meta.json"), meta); err != nil {
			_ = os.RemoveAll(stageDir)
			return rep, err
		}
		if err := os.Rename(stageDir, buildDir); err != nil {
			_ = os.RemoveAll(stageDir)
			return rep, fmt.Errorf("finalize build dir %s: %w", buildDir, err)
		}
	}

	if !opts.Restart {
		return rep, nil
	}

	// 2. Back up crewbell.db BEFORE switching & restarting.
	dbPath := filepath.Join(opts.HomeDir, "crewbell.db")
	if rep.BackupPath != "" {
		if err := backupSQLiteDB(ctx, dbPath, rep.BackupPath); err != nil {
			return rep, fmt.Errorf("backup crewbell.db: %w", err)
		}
		// Persist PreUpgradeBackup in meta.json so rollback can suggest it if needed.
		if meta, mErr := readBuildMeta(buildDir); mErr == nil {
			meta.PreUpgradeBackup = rep.BackupPath
			_ = writeJSONFile(filepath.Join(buildDir, "meta.json"), meta)
		}
	}

	// 3. Stop running hub before switching.
	if opts.StopHub != nil {
		_ = opts.StopHub()
	}

	// 4. Switch app/current junction to buildDir.
	if err := SetCurrentLink(currentLink, buildDir); err != nil {
		return rep, err
	}

	// 5. Sync agy's own plugin copy in ~/.gemini/config/plugins/crewbell and ~/.local/bin launchers.
	if opts.UserHome != "" {
		if err := syncAgyPluginCopy(filepath.Join(buildDir, "plugins", "agy"), opts.UserHome, fixedExe); err != nil {
			return rep, fmt.Errorf("sync agy plugin: %w", err)
		}
		rep.AgyPluginSynced = true
		if err := writeLaunchers(opts.UserHome, fixedExe); err != nil {
			return rep, fmt.Errorf("update launchers: %w", err)
		}
		rep.LaunchersUpdated = true
	}

	// 6. Start hub from the fixed path and verify health.
	if opts.StartHub != nil {
		if err := opts.StartHub(fixedExe); err != nil {
			return rep, fmt.Errorf("start hub: %w", err)
		}
		if opts.CheckHealth != nil {
			if err := opts.CheckHealth(); err != nil {
				return rep, fmt.Errorf("hub health check after install: %w", err)
			}
		}
		rep.Restarted = true
	}

	// 7. Record active build in history.json.
	hist := readHistory(appDir)
	hist.ActiveBuildID = buildID
	if len(hist.History) == 0 || hist.History[len(hist.History)-1] != buildID {
		hist.History = append(hist.History, buildID)
	}
	_ = writeJSONFile(filepath.Join(appDir, "history.json"), hist)

	// 8. Prune old builds beyond KeepBuilds (minimum 3), NEVER deleting any build with a running process.
	pruned, skipped := pruneOldBuilds(buildsDir, hist, opts.KeepBuilds, opts.FindProcessesInDir)
	rep.PrunedBuilds = pruned
	rep.SkippedInUseBuilds = skipped
	return rep, nil
}

// Rollback switches app/current AND ~/.gemini's agy plugin copy back to the previous build
// (or TargetBuildID), checking the database's db_min_reader_version BEFORE switching.
func Rollback(ctx context.Context, opts RollbackOptions) (RollbackReport, error) {
	if strings.TrimSpace(opts.HomeDir) == "" {
		return RollbackReport{}, fmt.Errorf("home directory is required")
	}
	appDir := FixedAppDir(opts.HomeDir)
	buildsDir := filepath.Join(appDir, "builds")
	currentLink := FixedCurrentLink(opts.HomeDir)
	fixedExe := FixedExePath(opts.HomeDir)
	hist := readHistory(appDir)

	fromID := hist.ActiveBuildID
	targetID := sanitizeBuildID(opts.TargetBuildID)
	if targetID == "" {
		for i := len(hist.History) - 1; i >= 0; i-- {
			if hist.History[i] != fromID {
				targetID = hist.History[i]
				break
			}
		}
	}
	if targetID == "" {
		return RollbackReport{}, fmt.Errorf("no previous build found in %s to roll back to", filepath.Join(appDir, "history.json"))
	}

	targetDir := filepath.Join(buildsDir, targetID)
	if fi, err := os.Stat(targetDir); err != nil || !fi.IsDir() {
		return RollbackReport{}, fmt.Errorf("target build directory %s does not exist", targetDir)
	}
	targetMeta, _ := readBuildMeta(targetDir)

	rep := RollbackReport{
		DryRun:              opts.DryRun,
		FromBuildID:         fromID,
		ToBuildID:           targetID,
		BuildDir:            targetDir,
		CurrentLink:         currentLink,
		TargetSchemaVersion: targetMeta.SchemaVersion,
	}

	// Find any pre-upgrade backup from the current build in case DB is incompatible.
	if fromID != "" {
		if fromMeta, err := readBuildMeta(filepath.Join(buildsDir, fromID)); err == nil && fromMeta.PreUpgradeBackup != "" {
			rep.SuggestedBackup = fromMeta.PreUpgradeBackup
		}
	}

	// Guard: check database min_reader BEFORE switching anything!
	dbPath := filepath.Join(opts.HomeDir, "crewbell.db")
	if _, err := os.Stat(dbPath); err == nil {
		uVer, minR, err := store.ReadDBSchemaInfo(dbPath)
		if err != nil {
			return rep, fmt.Errorf("inspect database schema before rollback: %w", err)
		}
		rep.DBUserVersion = uVer
		rep.DBMinReader = minR
		if minR > 0 && targetMeta.SchemaVersion > 0 && targetMeta.SchemaVersion < minR {
			backupHint := "restore a pre-migration backup of crewbell.db"
			if rep.SuggestedBackup != "" {
				backupHint = fmt.Sprintf("restore pre-migration backup %s (warning: messages, tasks, and inbox changes made since that backup would be lost)", rep.SuggestedBackup)
			}
			return rep, fmt.Errorf("cannot roll back to build %s (supports schema up to v%d): database requires schema >= v%d (current v%d); %s",
				targetID, targetMeta.SchemaVersion, minR, uVer, backupHint)
		}
	}

	rep.Changes = append(rep.Changes, fmt.Sprintf("switch junction %s -> %s", currentLink, targetDir))
	if opts.UserHome != "" {
		agyTarget := filepath.Join(opts.UserHome, ".gemini", "config", "plugins", "crewbell")
		rep.Changes = append(rep.Changes, fmt.Sprintf("restore agy plugin copy from %s -> %s", filepath.Join(targetDir, "plugins", "agy"), agyTarget))
	}
	if opts.Restart {
		rep.Changes = append(rep.Changes, fmt.Sprintf("restart hub from %s", fixedExe))
	}

	if opts.DryRun {
		return rep, nil
	}

	if opts.Restart && opts.StopHub != nil {
		_ = opts.StopHub()
	}

	if err := SetCurrentLink(currentLink, targetDir); err != nil {
		return rep, err
	}

	if opts.UserHome != "" {
		if err := syncAgyPluginCopy(filepath.Join(targetDir, "plugins", "agy"), opts.UserHome, fixedExe); err != nil {
			return rep, fmt.Errorf("restore agy plugin: %w", err)
		}
		rep.AgyPluginSynced = true
	}

	hist.ActiveBuildID = targetID
	hist.History = append(hist.History, targetID)
	_ = writeJSONFile(filepath.Join(appDir, "history.json"), hist)

	if opts.Restart && opts.StartHub != nil {
		if err := opts.StartHub(fixedExe); err != nil {
			return rep, fmt.Errorf("start hub after rollback: %w", err)
		}
		if opts.CheckHealth != nil {
			if err := opts.CheckHealth(); err != nil {
				return rep, fmt.Errorf("hub health check after rollback: %w", err)
			}
		}
		rep.Restarted = true
	}

	return rep, nil
}

func pruneOldBuilds(buildsDir string, hist History, keep int, findProcs func(string) []projectrename.ProcessHit) (pruned, skipped []string) {
	if keep < DefaultKeepBuilds {
		keep = DefaultKeepBuilds
	}
	entries, err := os.ReadDir(buildsDir)
	if err != nil {
		return nil, nil
	}
	protected := map[string]bool{}
	if hist.ActiveBuildID != "" {
		protected[hist.ActiveBuildID] = true
	}
	// Protect the most recent `keep` distinct builds from history.
	for i := len(hist.History) - 1; i >= 0 && len(protected) < keep; i-- {
		if id := hist.History[i]; id != "" {
			protected[id] = true
		}
	}
	// Collect remaining build dirs sorted newest-first by ModTime so even non-history dirs respect keep.
	type cand struct {
		name string
		path string
		mod  time.Time
	}
	var dirs []cand
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".staging-") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		dirs = append(dirs, cand{name: e.Name(), path: filepath.Join(buildsDir, e.Name()), mod: fi.ModTime()})
	}
	// If total builds <= keep, prune nothing.
	if len(dirs) <= keep {
		return nil, nil
	}
	// Sort oldest first.
	for i := 0; i < len(dirs); i++ {
		for j := i + 1; j < len(dirs); j++ {
			if dirs[j].mod.Before(dirs[i].mod) {
				dirs[i], dirs[j] = dirs[j], dirs[i]
			}
		}
	}
	remaining := len(dirs)
	for _, d := range dirs {
		if remaining <= keep {
			break
		}
		if protected[d.name] {
			continue
		}
		if findProcs != nil && len(findProcs(d.path)) > 0 {
			skipped = append(skipped, d.name)
			continue
		}
		if err := os.RemoveAll(d.path); err == nil {
			pruned = append(pruned, d.name)
			remaining--
		}
	}
	return pruned, skipped
}

func syncAgyPluginCopy(srcAgyDir, userHome, fixedExe string) error {
	parentDir := filepath.Join(userHome, ".gemini", "config", "plugins")
	dstDir := filepath.Join(parentDir, "crewbell")
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return err
	}
	stageDir := filepath.Join(parentDir, fmt.Sprintf(".crewbell-staging-%d", time.Now().UnixNano()))
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return err
	}
	if fi, err := os.Stat(srcAgyDir); err == nil && fi.IsDir() {
		if err := copyDir(srcAgyDir, stageDir); err != nil {
			_ = os.RemoveAll(stageDir)
			return err
		}
	}
	// Write hooks.json and mcp_config.json pointing to fixedExe.
	exeJSON, _ := json.Marshal(fixedExe)
	cmdQuoted := fmt.Sprintf(`"%s"`, fixedExe)
	cmdHook := func(ev string) string {
		b, _ := json.Marshal(cmdQuoted + " hook " + ev)
		return string(b)
	}
	hooksJSON := fmt.Sprintf(`{
  "hooks": {
    "SessionStart": [{ "type": "command", "command": %s, "timeout": 15 }],
    "PreInvocation": [{ "type": "command", "command": %s, "timeout": 15 }],
    "Stop": [{ "type": "command", "command": %s, "timeout": 15 }],
    "PreToolUse": [{ "matcher": "mcp_crewbell_.*|call_mcp_tool", "hooks": [{ "type": "command", "command": %s, "timeout": 10 }] }]
  }
}
`, cmdHook("SessionStart"), cmdHook("PreInvocation"), cmdHook("Stop"), cmdHook("PreToolUse"))
	if err := os.WriteFile(filepath.Join(stageDir, "hooks.json"), []byte(hooksJSON), 0o644); err != nil {
		_ = os.RemoveAll(stageDir)
		return err
	}
	mcpJSON := fmt.Sprintf(`{"mcpServers":{"crewbell":{"command":%s,"args":["mcp"]}}}`+"\n", string(exeJSON))
	if err := os.WriteFile(filepath.Join(stageDir, "mcp_config.json"), []byte(mcpJSON), 0o644); err != nil {
		_ = os.RemoveAll(stageDir)
		return err
	}
	// Swap staged directory into place so stale files from another build are never left behind.
	backupDir := dstDir + ".prev"
	_ = os.RemoveAll(backupDir)
	hadOld := false
	if _, err := os.Stat(dstDir); err == nil {
		if err := os.Rename(dstDir, backupDir); err != nil {
			_ = os.RemoveAll(stageDir)
			return err
		}
		hadOld = true
	}
	if err := os.Rename(stageDir, dstDir); err != nil {
		if hadOld {
			_ = os.Rename(backupDir, dstDir)
		}
		_ = os.RemoveAll(stageDir)
		return err
	}
	if hadOld {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

func writeLaunchers(userHome, fixedExe string) error {
	binDir := filepath.Join(userHome, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		cmdContent := fmt.Sprintf("@echo off\r\n\"%s\" %%*\r\n", fixedExe)
		if err := os.WriteFile(filepath.Join(binDir, "crewbell.cmd"), []byte(cmdContent), 0o644); err != nil {
			return err
		}
		bashPath := toGitBashPath(fixedExe)
		shContent := fmt.Sprintf("#!/bin/sh\nexec \"%s\" \"$@\"\n", bashPath)
		return os.WriteFile(filepath.Join(binDir, "crewbell"), []byte(shContent), 0o755)
	}
	shContent := fmt.Sprintf("#!/bin/sh\nexec \"%s\" \"$@\"\n", fixedExe)
	return os.WriteFile(filepath.Join(binDir, "crewbell"), []byte(shContent), 0o755)
}

func toGitBashPath(winPath string) string {
	p := filepath.ToSlash(filepath.Clean(winPath))
	if len(p) >= 2 && p[1] == ':' {
		return "/" + strings.ToLower(p[:1]) + p[2:]
	}
	return p
}

func backupSQLiteDB(ctx context.Context, srcPath, dstPath string) error {
	dsn := "file:" + filepath.ToSlash(srcPath) + "?mode=ro&_pragma=busy_timeout(3000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	escaped := strings.ReplaceAll(filepath.ToSlash(dstPath), "'", "''")
	_, err = db.ExecContext(ctx, fmt.Sprintf(`VACUUM INTO '%s'`, escaped))
	return err
}

func readBuildMeta(buildDir string) (BuildMeta, error) {
	var m BuildMeta
	b, err := os.ReadFile(filepath.Join(buildDir, "meta.json"))
	if err != nil {
		return m, err
	}
	err = json.Unmarshal(b, &m)
	return m, err
}

func readHistory(appDir string) History {
	var h History
	if b, err := os.ReadFile(filepath.Join(appDir, "history.json")); err == nil {
		_ = json.Unmarshal(b, &h)
	}
	return h
}

func writeJSONFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func sanitizeBuildID(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	closeErr := out.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(path, target, info.Mode())
	})
}
