package projectrename

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/lifecycle"
	"github.com/crewbell/crewbell/internal/store"
	_ "modernc.org/sqlite"
)

// processExePathForCheck and findProcessesInDirForCheck are overridable in tests.
var (
	processExePathForCheck     = processExecutablePath
	findProcessesInDirForCheck = FindProcessesInDir
)

// Options configures a project folder rename operation.
type Options struct {
	OldPath  string
	NewPath  string
	HomeDir  string // Crewbell data dir (default ~/.crewbell)
	UserHome string // OS user home dir (default os.UserHomeDir())
	DryRun   bool
	Force    bool
	UndoFile string
}

// ClaudeDirRename describes one ~/.claude/projects/<escaped> directory rename.
type ClaudeDirRename struct {
	OldDir string `json:"old_dir"`
	NewDir string `json:"new_dir"`
}

// AgentCwdChange describes one Crewbell agent cwd update.
type AgentCwdChange struct {
	AgentID string `json:"agent_id"`
	Name    string `json:"name"`
	OldCwd  string `json:"old_cwd"`
	NewCwd  string `json:"new_cwd"`
}

// SchedulePathChange describes one Crewbell schedule path update.
type SchedulePathChange struct {
	ScheduleID    string `json:"schedule_id"`
	TargetName    string `json:"target_name"`
	OldCwd        string `json:"old_cwd,omitempty"`
	NewCwd        string `json:"new_cwd,omitempty"`
	OldPromptFile string `json:"old_prompt_file,omitempty"`
	NewPromptFile string `json:"new_prompt_file,omitempty"`
	OldGateCmd    string `json:"old_gate_cmd,omitempty"`
	NewGateCmd    string `json:"new_gate_cmd,omitempty"`
	OldPrompt     string `json:"old_prompt,omitempty"`
	NewPrompt     string `json:"new_prompt,omitempty"`
}

// RailwayKeyChange describes a ~/.railway/config.json key + projectPath update.
type RailwayKeyChange struct {
	Section        string `json:"section"` // "projects" | "linkedFunctions"
	OldKey         string `json:"old_key"`
	NewKey         string `json:"new_key"`
	OldProjectPath string `json:"old_project_path,omitempty"`
	NewProjectPath string `json:"new_project_path,omitempty"`
}

// JunctionChange describes a junction/symlink whose target is rewritten.
type JunctionChange struct {
	LinkPath  string `json:"link_path"` // path after folder rename
	OldTarget string `json:"old_target"`
	NewTarget string `json:"new_target"`
}

// Plan is the full dry-run / execution report for a project rename.
type Plan struct {
	OldPath          string               `json:"old_path"`
	NewPath          string               `json:"new_path"`
	DryRun           bool                 `json:"dry_run"`
	UndoFile         string               `json:"undo_file,omitempty"`
	ClaudeDirs       []ClaudeDirRename    `json:"claude_dirs"`
	Agents           []AgentCwdChange     `json:"agents"`
	Schedules        []SchedulePathChange `json:"schedules"`
	RailwayKeys      []RailwayKeyChange   `json:"railway_keys"`
	Worktrees        []string             `json:"worktrees"`
	Junctions        []JunctionChange     `json:"junctions"`
	PeerlinkWarnings []string             `json:"peerlink_warnings,omitempty"`
	Warnings         []string             `json:"warnings,omitempty"`
	Blockers         []string             `json:"blockers,omitempty"`
}

// UndoManifest is written to disk when a rename executes and can be replayed by Undo().
type UndoManifest struct {
	Version          int                  `json:"version"`
	CreatedAt        string               `json:"created_at"`
	HomeDir          string               `json:"home_dir"`
	UserHome         string               `json:"user_home"`
	OldPath          string               `json:"old_path"`
	NewPath          string               `json:"new_path"`
	FolderRenamed    bool                 `json:"folder_renamed"`
	ClaudeDirs       []ClaudeDirRename    `json:"claude_dirs"`
	Agents           []AgentCwdChange     `json:"agents"`
	Schedules        []SchedulePathChange `json:"schedules"`
	RailwayPath      string               `json:"railway_path,omitempty"`
	RailwayOriginal  string               `json:"railway_original,omitempty"`
	RailwayKeys      []RailwayKeyChange   `json:"railway_keys"`
	Worktrees        []string             `json:"worktrees"`
	Junctions        []JunctionChange     `json:"junctions"`
}

