# Crewbell Connectors & Live Trial Report

**Date:** 2026-12-22  
**Scope:** End-to-end validation of the compiled `bin/crewbell.exe` hub binary, Claude Code connector (`plugins/claude-code/`), Antigravity CLI (`agy`) connector (`plugins/agy/`), pluggable `herdr` launcher + Inbox spawn approval, and isolated live-binary trial (`trial/run_trial.mjs`).  
**Isolation guarantee:** Ran exclusively on port `7905` with scratch home `trial/.crewbell-trial` and separate agent folders `trial/claude-agent/` and `trial/agy-agent/`. Live `peerlink` (port `7899`, `~/.peerlink`) and `~/.crewbell` were never touched.

---

## 1. Plugin & Connector Validation

| Check | Command / Target | Result |
|---|---|---|
| Claude Code plugin manifest & hooks schema | `claude plugin validate plugins/claude-code` | **PASS** — validated `SessionStart`, `UserPromptSubmit`, `Stop` matcher groups + `mcpServers: crewbell` |
| Claude hook JS syntax | `node --check plugins/claude-code/hooks/crewbell-hook.mjs` | **PASS** |
| Coexistence inertness | `crewbell-hook.mjs Stop` with `CREWBELL_TOKEN` unset | **PASS** — prints `{}` immediately, never touches `peerlink` |
| Distinct framing | `[Crewbell] <from> · cb:m<N>` | **PASS** — `UserPromptSubmit` matches only `\bcb:(m\d+)\b`, ignoring `peerlink` prompts (`↘ ... · m123`) |
| Full Go unit + scenario suite | `go vet ./... && go test -count=1 ./...` | **PASS** — **12/12 packages green** |

---

## 2. Live Binary Trial Results (`node trial/run_trial.mjs`)

All **11/11 live checks** passed against a running `bin/crewbell.exe serve --port 7905 --home trial/.crewbell-trial` process:

| # | Scenario Exercised | Observed Result |
|---|---|---|
| 1 | Isolated hub startup & `/v1/health` | **PASS** — `v0.1.0-dev`, `protocol: 1` on `127.0.0.1:7905` |
| 2 | One-time login link → `HttpOnly; SameSite=Strict` session cookie + replay guard | **PASS** — `302` set-cookie on first redeem; replay rejected `401` |
| 3 | Separate-folder agents (`claude-trial`, `agy-trial`) & unique live names | **PASS** — allocated `a1`, `a2`; duplicate `CLAUDE-TRIAL` rejected `409` (no `-2` suffix) |
| 4 | Launch token minting (`gen=1`) | **PASS** — owner-authenticated `POST /v1/agents/{id}/launches` |
| 5a | Claude hook inert without `CREWBELL_TOKEN` | **PASS** — `{}` |
| 5b | `agy-trial` sends peer message via canonical `/v1/mcp` | **PASS** — `Sent (m1) to claude-trial.` |
| 5c | Real Claude `Stop` hook pulls & frames `[Crewbell] agy-trial · cb:m1` | **PASS** — `decision: "block"`, acks `transport` only (not premature `seen_in_turn`) |
| 5d | Real Claude `UserPromptSubmit` confirms `seen_in_turn` | **PASS** — subsequent `POST /v1/deliveries/pull` returns `0` due messages |
| 6 | Tasks, Inbox question with buttons, 24h Inbox-safety policy, audited `close_thread` | **PASS** — `t1` created; 30m default rejected `400`; empty-reason `close_thread` rejected `400`; owner resolved `Yes` |
| 7 | **Fork / runtime continuation fencing** (`POST /v1/agents/a1/continue`, `intent: "continue"`) | **PASS** — minted `gen=2`, old `gen=1` received **`409 Generation Superseded`**, new `gen=2` worked cleanly, roster stayed `agy-trial, claude-trial` (**zero `-2` suffixes, zero duplicates**) |
| 8 | Graceful shutdown (`crewbell.exe stop --port 7905`) | **PASS** — `Stopped Crewbell hub on 127.0.0.1:7905` |

---

