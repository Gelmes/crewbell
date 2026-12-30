# Fixed Install Folder Design (`~/.crewbell/app`)

> **Status:** Dropped 2026-12-29 by the owner.
> **Reason:** Dropped after Windows Defender flagged the build containing the installer, and because a failed install was not cleanly undone.

**Goal:** Run the Crewbell hub, CLI launchers, and agent plugins from a fixed directory outside the Git repository so the source checkout can be renamed, moved, or rebuilt freely without disrupting the running hub or live agents.

---

## 1. Versioned Build Layout (`app/builds/<id>/` + `app/current`)

Install into **`%USERPROFILE%\.crewbell\app`** (keeps immutable builds beside Crewbell's data in `~/.crewbell` while staying outside any project repo):

```text
%USERPROFILE%\.crewbell\app\
  builds\
    <build-id>\              # immutable directory per installed build (commit hash or short sha256)
      bin\
        crewbell.exe         # binary for this build
      plugins\
        claude-code\         # paired Claude Code plugin for this build
        agy\                 # paired agy plugin for this build
      meta.json              # { build_id, schema_version, sha256, installed_at, pre_upgrade_backup }
  current -> builds\<id>     # NTFS junction on Windows (symlink on Unix) pointing to the active build
  history.json               # { active_build_id, history: [...] }
```

**Real-path pinning at startup:**
- `crewbell supervise`, `crewbell serve`, and `internal/launcher` (`resolveClaudePluginDir` / `StartAgent`) resolve `app/current` to its real `app/builds/<id>/` path when they start.
- Any running hub, supervisor, or agent therefore stays pinned to the exact binary and paired plugins it started with, even while a newer build is staged or activated.
- Pruning keeps at least the **last 3 builds** (`--keep`, minimum 3) and **never deletes a build directory that still has a running process** (checked via process inspection before removal).

---

## 2. Install & Rollback Commands (`crewbell install` / `crewbell rollback`)

Both commands support **`--dry-run`**, which prints every planned change in JSON and writes nothing.

- **`crewbell install [--from <binary>] [--plugins <dir>] [--id <build-id>] [--home <dir>] [--port <port>] [--restart] [--dry-run] [--keep N]`**
  - **Without `--restart` (stage-only):**
    - Copies the binary and paired `plugins/claude-code/` + `plugins/agy/` into a temp staging dir and atomically renames it to `app/builds/<id>/` with `meta.json`.
    - Leaves `app/current`, `~/.gemini/config/plugins/crewbell`, `~/.local/bin`, `crewbell.db`, and the running hub completely untouched.
    - Because the running supervisor resolved its own real build path at startup and `app/current` did not move, the supervisor can never accidentally start a staged-only build.
  - **With `--restart` (back up + switch + restart as one step):**
    1. Stages `app/builds/<id>/` (if not already staged).
    2. Backs up `crewbell.db` via SQLite `VACUUM INTO` (`crewbell.db.bak-<timestamp>-before-<id>`) and records its path in `meta.json`.
    3. Stops the running hub cleanly via `/v1/shutdown` and waits for `hub.lock` to clear.
    4. Switches the `app/current` junction to `app/builds/<id>/`.
    5. Syncs `agy`'s plugin copy at `%USERPROFILE%\.gemini\config\plugins\crewbell` (staging + atomic swap so no stale files remain) and updates `%USERPROFILE%\.local\bin\crewbell.cmd` + `crewbell` to point at `%USERPROFILE%\.crewbell\app\current\bin\crewbell.exe`.
    6. Starts the hub via `app/current/bin/crewbell.exe supervise` and verifies `/v1/health`.
    7. Updates `history.json` and prunes old builds (keeping >= 3 and skipping any build with a running process).

- **`crewbell rollback [--to <build-id>] [--home <dir>] [--port <port>] [--restart=true] [--dry-run]`**
  1. Checks `crewbell.db`'s `db_min_reader_version` **before switching anything**. If the target build's `schema_version` is older than `db_min_reader_version`, rollback refuses with a clear error and points to the recorded `pre_upgrade_backup` (warning that messages, tasks, and inbox changes made since that backup would be lost if restored).
  2. Stops the hub (when `--restart=true`).
  3. Switches `app/current` back to `app/builds/<target>/` **and** restores `%USERPROFILE%\.gemini\config\plugins\crewbell` from `app/builds/<target>/plugins/agy` together so binary and plugins never drift out of sync.
  4. Restarts the hub from `app/current/bin/crewbell.exe supervise` and verifies `/v1/health`.

---

## 3. Database Compatibility Guard (`db_min_reader_version`)

- `kv_config` stores `db_min_reader_version` (maintained by schema migrations).
- Additive migrations keep `db_min_reader_version` at the oldest build that can still safely read/write the schema; breaking migrations raise it to the new schema version.
- On `store.Open`, if `db_min_reader_version > CurrentSchemaVersion` (or `PRAGMA user_version > CurrentSchemaVersion` with no compatibility marker), the older binary refuses to open the database with an explicit message instead of corrupting it.
- `crewbell rollback` inspects `user_version` and `db_min_reader_version` read-only before changing `app/current` or plugins.

---

## 4. `crewbell autostart` & Path Inventory

`crewbell autostart` **always** writes `%USERPROFILE%\.crewbell\app\current\bin\crewbell.exe` into `Startup\Crewbell.vbs` — never the repository path.

| # | File / Registration | Fixed Target |
|---|---|---|
| 1 | `%APPDATA%\Microsoft\Windows\Start Menu\Programs\Startup\Crewbell.vbs` | `%USERPROFILE%\.crewbell\app\current\bin\crewbell.exe supervise ...` |
| 2 | `%USERPROFILE%\.local\bin\crewbell.cmd` | `"%USERPROFILE%\.crewbell\app\current\bin\crewbell.exe" %*` |
| 3 | `%USERPROFILE%\.local\bin\crewbell` (Git Bash) | `exec "<userprofile-posix>/.crewbell/app/current/bin/crewbell.exe" "$@"` |
| 4 | `%USERPROFILE%\.gemini\config\plugins\crewbell\hooks.json` | `%USERPROFILE%\.crewbell\app\current\bin\crewbell.exe hook <event>` |
| 5 | `%USERPROFILE%\.gemini\config\plugins\crewbell\mcp_config.json` | `%USERPROFILE%\.crewbell\app\current\bin\crewbell.exe` (`["mcp"]`) |
| 6 | `%USERPROFILE%\.gemini\antigravity-cli\settings.json` (trusted folders) | Keep existing repo entry until rename; add the renamed repo path when moving the checkout |
| 7 | Local dashboard config (`apps.json`, if used) | Crewbell commands -> `%USERPROFILE%\.crewbell\app\current\bin\crewbell.exe`; repo card updated only when the repo is renamed |
| 8 | Claude Code plugin registration | Passed per-launch via `--plugin-dir` resolved from the hub's real `app/builds/<id>/plugins/claude-code` |
| 9 | Live agent terminals | Keep working on their existing build until they naturally restart; newly started agents use `app/current` automatically |

---

## 5. Migration Order & Undo Plan (Zero Disruption to Running Agents)

Leave the existing repository `bin\crewbell.exe` and `plugins\` untouched throughout steps 1–4 so already-running agents keep working seamlessly until they next restart.

| Step | Action | Undo |
|---|---|---|
| 1 | Preview with `crewbell install --from <binary> --restart --dry-run`. | None (read-only) |
| 2 | Run `crewbell install --from <binary> --restart` (backs up `crewbell.db`, stages `app/builds/<id>/`, stops hub, switches `app/current`, syncs `~/.gemini/config/plugins/crewbell` and `~/.local/bin` launchers, restarts hub, checks `/v1/health`). | `crewbell rollback` (or stop hub and start the old repo binary) |
| 3 | Run `crewbell autostart` so `Startup\Crewbell.vbs` points to `%USERPROFILE%\.crewbell\app\current\bin\crewbell.exe`. | Restore previous `Crewbell.vbs` |
| 4 | Update any external dashboard/launcher entries (e.g. `apps.json`) to `%USERPROFILE%\.crewbell\app\current\bin\crewbell.exe`. | Revert `apps.json` |
| 5 | **Later (when ready to rename the repo folder):** sleep any agents still running inside the old repo folder, run `crewbell project rename <old> <new> --dry-run`, execute the rename, and update trusted folders / repo cards. | `crewbell project undo <manifest>` |

---

## 6. What the Owner Has to Do

1. **Approve the cutover window** for Step 2 (~10 seconds of hub restart; running agents stay alive and keep their terminals).
2. **Later, after any repo folder rename (Step 5):** answer the one-time `"Do you trust the contents of this project?"` prompt when an agent first reopens in the renamed folder.
3. **Nothing else** — no manual token/key edits, no re-pairing phone devices, and no interrupting agents outside the renamed folder.