// EscapeClaudeProjectPath replicates Claude Code's ~/.claude/projects/<escaped> directory naming:
// every character outside [A-Za-z0-9-] is replaced with '-'.
func EscapeClaudeProjectPath(p string) string {
	clean := filepath.Clean(p)
	var b strings.Builder
	b.Grow(len(clean))
	for i := 0; i < len(clean); i++ {
		c := clean[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// ResolvePaths normalizes oldPath and newPath. If newArg is a bare folder name (no path separators),
// it is resolved as a sibling inside filepath.Dir(oldPath).
func ResolvePaths(oldArg, newArg string) (string, string, error) {
	oldTrim := strings.TrimSpace(oldArg)
	newTrim := strings.TrimSpace(newArg)
	if oldTrim == "" || newTrim == "" {
		return "", "", errors.New("both <old> and <new> paths are required")
	}
	oldAbs, err := filepath.Abs(oldTrim)
	if err != nil {
		return "", "", fmt.Errorf("resolve old path: %w", err)
	}
	oldAbs = filepath.Clean(oldAbs)

	var newAbs string
	if !strings.ContainsAny(newTrim, `/\`) && !filepath.IsAbs(newTrim) {
		newAbs = filepath.Join(filepath.Dir(oldAbs), newTrim)
	} else {
		newAbs, err = filepath.Abs(newTrim)
		if err != nil {
			return "", "", fmt.Errorf("resolve new path: %w", err)
		}
	}
	newAbs = filepath.Clean(newAbs)
	if pathsEqual(oldAbs, newAbs) {
		return "", "", errors.New("old and new paths are identical")
	}
	return oldAbs, newAbs, nil
}

func pathsEqual(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// hasPathPrefix returns (true, remainder) if target equals prefix or is a child under prefix.
func hasPathPrefix(target, prefix string) (bool, string) {
	ct := filepath.Clean(target)
	cp := filepath.Clean(prefix)
	if pathsEqual(ct, cp) {
		return true, ""
	}
	sep := string(os.PathSeparator)
	pWithSep := cp + sep
	if runtime.GOOS == "windows" {
		if len(ct) > len(pWithSep) && strings.EqualFold(ct[:len(pWithSep)], pWithSep) {
			return true, ct[len(cp):]
		}
		return false, ""
	}
	if strings.HasPrefix(ct, pWithSep) {
		return true, ct[len(cp):]
	}
	return false, ""
}

func rewritePath(target, oldPrefix, newPrefix string) (string, bool) {
	if strings.TrimSpace(target) == "" {
		return target, false
	}
	if ok, rest := hasPathPrefix(target, oldPrefix); ok {
		return newPrefix + rest, true
	}
	return target, false
}

// replacePathInText replaces both backslash and forward-slash forms of oldPrefix in free text
// (such as schedule gate_cmd or prompt), matching case-insensitively on Windows.
func replacePathInText(text, oldPrefix, newPrefix string) (string, bool) {
	if text == "" {
		return text, false
	}
	out := text
	changed := false
	variants := [][2]string{
		{filepath.Clean(oldPrefix), filepath.Clean(newPrefix)},
		{filepath.ToSlash(filepath.Clean(oldPrefix)), filepath.ToSlash(filepath.Clean(newPrefix))},
	}
	for _, pair := range variants {
		oldV, newV := pair[0], pair[1]
		if oldV == "" || oldV == newV {
			continue
		}
		if runtime.GOOS == "windows" {
			next, did := replaceCaseInsensitive(out, oldV, newV)
			if did {
				out = next
				changed = true
			}
		} else if strings.Contains(out, oldV) {
			out = strings.ReplaceAll(out, oldV, newV)
			changed = true
		}
	}
	return out, changed
}

func replaceCaseInsensitive(s, oldSub, newSub string) (string, bool) {
	lowS := strings.ToLower(s)
	lowOld := strings.ToLower(oldSub)
	if !strings.Contains(lowS, lowOld) {
		return s, false
	}
	var b strings.Builder
	i := 0
	for {
		idx := strings.Index(lowS[i:], lowOld)
		if idx < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i : i+idx])
		b.WriteString(newSub)
		i += idx + len(oldSub)
	}
	return b.String(), true
}

// BuildPlan inspects the filesystem, Crewbell DB, ~/.claude/projects, ~/.railway/config.json,
// git worktrees, junctions, and ~/.peerlink (strictly read-only) without making any changes.
func BuildPlan(opts Options) (*Plan, error) {
	oldAbs, newAbs, err := ResolvePaths(opts.OldPath, opts.NewPath)
	if err != nil {
		return nil, err
	}
	userHome := opts.UserHome
	if userHome == "" {
		userHome, _ = os.UserHomeDir()
	}
	homeDir := opts.HomeDir
	if homeDir == "" && userHome != "" {
		homeDir = filepath.Join(userHome, ".crewbell")
	}

	undoFile := opts.UndoFile
	if undoFile == "" && homeDir != "" {
		slug := strings.ToLower(strings.ReplaceAll(filepath.Base(oldAbs), " ", "-"))
		undoFile = filepath.Join(homeDir, "undo", fmt.Sprintf("rename-%s-%s.json", slug, time.Now().Format("20060102-150405")))
	}

	plan := &Plan{
		OldPath:     oldAbs,
		NewPath:     newAbs,
		DryRun:      opts.DryRun,
		UndoFile:    undoFile,
		ClaudeDirs:  []ClaudeDirRename{},
		Agents:      []AgentCwdChange{},
		Schedules:   []SchedulePathChange{},
		RailwayKeys: []RailwayKeyChange{},
		Worktrees:   []string{},
		Junctions:   []JunctionChange{},
	}

	// 1. Folder checks
	info, err := os.Stat(oldAbs)
	if err != nil || !info.IsDir() {
		plan.Blockers = append(plan.Blockers, fmt.Sprintf("old folder does not exist or is not a directory: %s", oldAbs))
	}
	if _, err := os.Stat(newAbs); err == nil {
		plan.Blockers = append(plan.Blockers, fmt.Sprintf("target folder already exists: %s", newAbs))
	}
	if exe, err := os.Executable(); err == nil {
		if ok, _ := hasPathPrefix(exe, oldAbs); ok {
			plan.Blockers = append(plan.Blockers, fmt.Sprintf("running crewbell binary (%s) is inside %s — stop the hub and run from a copy outside the folder", exe, oldAbs))
		}
	}
	hubPID := 0
	if lockSt, err := lifecycle.InspectHubLock(homeDir); err == nil && lockSt.Present && lockSt.Alive {
		if hubExe, err := processExePathForCheck(lockSt.Info.PID); err == nil && hubExe != "" {
			if ok, _ := hasPathPrefix(hubExe, oldAbs); ok {
				hubPID = lockSt.Info.PID
				plan.Blockers = append(plan.Blockers, fmt.Sprintf("Crewbell hub (pid %d) is running from %s inside %s — stop the hub before renaming", lockSt.Info.PID, hubExe, oldAbs))
			}
		}
	}
	selfPID := os.Getpid()
	for _, hit := range findProcessesInDirForCheck(oldAbs) {
		if hit.PID == selfPID || hit.PID == hubPID {
			continue
		}
		plan.Blockers = append(plan.Blockers, fmt.Sprintf("process pid %d is running from %s inside %s — stop it before renaming", hit.PID, hit.ExePath, oldAbs))
	}

	// 2. Claude Code transcript dirs (~/.claude/projects)
	if userHome != "" {
		plan.ClaudeDirs = findClaudeProjectDirs(filepath.Join(userHome, ".claude", "projects"), oldAbs, newAbs)
		for _, cd := range plan.ClaudeDirs {
			if samePathCI(cd.OldDir, cd.NewDir) {
				continue
			}
			if _, err := os.Stat(cd.NewDir); err == nil {
				plan.Blockers = append(plan.Blockers, fmt.Sprintf("Claude history folder already exists at target: %s (would collide with %s)", cd.NewDir, cd.OldDir))
			}
		}
	}

	// 3. Crewbell DB (agents + schedules) — strictly read-only so dry-run / planning never migrates or writes to crewbell.db.
	dbPath := filepath.Join(homeDir, "crewbell.db")
	if _, err := os.Stat(dbPath); err == nil {
		agents, scheds, err := readCrewbellDBReadOnly(dbPath)
		if err != nil {
			plan.Blockers = append(plan.Blockers, fmt.Sprintf("could not read Crewbell DB %s: %v", dbPath, err))
		} else {
			for _, a := range agents {
				if newCwd, ok := rewritePath(a.Cwd, oldAbs, newAbs); ok {
					plan.Agents = append(plan.Agents, AgentCwdChange{
						AgentID: a.ID, Name: a.CanonicalName, OldCwd: a.Cwd, NewCwd: newCwd,
					})
					if a.Status == "online" {
						plan.Blockers = append(plan.Blockers, fmt.Sprintf("Crewbell agent %s (%s) is still online in %s — sleep it first", a.CanonicalName, a.ID, a.Cwd))
					}
				}
			}
			for _, sc := range scheds {
				var ch SchedulePathChange
				anyChange := false
				if nv, ok := rewritePath(sc.Cwd, oldAbs, newAbs); ok {
					ch.OldCwd, ch.NewCwd, anyChange = sc.Cwd, nv, true
				}
				if nv, ok := rewritePath(sc.PromptFile, oldAbs, newAbs); ok {
					ch.OldPromptFile, ch.NewPromptFile, anyChange = sc.PromptFile, nv, true
				}
				if nv, ok := replacePathInText(sc.GateCmd, oldAbs, newAbs); ok {
					ch.OldGateCmd, ch.NewGateCmd, anyChange = sc.GateCmd, nv, true
				}
				if nv, ok := replacePathInText(sc.Prompt, oldAbs, newAbs); ok {
					ch.OldPrompt, ch.NewPrompt, anyChange = sc.Prompt, nv, true
				}
				if anyChange {
					ch.ScheduleID = sc.ID
					ch.TargetName = sc.TargetName
					plan.Schedules = append(plan.Schedules, ch)
				}
			}
		}
	}

	// 4. Railway ~/.railway/config.json
	if userHome != "" {
		railPath := filepath.Join(userHome, ".railway", "config.json")
		keys, parentLinked, rWarn := inspectRailwayConfig(railPath, oldAbs, newAbs)
		plan.RailwayKeys = keys
		if rWarn != "" {
			plan.Warnings = append(plan.Warnings, rWarn)
		}
		if len(keys) > 0 {
			if parentLinked {
				plan.Warnings = append(plan.Warnings, fmt.Sprintf("parent folder %s is linked in ~/.railway/config.json (may fall back to the parent folder's project) — verify 'railway status' inside %s right after rename", filepath.Dir(oldAbs), newAbs))
			} else {
				plan.Warnings = append(plan.Warnings, fmt.Sprintf("verify 'railway status' inside %s after rename", newAbs))
			}
		}
	}

	// 5. Git worktrees
	if info != nil && info.IsDir() {
		plan.Worktrees = findGitWorktrees(oldAbs, newAbs)
		plan.Junctions = findJunctions(oldAbs, newAbs)
	}

	// 6. Read-only peerlink checks (~/.peerlink/running.json, agents.json, schedules.json)
	if userHome != "" {
		plBlockers, plWarns := inspectPeerlinkReadOnly(filepath.Join(userHome, ".peerlink"), oldAbs)
		plan.Blockers = append(plan.Blockers, plBlockers...)
		plan.PeerlinkWarnings = append(plan.PeerlinkWarnings, plWarns...)
	}

	return plan, nil
}

// Execute builds a plan and (unless opts.DryRun is true) executes every rename step and writes the undo manifest.
func Execute(ctx context.Context, opts Options) (*Plan, error) {
	plan, err := BuildPlan(opts)
	if err != nil {
		return nil, err
	}
	if opts.DryRun {
		return plan, nil
	}
	if len(plan.Blockers) > 0 && !opts.Force {
		return plan, fmt.Errorf("cannot rename while blockers exist (%d): %s", len(plan.Blockers), strings.Join(plan.Blockers, "; "))
	}

	userHome := opts.UserHome
	if userHome == "" {
		userHome, _ = os.UserHomeDir()
	}
	homeDir := opts.HomeDir
	if homeDir == "" && userHome != "" {
		homeDir = filepath.Join(userHome, ".crewbell")
	}

	manifest := UndoManifest{
		Version:   1,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		HomeDir:   homeDir,
		UserHome:  userHome,
		OldPath:   plan.OldPath,
		NewPath:   plan.NewPath,
		Worktrees: plan.Worktrees,
	}

	saveUndo := func() error {
		if plan.UndoFile == "" {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(plan.UndoFile), 0o755); err != nil {
			return err
		}
		b, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(plan.UndoFile, b, 0o600)
	}

	// Step 1: Rename project folder
	if err := os.Rename(plan.OldPath, plan.NewPath); err != nil {
		return plan, fmt.Errorf("rename folder %s -> %s: %w", plan.OldPath, plan.NewPath, err)
	}
	manifest.FolderRenamed = true
	_ = saveUndo()

	// Step 2: Rename ~/.claude/projects/<escaped> dirs
	for _, cd := range plan.ClaudeDirs {
		if err := os.Rename(cd.OldDir, cd.NewDir); err != nil {
			_ = saveUndo()
			return plan, fmt.Errorf("rename claude project dir %s -> %s: %w", cd.OldDir, cd.NewDir, err)
		}
		manifest.ClaudeDirs = append(manifest.ClaudeDirs, cd)
		_ = rewriteClaudeSessionsIndex(cd.NewDir, plan.OldPath, plan.NewPath)
	}
	_ = saveUndo()

	// Step 3: Update Crewbell DB (agents + schedules)
	if len(plan.Agents) > 0 || len(plan.Schedules) > 0 {
		dbPath := filepath.Join(homeDir, "crewbell.db")
		st, err := store.Open(dbPath)
		if err != nil {
			_ = saveUndo()
			return plan, fmt.Errorf("open Crewbell DB: %w", err)
		}
		defer st.Close()
		for _, ag := range plan.Agents {
			if _, err := st.UpdateAgentFields(ctx, ag.AgentID, func(a *store.Agent) {
				a.Cwd = ag.NewCwd
			}); err != nil {
				_ = saveUndo()
				return plan, fmt.Errorf("update agent %s cwd: %w", ag.AgentID, err)
			}
			manifest.Agents = append(manifest.Agents, ag)
		}
		for _, sc := range plan.Schedules {
			if _, err := st.UpdateSchedule(ctx, sc.ScheduleID, func(s *store.Schedule) {
				if sc.NewCwd != "" {
					s.Cwd = sc.NewCwd
				}
				if sc.NewPromptFile != "" {
					s.PromptFile = sc.NewPromptFile
				}
				if sc.NewGateCmd != "" {
					s.GateCmd = sc.NewGateCmd
				}
				if sc.NewPrompt != "" {
					s.Prompt = sc.NewPrompt
				}
			}); err != nil {
				_ = saveUndo()
				return plan, fmt.Errorf("update schedule %s: %w", sc.ScheduleID, err)
			}
			manifest.Schedules = append(manifest.Schedules, sc)
		}
	}
	_ = saveUndo()

	// Step 4: Rewrite ~/.railway/config.json atomically
	if len(plan.RailwayKeys) > 0 && userHome != "" {
		railPath := filepath.Join(userHome, ".railway", "config.json")
		origRaw, err := rewriteRailwayConfig(railPath, plan.OldPath, plan.NewPath)
		if err != nil {
			_ = saveUndo()
			return plan, fmt.Errorf("update railway config: %w", err)
		}
		manifest.RailwayPath = railPath
		manifest.RailwayOriginal = string(origRaw)
		manifest.RailwayKeys = plan.RailwayKeys
	}
	_ = saveUndo()

	// Step 5: Repair git worktrees
	if len(plan.Worktrees) > 0 {
		if err := repairGitWorktrees(plan.NewPath, plan.Worktrees); err != nil {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("git worktree repair warning: %v", err))
		}
	}

	// Step 6: Recreate internal junctions pointing into oldPath
	for _, j := range plan.Junctions {
		if err := recreateJunction(j.LinkPath, j.NewTarget); err != nil {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("junction %s recreate failed: %v", j.LinkPath, err))
			continue
		}
		manifest.Junctions = append(manifest.Junctions, j)
	}

	if err := saveUndo(); err != nil {
		return plan, fmt.Errorf("write undo manifest %s: %w", plan.UndoFile, err)
	}
	return plan, nil
}

// Undo replays an UndoManifest in reverse order, restoring the folder, Claude dirs,
// Crewbell DB, Railway config, git worktrees, and junctions.
func Undo(ctx context.Context, undoFile string, dryRun bool) (*UndoManifest, error) {
	raw, err := os.ReadFile(undoFile)
	if err != nil {
		return nil, fmt.Errorf("read undo file: %w", err)
	}
	var m UndoManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse undo file: %w", err)
	}
	if dryRun {
		return &m, nil
	}

	// Reverse Step 6: junctions
	for i := len(m.Junctions) - 1; i >= 0; i-- {
		j := m.Junctions[i]
		_ = recreateJunction(j.LinkPath, j.OldTarget)
	}

	// Reverse Step 4: Railway config
	if m.RailwayPath != "" && m.RailwayOriginal != "" {
		if err := writeFileAtomic(m.RailwayPath, []byte(m.RailwayOriginal), 0o600); err != nil {
			return &m, fmt.Errorf("restore railway config: %w", err)
		}
	}

	// Reverse Step 3: Crewbell DB
	if len(m.Agents) > 0 || len(m.Schedules) > 0 {
		dbPath := filepath.Join(m.HomeDir, "crewbell.db")
		st, err := store.Open(dbPath)
		if err != nil {
			return &m, fmt.Errorf("open Crewbell DB for undo: %w", err)
		}
		defer st.Close()
		for _, ag := range m.Agents {
			if _, err := st.UpdateAgentFields(ctx, ag.AgentID, func(a *store.Agent) {
				a.Cwd = ag.OldCwd
			}); err != nil {
				return &m, fmt.Errorf("restore agent %s cwd: %w", ag.AgentID, err)
			}
		}
		for _, sc := range m.Schedules {
			if _, err := st.UpdateSchedule(ctx, sc.ScheduleID, func(s *store.Schedule) {
				if sc.NewCwd != "" {
					s.Cwd = sc.OldCwd
				}
				if sc.NewPromptFile != "" {
					s.PromptFile = sc.OldPromptFile
				}
				if sc.NewGateCmd != "" {
					s.GateCmd = sc.OldGateCmd
				}
				if sc.NewPrompt != "" {
					s.Prompt = sc.OldPrompt
				}
			}); err != nil {
				return &m, fmt.Errorf("restore schedule %s: %w", sc.ScheduleID, err)
			}
		}
	}

	// Reverse Step 2: Claude dirs
	for i := len(m.ClaudeDirs) - 1; i >= 0; i-- {
		cd := m.ClaudeDirs[i]
		if err := os.Rename(cd.NewDir, cd.OldDir); err != nil {
			return &m, fmt.Errorf("restore claude dir %s -> %s: %w", cd.NewDir, cd.OldDir, err)
		}
		_ = rewriteClaudeSessionsIndex(cd.OldDir, m.NewPath, m.OldPath)
	}

	// Reverse Step 1: Folder rename
	if m.FolderRenamed {
		if err := os.Rename(m.NewPath, m.OldPath); err != nil {
			return &m, fmt.Errorf("restore folder %s -> %s: %w", m.NewPath, m.OldPath, err)
		}
		if len(m.Worktrees) > 0 {
			var oldWts []string
			for _, wt := range m.Worktrees {
				if orig, ok := rewritePath(wt, m.NewPath, m.OldPath); ok {
					oldWts = append(oldWts, orig)
				} else {
					oldWts = append(oldWts, wt)
				}
			}
			_ = repairGitWorktrees(m.OldPath, oldWts)
		}
	}
	return &m, nil
}

func samePathCI(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

type roAgentRow struct {
	ID            string
	CanonicalName string
	Cwd           string
	Status        string
}

type roScheduleRow struct {
	ID         string
	TargetName string
	Cwd        string
	PromptFile string
	GateCmd    string
	Prompt     string
}

// readCrewbellDBReadOnly opens crewbell.db in SQLite read-only mode so planning/dry-run
// never triggers schema migrations or writes to the database file.
func readCrewbellDBReadOnly(dbPath string) ([]roAgentRow, []roScheduleRow, error) {
	dsn := "file:" + filepath.ToSlash(dbPath) + "?mode=ro&_pragma=busy_timeout(2000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()

	var agents []roAgentRow
	rows, err := db.Query(`SELECT id, canonical_name, cwd, status FROM agents WHERE retired_at = 0 ORDER BY space, canonical_name, id`)
	if err != nil {
		return nil, nil, fmt.Errorf("query agents: %w", err)
	}
	for rows.Next() {
		var a roAgentRow
		if scanErr := rows.Scan(&a.ID, &a.CanonicalName, &a.Cwd, &a.Status); scanErr != nil {
			_ = rows.Close()
			return nil, nil, fmt.Errorf("scan agent: %w", scanErr)
		}
		agents = append(agents, a)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err
	}
	_ = rows.Close()

	var scheds []roScheduleRow
	sRows, err := db.Query(`SELECT id, target_name, cwd, prompt_file, gate_cmd, prompt FROM schedules ORDER BY created_at, id`)
	if err != nil {
		return nil, nil, fmt.Errorf("query schedules: %w", err)
	}
	for sRows.Next() {
		var sc roScheduleRow
		if scanErr := sRows.Scan(&sc.ID, &sc.TargetName, &sc.Cwd, &sc.PromptFile, &sc.GateCmd, &sc.Prompt); scanErr != nil {
			_ = sRows.Close()
			return nil, nil, fmt.Errorf("scan schedule: %w", scanErr)
		}
		scheds = append(scheds, sc)
	}
	if err := sRows.Err(); err != nil {
		_ = sRows.Close()
		return nil, nil, err
	}
	_ = sRows.Close()
	return agents, scheds, nil
}

func findClaudeProjectDirs(claudeProjectsDir, oldAbs, newAbs string) []ClaudeDirRename {
	entries, err := os.ReadDir(claudeProjectsDir)
	if err != nil {
		return []ClaudeDirRename{}
	}
	oldEsc := EscapeClaudeProjectPath(oldAbs)
	newEsc := EscapeClaudeProjectPath(newAbs)

	// Build a set of escaped sibling folder names so e.g. sibling "my-app-staging" is NOT
	// mistaken for a subdirectory of "my-app".
	siblingEsc := map[string]bool{}
	parentDir := filepath.Dir(oldAbs)
	if sibs, err := os.ReadDir(parentDir); err == nil {
		for _, s := range sibs {
			if !s.IsDir() {
				continue
			}
			sibPath := filepath.Join(parentDir, s.Name())
			if pathsEqual(sibPath, oldAbs) {
				continue
			}
			siblingEsc[strings.ToLower(EscapeClaudeProjectPath(sibPath))] = true
		}
	}

	var out []ClaudeDirRename
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		name := ent.Name()
		lowName := strings.ToLower(name)
		lowOld := strings.ToLower(oldEsc)
		if lowName == lowOld {
			out = append(out, ClaudeDirRename{
				OldDir: filepath.Join(claudeProjectsDir, name),
				NewDir: filepath.Join(claudeProjectsDir, newEsc),
			})
			continue
		}
		if strings.HasPrefix(lowName, lowOld+"-") && !siblingEsc[lowName] {
			suffix := name[len(oldEsc):]
			out = append(out, ClaudeDirRename{
				OldDir: filepath.Join(claudeProjectsDir, name),
				NewDir: filepath.Join(claudeProjectsDir, newEsc+suffix),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OldDir < out[j].OldDir })
	return out
}

func rewriteClaudeSessionsIndex(dir, oldAbs, newAbs string) error {
	p := filepath.Join(dir, "sessions-index.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	updated, changed := replacePathInText(string(raw), oldAbs, newAbs)
	if !changed {
		return nil
	}
	return writeFileAtomic(p, []byte(updated), 0o600)
}

func inspectRailwayConfig(railPath, oldAbs, newAbs string) ([]RailwayKeyChange, bool, string) {
	raw, err := os.ReadFile(railPath)
	if err != nil {
		return []RailwayKeyChange{}, false, ""
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return []RailwayKeyChange{}, false, fmt.Sprintf("could not parse %s: %v", railPath, err)
	}
	var out []RailwayKeyChange
	parentLinked := false
	parentDir := filepath.Dir(oldAbs)

	for _, section := range []string{"projects", "linkedFunctions"} {
		secMap, ok := root[section].(map[string]any)
		if !ok {
			continue
		}
		var keys []string
		for k := range secMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if section == "projects" && pathsEqual(k, parentDir) {
				parentLinked = true
			}
			if newKey, matched := rewritePath(k, oldAbs, newAbs); matched {
				ch := RailwayKeyChange{Section: section, OldKey: k, NewKey: newKey}
				if entry, ok := secMap[k].(map[string]any); ok {
					if pp, ok := entry["projectPath"].(string); ok {
						if newPP, m2 := rewritePath(pp, oldAbs, newAbs); m2 {
							ch.OldProjectPath = pp
							ch.NewProjectPath = newPP
						}
					}
				}
				out = append(out, ch)
			}
		}
	}
	return out, parentLinked, ""
}

func rewriteRailwayConfig(railPath, oldAbs, newAbs string) ([]byte, error) {
	orig, err := os.ReadFile(railPath)
	if err != nil {
		return nil, err
	}
	var root map[string]any
	if err := json.Unmarshal(orig, &root); err != nil {
		return nil, err
	}
	changed := false
	for _, section := range []string{"projects", "linkedFunctions"} {
		secMap, ok := root[section].(map[string]any)
		if !ok {
			continue
		}
		updates := map[string]any{}
		var toDelete []string
		for k, v := range secMap {
			if newKey, matched := rewritePath(k, oldAbs, newAbs); matched {
				if entry, ok := v.(map[string]any); ok {
					if pp, ok := entry["projectPath"].(string); ok {
						if newPP, m2 := rewritePath(pp, oldAbs, newAbs); m2 {
							entry["projectPath"] = newPP
						}
					}
				}
				updates[newKey] = v
				toDelete = append(toDelete, k)
				changed = true
			}
		}
		for _, k := range toDelete {
			delete(secMap, k)
		}
		for k, v := range updates {
			secMap[k] = v
		}
	}
	if !changed {
		return orig, nil
	}
	b, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, err
	}
	b = append(b, '\n')
	if err := writeFileAtomic(railPath, b, 0o600); err != nil {
		return nil, err
	}
	return orig, nil
}

func findGitWorktrees(oldAbs, newAbs string) []string {
	cmd := exec.Command("git", "-C", oldAbs, "worktree", "list", "--porcelain")
	hideChildWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return []string{}
	}
	var wts []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "worktree ") {
			continue
		}
		wtPath := filepath.Clean(strings.TrimSpace(strings.TrimPrefix(line, "worktree ")))
		if pathsEqual(wtPath, oldAbs) {
			continue // skip main checkout itself
		}
		if translated, ok := rewritePath(wtPath, oldAbs, newAbs); ok {
			wts = append(wts, translated)
		} else {
			wts = append(wts, wtPath)
		}
	}
	return wts
}

func repairGitWorktrees(repoDir string, worktrees []string) error {
	args := append([]string{"-C", repoDir, "worktree", "repair"}, worktrees...)
	cmd := exec.Command("git", args...)
	hideChildWindow(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func findJunctions(oldAbs, newAbs string) []JunctionChange {
	var out []JunctionChange
	_ = filepath.WalkDir(oldAbs, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p == oldAbs {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, rerr := os.Readlink(p)
			if rerr == nil {
				if newTarget, matched := rewritePath(target, oldAbs, newAbs); matched {
					newLink, _ := rewritePath(p, oldAbs, newAbs)
					out = append(out, JunctionChange{
						LinkPath:  newLink,
						OldTarget: target,
						NewTarget: newTarget,
					})
				}
			}
			// Never descend into symlinks/junctions.
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Skip .git and node_modules trees for speed (unless node_modules itself is a junction, handled above).
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		return nil
	})
	return out
}

func recreateJunction(linkPath, newTarget string) error {
	// os.Remove removes only the symlink/junction itself without touching target contents.
	if err := os.Remove(linkPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if runtime.GOOS == "windows" {
		cmd := exec.Command("cmd", "/C", "mklink", "/J", linkPath, newTarget)
		hideChildWindow(cmd)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("mklink /J failed: %v (%s)", err, strings.TrimSpace(stderr.String()))
		}
		return nil
	}
	return os.Symlink(newTarget, linkPath)
}

func inspectPeerlinkReadOnly(peerlinkDir, oldAbs string) (blockers []string, warnings []string) {
	// Check running.json (blocker if an active peerlink agent has cwd inside oldAbs)
	if raw, err := os.ReadFile(filepath.Join(peerlinkDir, "running.json")); err == nil {
		var running struct {
			Agents []struct {
				Agent    string `json:"agent"`
				Name     string `json:"name"`
				Cwd      string `json:"cwd"`
				Terminal string `json:"terminal"`
			} `json:"agents"`
		}
		if json.Unmarshal(raw, &running) == nil {
			for _, a := range running.Agents {
				if ok, _ := hasPathPrefix(a.Cwd, oldAbs); ok {
					blockers = append(blockers, fmt.Sprintf("peerlink running.json has active agent %s (%s, terminal=%q) in %s — stop it in peerlink first", a.Name, a.Agent, a.Terminal, a.Cwd))
				}
			}
		}
	}
	// Check agents.json (warning only — peerlink records must be updated via peerlink's own tools)
	if raw, err := os.ReadFile(filepath.Join(peerlinkDir, "agents.json")); err == nil {
		var data struct {
			Agents []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
				Cwd  string `json:"cwd"`
			} `json:"agents"`
		}
		if json.Unmarshal(raw, &data) == nil {
			for _, a := range data.Agents {
				if ok, _ := hasPathPrefix(a.Cwd, oldAbs); ok {
					warnings = append(warnings, fmt.Sprintf("peerlink agent %s (%s) references %s — update via peerlink's own tools (never edited by Crewbell)", a.Name, a.ID, a.Cwd))
				}
			}
		}
	}
	// Check schedules.json (warning only for active schedules)
	if raw, err := os.ReadFile(filepath.Join(peerlinkDir, "schedules.json")); err == nil {
		var scheds []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Agent  string `json:"agent"`
			Folder string `json:"folder"`
			Cwd    string `json:"cwd"`
			Gate   string `json:"gate"`
			Prompt string `json:"prompt"`
		}
		if json.Unmarshal(raw, &scheds) == nil {
			for _, sc := range scheds {
				st := strings.ToLower(strings.TrimSpace(sc.Status))
				if st == "done" || st == "cancelled" {
					continue
				}
				_, mGate := replacePathInText(sc.Gate, oldAbs, oldAbs+"_")
				_, mPrompt := replacePathInText(sc.Prompt, oldAbs, oldAbs+"_")
				mFolder, _ := hasPathPrefix(sc.Folder, oldAbs)
				mCwd, _ := hasPathPrefix(sc.Cwd, oldAbs)
				if mFolder || mCwd || mGate || mPrompt {
					warnings = append(warnings, fmt.Sprintf("active peerlink schedule %s (%s) references %s — update via peerlink's own tools", sc.ID, sc.Agent, oldAbs))
				}
			}
		}
	}
	return blockers, warnings
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + fmt.Sprintf(".tmp.%d", time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