## 3. Pluggable Launcher & Spawn Approval

Verified in `internal/launcher/launcher_test.go` and `tests/scenarios/spawn_test.go`:
- `POST /v1/spawns` / `request_spawn` queues a `spawn` Inbox item (`pending_approval`) and launches **nothing** until owner approval.
- Approving in the Inbox creates the agent, mints `gen=1`, and invokes the pluggable `Backend` (`HerdrBackend` builds `hc run -d --rm --cwd <dir> --title <name> --label crewbell.agent=<id> -- crewbell exec CREWBELL_*=... -- <claude|agy>`).

---

## 4. Remaining Pre-Cutover Notes (Owner's Call Later)

- Installing `plugins/claude-code` or running `agy mcp add crewbell -- crewbell mcp` / `agy plugin install ./plugins/agy` is opt-in and left for whenever the owner chooses to run a live interactive session or cut over.
- Add a square PNG icon (512–2048px) and `author` field to `plugins/claude-code/.claude-plugin/plugin.json` before submitting to the public Claude plugin catalog (flagged as non-blocking warnings by `claude plugin validate`).

---

## 5. Real-Agent Interactive Trial Results (`127.0.0.1:7910`, `trial/real/home`)

**Date:** 2026-12-22  
**Runtimes tested live:** Real Claude Code (`v2.1.356`, loaded via `--plugin-dir plugins/claude-code` for the trial session only) and real Antigravity CLI (`agy 1.6.2`, loaded via workspace-scoped `.agents/plugins/crewbell` for the trial session only).  
**Isolation guarantee:** Ran exclusively on `127.0.0.1:7910` with `--home trial/real/home`. `~/.crewbell`, `:7900`, `~/.peerlink`, `:7899`, and all live agents remained untouched.

### 5.1 Real-World Fixes Landed Before/During Launch

Running against real `hc`, `claude`, and `agy` immediately surfaced and resolved five integration gaps:
1. **`crewbell mcp` live hub proxy:** Switched `crewbell mcp` (when `CREWBELL_URL` + `CREWBELL_TOKEN` are set) to proxy stdio JSON-RPC to `POST /v1/mcp` so tool calls use the live hub's delivery broker, generation fencing, and single SQLite writer.
2. **`HerdrBackend` CLI flags & Windows `agy` discovery:** Updated `hc run` args to `--bg --json --outlive-parent --name <sanitized>`, added `~/.gemini/bin/agy.exe` fallback lookup, and added `CREWBELL_CLAUDE_PLUGIN_DIR` support for session-only Claude plugin loading.
3. **`crewbell exec` PATH + shared launch PID:** `crewbell exec` now prepends its own binary directory to `PATH` (so `claude`/`agy` find `crewbell` without global install) and exports `CREWBELL_PROC_PID` so the CLI, its MCP server, and its hooks bind cleanly to one launch process.
4. **Idle wakeup, tracked tasks, Inbox reply routing, and restart:** Added `Broker.OnDeliver` -> `HerdrBackend.Send` idle terminal wakeup, auto-creation of tracked `store.Task` rows on `send_message(kind="task")`, automatic reply delivery back to the asking agent when the owner resolves a `question` Inbox item, `SessionStart` unread delivery + `PreInvocation` `seen_in_turn` ack, and `POST /v1/agents/{id}/relaunch`.
5. **Self-contained `agy` plugin:** Added `plugins/agy/mcp_config.json` alongside `plugin.json` and `hooks.json`.

### 5.2 Live End-to-End Scenarios Verified

