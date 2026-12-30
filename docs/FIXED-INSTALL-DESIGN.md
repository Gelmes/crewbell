# Fixed Install Folder Design (`~/.crewbell/app`)

**Goal:** Run the Crewbell hub, CLI launchers, and agent plugins from a fixed directory outside the Git repository so the source folder (`Peerlink Next` → `Crewbell`) can be renamed or rebuilt freely without breaking the running hub or live agents.

---

## 1. Proposed Folder Layout

Install into **`%USERPROFILE%\.crewbell\app`** (keeps app binaries/plugins beside Crewbell's data in `~/.crewbell` while staying outside any project repo):

```text
~/.crewbell/app/
  bin/
    crewbell.exe          # active binary (never overwritten in place while running)
    crewbell.exe.prev     # previous binary for one-command rollback
    crewbell.exe.new      # staging target during install
  plugins/
    claude-code/          # mirror of <repo>/plugins/claude-code (auto-found by resolveClaudePluginDir via ../plugins/claude-code)
    agy/                  # mirror of <repo>/plugins/agy (referenced by ~/.gemini/config/plugins/crewbell)
  install.json            # { current_commit, current_sha256, prev_commit, prev_sha256, installed_at }
```

**Why this works with zero launcher code changes for Claude:** `internal/launcher/launcher.go` (`resolveClaudePluginDir`) already checks `filepath.Join(exeDir, "..", "plugins", "claude-code")` relative to `os.Executable()`. Running from `~/.crewbell/app/bin/crewbell.exe` automatically passes `--plugin-dir ~/.crewbell/app/plugins/claude-code` to every newly launched Claude agent.

---

## 2. Install & Rollback Commands (`crewbell install` / `crewbell rollback`)

- **`crewbell install [--from <binary>] [--plugins <repo/plugins>] [--home ~/.crewbell] [--restart]`**
  1. Stages the new binary to `bin/crewbell.exe.new` and verifies it runs (`crewbell.exe.new version`).
  2. Syncs `plugins/claude-code/` and `plugins/agy/` into `~/.crewbell/app/plugins/` (staging temp dir + rename so plugins are never half-copied).
  3. Updates `~/.gemini/config/plugins/crewbell/hooks.json` and `mcp_config.json` to point to `~/.crewbell/app/bin/crewbell.exe` (idempotent).
  4. Stops the hub (if `--restart` is passed; otherwise prints instructions to restart at a safe time).
  5. Atomic Windows swap: `crewbell.exe` → `crewbell.exe.prev` (deleting any older `.prev`), then `crewbell.exe.new` → `crewbell.exe`. Writes `install.json`.
  6. Starts the hub via `crewbell.exe supervise` (if `--restart`) and verifies `/v1/health` returns the expected build ID.
- **`crewbell rollback [--home ~/.crewbell] [--restart]`**
  - Swaps `crewbell.exe` ↔ `crewbell.exe.prev`, updates `install.json`, and restarts the hub (if `--restart`). Because schema migrations are additive (`v11 → v13`), rolling back works without touching `crewbell.db`.

---

## 3. Complete Inventory of Today's Repo Path (`Peerlink Next`)

Every file/registration found on this PC that hardcodes `C:\Users\you\Documents\Personal\Projects\Peerlink Next`:

| # | File / Registration | Current Value | New Value |
|---|---|---|---|
| 1 | `AppData\Roaming\Microsoft\Windows\Start Menu\Programs\Startup\Crewbell.vbs` | `...\Peerlink Next\bin\crewbell.exe supervise ...` | `C:\Users\you\.crewbell\app\bin\crewbell.exe supervise ...` |
| 2 | `~/.local/bin/crewbell.cmd` | `"...\Peerlink Next\bin\crewbell.exe" %*` | `"C:\Users\you\.crewbell\app\bin\crewbell.exe" %*` |
| 3 | `~/.local/bin/crewbell` (Git Bash) | `exec "/c/.../Peerlink Next/bin/crewbell.exe" "$@"` | `exec "/c/Users/you/.crewbell/app/bin/crewbell.exe" "$@"` |
| 4 | `~/.gemini/config/plugins/crewbell/hooks.json` (4 hooks) | `...\Peerlink Next\bin\crewbell.exe hook ...` | `C:\Users\you\.crewbell\app\bin\crewbell.exe hook ...` |
| 5 | `~/.gemini/config/plugins/crewbell/mcp_config.json` | `...\Peerlink Next\bin\crewbell.exe` (`["mcp"]`) | `C:\Users\you\.crewbell\app\bin\crewbell.exe` (`["mcp"]`) |
| 6 | `~/.gemini/antigravity-cli/settings.json` (trusted folders, lines 8–9) | `...\Peerlink Next` and `...\trial\real\agy-agent` | Keep old entry until rename; add `...\Crewbell` when renaming repo |
| 7 | `Project Dashboard/apps.json` (Crewbell app entry, lines 150–175) | `bin\crewbell.exe` (3 command entries) + `cwd`/`folder` | Commands → `~/.crewbell/app/bin/crewbell.exe`; `folder`/`cwd` updated when repo is renamed |
| 8 | `Project Dashboard/apps.json` (repo card, lines 310–312) | `title: "Peerlink Next"`, `folder: "...\Peerlink Next"` | Updated only when the repo itself is renamed |
| 9 | Claude Code plugin registration | None global (`~/.claude/settings.json` has no `Peerlink Next` refs); passed per-launch via `--plugin-dir` by the hub | Automatic once hub runs from `~/.crewbell/app/bin/crewbell.exe` |
| 10 | Live agent terminals (12 Claude + 1 agy) | Already launched with old exe + `--plugin-dir` | **No immediate action needed:** keep repo untouched until agents naturally restart/sleep; each restarted agent picks up `~/.crewbell/app` automatically |

---

## 4. Migration Order & Undo Plan (Zero Disruption to Running Agents)

Leave `Peerlink Next\bin\crewbell.exe` and `Peerlink Next\plugins\` untouched throughout steps 1–6 so all 13 already-running agents keep working seamlessly until they next restart.

| Step | Action | Undo |
|---|---|---|
| 1 | Copy verified `crewbell.exe` + `plugins/claude-code` + `plugins/agy` into `~/.crewbell/app/`. | `Remove-Item -Recurse ~/.crewbell/app` |
| 2 | Update `~/.local/bin/crewbell.cmd`, `~/.local/bin/crewbell`, and `Startup\Crewbell.vbs` to point to `~/.crewbell/app/bin/crewbell.exe`. | Restore the 3 one-line files to `Peerlink Next\bin\crewbell.exe` |
| 3 | Update `~/.gemini/config/plugins/crewbell/hooks.json` and `mcp_config.json` to `~/.crewbell/app/bin/crewbell.exe`. | Restore both JSON files from `.bak` copies |
| 4 | Update `Project Dashboard/apps.json` Crewbell command paths (lines 158, 166, 175) to `~/.crewbell/app/bin/crewbell.exe`. | Revert `apps.json` lines from `.bak` / git |
| 5 | Back up `~/.crewbell/crewbell.db`, run `crewbell stop` + start hub from `~/.crewbell/app/bin/crewbell.exe supervise`, verify `/v1/health` and one `crewbell open` + one agent message. | `crewbell stop` and start `Peerlink Next\bin\crewbell.exe supervise` |
| 6 | **Later (when ready to rename `Peerlink Next` → `Crewbell`):** sleep any remaining agents that were launched *before* step 5, run `crewbell project rename "Peerlink Next" Crewbell --dry-run` (now unblocked by the hub!), execute rename, update `apps.json` folder/title + `~/.gemini/antigravity-cli/settings.json`. | `crewbell project undo <manifest>` |

---

## 5. What the Owner Has to Do

1. **Approve the cutover window** for Step 5 (~10 seconds of hub restart; running agents stay alive and keep their terminals).
2. **Later, after the repo folder rename (Step 6):** answer the one-time `"Do you trust the contents of this project?"` prompt when `linc-neon` (`agy`) or any Claude agent first reopens in the new `Crewbell` folder.
3. **Nothing else** — no manual token/key edits, no re-pairing phone devices, and no interrupting agents that aren't inside `Peerlink Next`.