| # | Scenario | Observed Result |
|---|---|---|
| 1 | Spawn approval via Web UI | **PASS** — Queued `i1` (`claude-trial`) and `i2` (`agy-trial`); the owner clicked **Approve & Launch** in `127.0.0.1:7910` Web UI; Crewbell allocated `a1`/`a2` (`gen=1`) and launched `t2f` (Claude) and `t2g` (`agy`). |
| 2 | Agent-to-agent messaging + idle wakeup | **PASS** — `claude-trial` (`a1`) sent `m1` and `m2` to `agy-trial` (`a2`); idle `t2g` woke immediately with `[Crewbell] claude-trial · cb:m1`. `agy-trial` replied with `m3`; idle `t2f` woke automatically (`turn` advanced `1 -> 2`). |
| 3 | Task handoff & completion | **PASS** — `m2` (`kind: "task"`) created tracked task `t1` (`owner: a2`, `requester: a1`, `space: trial`). `agy-trial` wrote `hello.txt` (`hello-from-agy-trial`) and called `update_task(id="t1", status="done", note="Wrote hello.txt")`. |
| 4 | Button question in Crewbell Inbox | **PASS** — `agy-trial` sent `m4` (`to: "user"`, `expects_reply: true`, `options: ["Looks great", "Needs tweak"]`) -> Inbox item `i3`. the owner clicked **Looks great** in the Web UI -> Crewbell routed `m5` back to `agy-trial`, which woke up and acknowledged it. |
| 5 | Restart both agents + unread delivery | **PASS** — Stopped `t2f`/`t2g`, queued offline unread messages `m6` (for `a1`) and `m7` (for `a2`), and relaunched via `POST /v1/agents/{id}/relaunch` (`gen=2` in `t2h`/`t2j`). Both sessions confirmed receipt of `m6`/`m7` on `SessionStart`. Roster remained strictly `a1` (`claude-trial`, `gen=2`) and `a2` (`agy-trial`, `gen=2`) with **zero duplicates / zero `-2` suffixes** (meanwhile legacy `peerlink` in `t2h`'s status bar immediately drifted to `claude-agent-2`). |
| 6 | Web UI & Digest consistency | **PASS** — `/v1/agents`, `/v1/tasks`, `/v1/inbox`, and `/v1/digest` (`space: trial`, `agents: 2`, `open_tasks: 0`, `done_tasks: 1`, `inbox_open: 0`) all matched live state. |
| 7 | Clean teardown | **PASS** — Stopped `t2h`/`t2j` and shut down trial hub cleanly via `crewbell.exe stop --port 7910 --home trial\real\home`. |

### 5.3 Rough Edges Observed (Follow-Up Polish)

1. **First-launch folder trust prompts:** Brand-new workspaces pause at Claude Code / `agy` folder trust prompts on first launch until confirmed once.
2. **`agy` plugin MCP server naming & `PreToolUse` auto-allow:** `agy` namespaces plugin MCP servers as `<plugin>_<server>` (`crewbell_crewbell`), which caused `agy-trial` to look for `crewbell` first and caused `PreToolUse` (`matcher: "mcp_crewbell_*"`) not to auto-allow lazy `call_mcp_tool` invocations. Follow-up: add a tiny `plugins/agy/rules/AGENTS.md` pointing to `crewbell_crewbell` and update the `PreToolUse` matcher for `call_mcp_tool`.
3. **Inbox item space inheritance:** `Broker.Send` created `i3` under `space: "default"` instead of inheriting the sending agent's space (`"trial"`). Easy fix in `Broker.Send`.
4. **ConPTY startup race on immediate `hc send`:** Sending a prompt to `agy` 6s after boot showed a harmless `7;1$y` terminal capability response prefix on the first input line.

### 5.4 Post-Trial Verification

- `go vet ./...` and `go test -count=1 ./...` — **PASS (12/12 packages green)**
- `node --check plugins/claude-code/hooks/crewbell-hook.mjs` — **PASS**

---

## 6. Single-Agent Live Pilot Notes (`linc-neon`, Port `7900`)

**Pilot setup:** Moved `linc-neon` (`agy`, `Peerlink Next`) onto Crewbell (`127.0.0.1:7900`, `--home ~/.crewbell`) with workspace-scoped `.agents/plugins/crewbell/` (zero global `~/.gemini` edits, live `peerlink` on `:7899` untouched, autostart disabled, resuming conversation `193413c8-3a27-402e-b02d-a4c92c905a9b` with zero duplicate sessions).

### Pilot Finding — `peerlink` ↔ `Crewbell` Bridge Gap During Mixed Migration
- During a gradual migration where 1–2 pilot agents run on Crewbell while the rest of the team (including leads like Ken Johnson and Peers Morgan) stays on legacy `peerlink`, there is **no direct message bus link between Crewbell and `peerlink`**:
  - Peer leads on `peerlink` must reach the Crewbell pilot agent via `hc send <terminal_id>` (and the owner via the Crewbell Inbox), rather than `peerlink`'s `send_message`.
  - **Takeaway for cutover planning:** Either (1) build a thin optional `peerlink ↔ Crewbell` bridge extension (using `/v1/events` + `/v1/messages`) for mixed-fleet transitions, or (2) migrate an entire space/team together (starting with the space lead) once the single-agent pilot is validated.

### Pilot Findings — Home Lock File, Port/Dashboard Alignment & Spawn Workday Bug
1. **Home directory lock file (`hub.lock`):** Starting a second `crewbell serve` on a different port (`7901`) while an older hub (`7900`) still held the same `--home` (`~/.crewbell`) allowed two hubs to open the same SQLite DB. The hub should acquire an exclusive lock file (`<home>/hub.lock` with PID + port) on startup and refuse to start if another live hub already holds that `--home`.
2. **Tailscale & Dashboard port alignment:** Tailscale serves `:7900` on the tailnet IP, while this pilot ran on `:7901`. Before full cutover, align the hub port, Tailscale serve target, Project Dashboard tile (notify Peter Makena via Ken), and docs.
3. **Fresh-spawn `LastSessionDay` bug caught & fixed live on minute 1:** `maybeLaunchApprovedSpawn` left `LastSessionDay` empty, causing the 60s `day_end` scheduler to treat a brand-new evening spawn as a prior-workday session and prompt it to sleep immediately. Fixed in `routes_spawns.go` (set `LastSessionDay = WorkdayKey(now, cutoff)` on spawn) and `scheduler.go` (fall back to `WorkdayKey(CreatedAt, cutoff)` when `LastSessionDay` is empty).

### Pilot Crash Postmortem & Resilience Fixes (12-22)
**Root cause verified from `~/.crewbell/events.log` and `193413c8` transcript:**
1. **`t2n` (Crewbell-hosted `linc-neon`) was killed by the `day_end` scheduler, NOT `crewbell stop`:** Launched at `04:26:17Z` with empty `LastSessionDay`; 2 minutes later (`04:28:17Z`), `SleepAgentScheduled` fell back to `SleepAgent(reason="day_end")`, which ran `hc kill t2n && hc rm t2n`.
2. **Duplicate live conversation (`193413c8-...`) caused `t2c` to kill itself:** `t2c` (peerlink) and `t2n` (Crewbell) ran the same `agy` conversation simultaneously, racing on edits and sharing one transcript. After stopping `t2m` (`04:29:44Z`) to rebuild, `t2c` mistook itself for `t2n` and ran `hc kill t2c` before restarting the hub.
3. **Latent hub-restart hazards found & fixed:**
   - **Independent agent launch:** `HerdrBackend.BuildArgv` now passes `--no-parent --outlive-parent --no-notify` (never parented to the hub terminal), and `crewbell open`/`restart` detach `crewbell serve` (`CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS` on Windows, `Setsid` on Unix).
   - **Persisted `terminal_ref` (schema v3):** `agents.terminal_ref` is persisted in SQLite so a restarted hub immediately knows surviving agents' terminal refs (wake-on-message, busy checks, duplicate guards all survive hub restarts).
   - **Duplicate live conversation refusal:** `POST /v1/spawns`, `maybeLaunchApprovedSpawn`, `StartAgent`, and `POST /v1/agents/telemetry` now reject (`409 Conflict`) any attempt to run a conversation ID already active in a live (`online`) agent.
   - **Exclusive home lock (`<home>/hub.lock`):** `lifecycle.AcquireHubLock` writes PID + port atomically (`O_CREATE|O_EXCL`) before opening SQLite, refuses a second hub on the same `--home` if the recorded PID is alive, and reclaims stale locks from dead processes.
