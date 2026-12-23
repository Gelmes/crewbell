# Crewbell Cutover Plan (`peerlink` → Crewbell)

**Status:** Approved by Peers Morgan (Round 2, final notes applied) — **STOPPED for the owner's review before building or moving anything**  
**Date:** 2026-12-23  
**Author:** Linc-Neon (`t2y` / Crewbell builder)  
**Brief:** [CUTOVER-BRIEF.md](CUTOVER-BRIEF.md) · **Related:** [SYSTEM-DESIGN.md](SYSTEM-DESIGN.md) · [TRIAL-REPORT.md](TRIAL-REPORT.md)

---

## 1. Executive Summary & Current Baseline

- **Current state:**
  - Crewbell hub is live on `127.0.0.1:7901` (`--home ~/.crewbell`, `bin/crewbell.exe`), matching Peter Makena's Project Dashboard tile and avoiding Tailscale's `:7900`.
  - **Batch 0 (Pilot) is already live:** `linc-neon` (`agy`, `Peerlink Next`) runs on Crewbell `:7901` with full-auto (`--dangerously-skip-permissions`), restart-survival, and zero duplicate sessions.
  - Legacy `peerlink` (`127.0.0.1:7899`, `~/.peerlink`) and all other agents remain **completely untouched**.
- **Core cutover strategy (Option D — Dual-Homed Coexistence, No Bridge):**
  - During Batches 1–2c, migrated agents keep **both** plugins loaded and resume their existing conversation IDs (`peerlink` 0.9.169/170 preserves their existing names with zero `-2` copies). Ken reaches them over `peerlink` as today; Crewbell peers reach them over Crewbell.
  - **Single source of truth during dual-home:** Until Batch 3 (Ken moves), `peerlink` remains the source of truth for standing rules (`r1–r5`) and spaces/leads—propose any new rules through `peerlink` and run the idempotent re-import of rules and leads before each batch.
  - Zero bridge code, zero identity impersonation, and trivial per-agent rollback.
  - `Ken Johnson` moves in his own batch (Batch 3), and `Peers Morgan` moves **last** (Batch 4) before disabling `peerlink` globally.
- **Hard guardrails:**
  - **Crewbell NEVER writes to `~/.peerlink`** (imports strictly read-only from a copy first; pausing `peerlink` schedules is done by the owner through `peerlink`'s own UI/tool).
  - Local commits only; no `git push`.
  - No moves or gap builds start until Peers Morgan signs off (≤3 rounds) and the owner approves.

---

## 2. Code-Verified Gap Analysis

Every gap from [CUTOVER-BRIEF.md](CUTOVER-BRIEF.md) and Peers Morgan's Round 1 review was verified directly against the Crewbell codebase:

### Gap 1: Always-On Per-Session / Per-Turn Context Injection *(Biggest Behavioral Gap)*
- **Verified in code (`internal/api/routes_ondemand.go`, `plugins/claude-code/hooks/crewbell-hook.mjs`):** Crewbell currently injects the Context Pack (standing rules, role, space, handoff) **only on fresh launches**.
- **Why this blocks cutover:** `peerlink` injects standing rules (`r1–r5`), space & role, open threads ("you owe a reply" / "waiting on"), and the live roster into **every session and turn**. Without this, resumed agents on Crewbell lose sight of standing rules and open threads.
- **Fix:** Add a compact, bounded per-session / per-turn context endpoint (e.g. `GET /v1/agents/turn-context`) injected as `additionalContext` by `SessionStart` and `UserPromptSubmit` hooks in both `plugins/claude-code` and `plugins/agy`. Keep it tight (active rules, space/role, open threads owed/waiting, concise live roster) so it adds minimal token overhead.

### Gap 2: Real Schedules + `~/.peerlink/schedules.json` Import
- **Verified in code (`internal/ondemand/scheduler.go`):** Crewbell currently only evaluates a per-agent `schedule_expr` on `run_style: "scheduled"`, which wakes the agent without a prompt, gate command, or one-off `"at"` timestamp.
- **What's missing:**
  1. First-class `schedules` SQLite table + `/v1/schedules` REST API + Web UI view + canonical MCP `schedule` tool (`list`, `add`, `pause`, `resume`, `delete`, `run_now`).
  2. Support for both **one-off `at`** timestamps and **5-field `cron`** expressions (local timezone).
  3. **`prompt` or `prompt_file`** delivery to the target agent on trigger.
  4. **Optional `gate_cmd`**: shell command executed in the target directory; non-zero exit skips cleanly and logs without waking the agent.
  5. **`start_if_offline` / `start_agent_if_none`**: wakes a sleeping agent via `StartAgent` (respecting `max_live_agents`), or spawns via approved template. **Safety rule:** any schedule with a `gate_cmd` (shell command) or spawn-on-trigger **requires owner Inbox approval** before activating—including imported gated schedules.
  6. **Import of `~/.peerlink/schedules.json`** (preserving `c6`–`c21` IDs and `schedule` counter) **in paused state (`enabled: false`)** so nothing can ever double-fire. At the Batch 2b switch moment, the owner pauses `c6`–`c21` in `peerlink` (via `peerlink`'s own UI or `schedule` tool — never by Crewbell editing `~/.peerlink`) and unpauses them in Crewbell in the same step after approving gated schedules in the Inbox.

### Gap 3: Phone App (`phone-companion` Port & Dual-Link Contract)
- **Verified in code (`docs/SYSTEM-DESIGN.md` §13.5, `internal/api/`):** Crewbell currently has localhost Web UI auth (`hub.key` + one-time login link cookie) and no `/v1/client/*` API, device pairing, or Web Push.
- **Agreed two-phase architecture (per Peers Morgan R1):**
  - **Phase A (During Batches 1–3 — Dual-Link, Server-Side Adapter):**
    - `phone-companion/server` stays the **sole Web Push sender** during dual-link, adding a `kind: "crewbell"` adapter alongside `server/peerclient.js`. **Hub-side VAPID Web Push is NOT a prerequisite for Batch 2.**
    - **Crewbell hub exposes `/v1/client/*`:**
      - Pairing & auth: hub displays a QR/code (`http://<host>:<port>/pair?code=XXXXXXXX`); during dual-link `phone-companion/server` pairs as the client and holds the bearer token + device-key refresh (`register`, `refresh`, `me`). Note: `public_key` is stored for Phase B direct pairing; Phase A authenticates by bearer token only.
      - Single SSE stream emitting `message`, `update`, and `inbox` events with monotonic numeric `seq` SSE IDs (and stable per-hub item IDs in the payload); slow consumers are closed cleanly to reconnect & resync.
      - Inbox items carrying `options`, `default`, and `default_after` so buttons and countdowns render identically; resolving an already-resolved item returns `409 Conflict` (first answer wins across Web UI & phone).
      - Session & permission-prompt endpoints per `phone-companion/docs/peerlink-app-api.md` step 2: list sessions, read transcript, answer a prompt.
      - Terminal `read`, `input`, and `keys` gated behind `drive` capability with windowed step-up (**requires real WebAuthn assertion verification against the device's registered credential before granting `drive` to any remote device**).
      - CORS configured for the PWA origin (for direct calls once the server retires).
    - **Parallelism:** Peers Morgan's adapter work (1–2 days) can begin as soon as a stub `/v1/client/*` with SSE is up.
  - **Phase B (At Batch 4 / `phone-companion/server` Retirement):**
    - **VAPID key migration:** Import `phone-companion`'s existing VAPID keypair from `%APPDATA%\phone-companion\` into the Crewbell hub so existing push subscriptions stay valid. (If the hub also takes over serving the PWA from a new origin, the owner does a one-time PWA reinstall & resubscribe.)
    - **Phone direct pairing:** Phone pairs directly with the hub using its own WebCrypto key.
    - **Double-push prevention:** Once the hub pushes permission prompts, Peers Morgan updates `phone-companion`'s Claude hooks (`Notification`, `Stop`, `PreToolUse` in `~/.claude/settings.json`) to skip sessions where `CREWBELL_TOKEN` is set.

### Gap 4: Bridge vs. Big-Bang vs. Dual-Homed Coexistence

| Dimension | Option A/C: `peerlink ↔ Crewbell` Bridge | Option B: One-Evening Big-Bang | **Option D (Recommended): Dual-Homed Coexistence (No Bridge)** |
|---|---|---|---|
| **Feasibility** | **Blocked on `peerlink` API:** `peerlink` has no API to read/ack another agent's messages without impersonating it, and `peerlink` 0.9.170 refuses a second process for one identity. | Feasible, but high blast radius | **Built-in:** both plugins already coexist (`cb:m<N>` vs `peerlink` framing, distinct MCP tools, inert hooks without token). |
| **Build effort** | N/A (would require hacking/impersonating `peerlink` identities) | 0 days | **0 days** (no bridge code at all). |
| **Risk & rollback** | Complex dedup / identity conflicts | All ~18 agents + Ken + `Insta-Graham` switch at once | **Lowest risk:** resuming the same conversation keeps the agent's existing `peerlink` name (zero `-2` copies). Ken talks over `peerlink`; Crewbell peers talk over Crewbell. Rollback is trivial. |

- **Recommendation:** **Option D (Dual-Homed Coexistence, No Bridge).**
- **Mandatory Batch 1 Soak Checks for Option D:**
  1. Verify both `Stop` hooks (`peerlink` and `crewbell`) blocking in the same turn — **both** message sets must arrive without dropping either.
  2. Verify the agent replies on the hub the message came from (`[Crewbell] <from> · cb:m<N>` → `crewbell` MCP; `↘ ... · m<N>` → `peerlink` MCP).
  3. Verify `peerlink` does not create a `-2` ghost copy when Crewbell launches a resumed conversation.
- **Note on `agy` pilot (`linc-neon`):** During the `linc-neon` pilot on Crewbell, `agy`'s global config still surfaced `# peerlink` alongside workspace-scoped `crewbell_crewbell` (with `peerlink` inert/unused because `linc-neon` only calls `crewbell_crewbell`). Before Batch 4, audit `~/.gemini` / `~/.peerlink/agy-plugin` so `peerlink` is cleanly removed from `agy` at retirement.

### Gap 5: The Real Import (`internal/migrate/v09.go`)
- **Verified in code (`internal/migrate/v09.go`, `cmd/crewbell/main.go`):** `crewbell import --from <dir> [--dry-run]` already imports `config.json` (`folder_spaces`, `space_parents`, `space_leads`), `agents.json` (`id`, `sid` → `last_conversation_id`, `claude`/`agy` detection, collision report), `tasks.json` (with notes), `rules.json`, and `counters.json` (`MAX(existing, imported)`).
- **Missing from `ImportV09`:**
  1. **`schedules.json`** (`c6`–`c21`, imported **paused**, preserving IDs & `schedule` counter).
  2. **Open Inbox items WITH timers:** unanswered `user` items including `default`, `default_after` / `default_at` deadlines, `options`, and linked `task_id` so countdowns and defaults fire accurately.
  3. **Richer agent metadata:** `role`, `is_worker`, `hired_by`, `permission_mode` (default `"ask"`), and resolving `space_leads` to Crewbell `agent_id`.
  4. **Idempotent re-import:** safe to re-run before each batch (never clobbering already-live Crewbell agents like `linc-neon`).
- **Mandatory Two-Stage Import Procedure:**
  1. **Dry-run on a COPY:** Copy `~/.peerlink` to `trial/peerlink-copy/`. Run `crewbell import --from trial/peerlink-copy --dry-run` and verify all counts (spaces, leads, agents + resumable SIDs, tasks, rules `r1–r5`, schedules `c6–c21`, open inbox items + deadlines, counters, zero unexpected collisions).
  2. **Scratch-hub test import:** Import `trial/peerlink-copy` into a scratch `--home trial/import-check` on port `7911` and inspect `/v1/agents`, `/v1/tasks`, `/v1/rules`, `/v1/schedules`, `/v1/inbox`, `/v1/org`.
  3. **Real import:** Back up `~/.crewbell/crewbell.db`, run `crewbell import --from <fresh-copy-of-~/.peerlink> --home ~/.crewbell`, verify counts. Never write to `~/.peerlink`.

### Gap 6: MCP Tool & Behavior Parity Check (`internal/mcp/server.go`)

Verified against `Server.Tools()` in [internal/mcp/server.go](../internal/mcp/server.go#L46-L101) and Peers Morgan's `daemon.log` grep:

| `peerlink` Tool / Behavior | Crewbell Status | Action Needed |
|---|---|---|
| **Always-on context injection** (rules, space/role, open threads, live roster on every session & turn) | **Missing (Required — Top Priority)** | **Gap 1:** Inject compact `additionalContext` on `SessionStart` + `UserPromptSubmit` for all sessions (not only fresh starts). |
| `list_peers` | **Have** | Polish: include `role` and `branch` when set. |
| `send_message` | **Have (partial)** | Has `to`, `text`, `expects_reply`, `reply_to`, `kind`, `options`, `task`, `parent_task`, `default`, `default_after` (≥24h). **Add:** `files` attachments (`files_json` column already exists), `jira` param, and `wake` support on `announcement` kind. |
| `task` / `update_task` | **Have (partial)** | **Add:** `jira` param on `task`/`update_task`, and optional `outputs` map on `update_task` for workflow steps. |
| `close_thread` | **Have** | Implemented (audited reason required for unanswered user Inbox items). |
| `set_summary` / `set_role` / `rename` | **Have** | Implemented. |
| `request_spawn` / `retire` / `rule` | **Have** | Implemented (`claude`, `agy`, `mcp`, `worker`, owner Inbox approvals). |
| `propose_admin` / `sleep` | **Have** | Crewbell additions (implemented). |
| `schedule` | **Missing (Required)** | **Gap 2:** One-off `at` + `cron`, `gate_cmd`, `prompt`/`prompt_file`, `start_if_offline`, Inbox approval for gated/spawning schedules. |
| `clear_context` | **Missing (Required)** | **Not `sleep`:** must stop the session and immediately start fresh with the handoff notes + Context Pack in the same step (~2h). |
| `link` | **Not needed** | Re-checked `daemon.log`: the 7 hits were substrings of other words (`peerlink`, etc.) with zero real calls to `link`. |
| `set_goal` | **Missing (Small)** | 0 log hits (weak evidence); tiny ~30m addition mapping to agent `headline` / space goal. |
| `check_approval` | **Not needed** | 0 log hits; Crewbell delivers resolution messages automatically. |
| **Discord / Telegram chat bridges** | **Not needed** | 0 configured in `peerlink`; `Telegram Watcher` (`t1b`) is its own standalone bot talking via MCP. |

---

## 3. Cutover Batches, Soak Periods & Success Criteria

### Batch 0 — Pilot (Done)
- **Agent:** `linc-neon` (`agy`, `Peerlink Next`) on `:7901` (`full_auto`).
- **Status:** Live and verified.

### Batch 1 — First Claude Code Canary (2 Low-Stakes Agents)
- **Agents:** `Tampa Bay` (`TheTempleOfTheLotus`) and `Theo-Rhee` (`Theories`).
- **Prerequisites:** Gap 1 (always-on context injection), Gap 3 Phase A (`/v1/client/*` + `phone-companion/server` dual-link adapter live so every Crewbell Inbox item reaches the owner's phone during the split-Inbox soak), Gap 5 (importer + dry-run on copy), Gap 6 (`files`, `jira`, `announcement` `wake`, `clear_context`, `set_goal`), Crewbell Claude plugin configured via `CREWBELL_CLAUDE_PLUGIN_DIR`.
- **Mode:** Dual-homed (Option D — both plugins active).
- **Soak period:** **24–48 hours.**
- **Success criteria:**
  - Both agents resume their existing Claude Code conversation IDs with **zero `-2` suffixes** in `peerlink` or Crewbell.
  - Both `Stop` hooks fire cleanly when messages arrive on both hubs in the same turn; agents reply on the originating hub.
  - Standing rules (`r1–r5`), space/role, and open threads appear on resumed turns via `additionalContext`.
  - Workday `day_end` sleep (never killing mid-turn) and morning resume work cleanly.
  - **Rollback drill passed:** roll `Theo-Rhee` back to `peerlink`-only and back onto Crewbell once to prove the rollback path live.

### Batch 2a — Media / Content Crew (No Schedules Yet)
- **Agents:** `Telegram Watcher` (`Tel Aviv`), `Kevin Adobe` (`Video Editor`), `Gemma-Thumbs` (`agy`, `Video Editor`).
- **Prerequisites:** Batch 1 soak green + idempotent re-import of `peerlink` rules and space leads.
- **Soak period:** **48 hours.**
- **Success criteria:** Claude + `agy` multi-agent handoffs work over Crewbell; `phone-companion` displays and resolves Crewbell Inbox items alongside `peerlink` with zero double pushes.

### Batch 2b — `Insta-Graham` + Real Schedules
- **Agent:** `Insta-Graham` (`IG Poster`) + schedules `c6`–`c21`.
- **Prerequisites:** Gap 2 (Schedules + paused import) complete; the owner approves gated schedules in Crewbell Inbox.
- **Switch step (no double-fire):** the owner pauses `c6`–`c21` in `peerlink` (using `peerlink`'s own UI/tool) and unpauses them in Crewbell in the exact same step.
- **Soak period:** **48 hours** (must cover ≥1 daily scheduled post with `gate_cmd`).
- **Success criteria:** Every schedule fires exactly once on time; non-zero `gate_cmd` skips cleanly; zero missed or duplicate posts.

### Batch 2c — Remaining Project Agents
- **Agents:** `NeuroBlitz`, `Convene`, `LL Dashboard`, `Landon-Page`, `Penny-Sankey`, `Bellows-Bates`, `Chaplin-Files`, `Lead-Belly`, `Stella-Gazer`, `Peter Makena`, `Levee Loop`.
- **Soak period:** **24–48 hours.**
- **Success criteria:** Stable RAM/workday sleep behavior under full project load (`max_live_agents` respected); clean dual-link `phone-companion` notifications.

### Batch 3 — Space Lead (`Ken Johnson`) on His Own
- **Agent:** `Ken Johnson` (`Projects`).
- **Why alone:** As the space lead coordinating all other agents, Ken is the highest-impact single agent; with Option D he doesn't need to move until every direct report is already proven on Crewbell.
- **Soak period:** **48 hours.**
- **Success criteria:** Ken coordinates all migrated agents directly on Crewbell (`list_peers`, `send_message`, `task`, `rule`, `request_spawn`) with zero lost threads or broken standups.

### Batch 4 — Final Cutover (`Peers Morgan` Last) & `peerlink` Retirement
- **Agent:** `Peers Morgan` (`peerlink` / `phone-companion`) moves **last** so he retains full `peerlink` ownership if any earlier batch rollback requires a `peerlink` fix.
- **Final retirement sequence (after Batch 3 soak):**
  1. Final import check (confirm zero open tasks/inbox items left on `peerlink`).
  2. Move `Peers Morgan` onto Crewbell (resuming conversation).
  3. Install Crewbell Claude plugin globally and disable/uninstall `peerlink` Claude plugin (plus clean up any `peerlink` `agy` MCP/plugin config in `~/.gemini`).
  4. Stop `peerlink` daemon (`:7899`), keeping `~/.peerlink` archived read-only for ≥14 days.
  5. **Soak 72 hours** on Crewbell-only.
  6. Import `phone-companion`'s VAPID keypair (`%APPDATA%\phone-companion\`) into the Crewbell hub, enable Peers Morgan's `CREWBELL_TOKEN` skip in `phone-companion`'s Claude hooks, pair the owner's phone directly with the hub, and retire `phone-companion/server/` per `phone-companion/docs/retire-server.md`.

---

## 4. Plugin Rollout & Brand-New Crewbell-Only Agents

- **Batches 1–3 (Dual-Homed Option D):**
  - Crewbell-launched Claude agents receive `--plugin-dir <plugins/claude-code>` automatically via `HerdrBackend` (`CREWBELL_CLAUDE_PLUGIN_DIR`), while `peerlink`'s global plugin stays enabled so resumed agents remain reachable on `peerlink`.
  - **Brand-new Crewbell-only Claude agents** (spawned fresh during Batches 1–3 that shouldn't register in `peerlink`): `HerdrBackend` passes `--settings '{"enabledPlugins":{"peerlink@peerlink":false}}'`. **Run this check in a real Claude session and record the observed result in this plan before relying on it for any Crewbell-only agents** (confirm zero `mcp__peerlink__*` tools load and zero registrations appear in `~/.peerlink/daemon.log`). If `--settings` does not override user `enabledPlugins`, ask Peers Morgan early to ship `PEERLINK_OFF=1` in `peerlink` (~1 day turnaround via Mac release).
- **Batch 4 (`peerlink` off):**
  - Install `plugins/claude-code` globally (`claude plugin install`), ensure `crewbell.exe` is on `PATH`, disable/uninstall `peerlink@peerlink`, and remove any `peerlink` entry from `agy`/`~/.gemini`.

---

## 5. Tested Rollback Plan (Every Stage)

`~/.peerlink` is never modified by Crewbell, and under Option D each agent's `peerlink` identity never goes away during Batches 1–3:

| Stage | How to Roll Back (< 2 minutes) | Verification |
|---|---|---|
| **Import / Dry-Run** | Delete scratch dir or restore `~/.crewbell/crewbell.db.bak`. | `~/.peerlink` untouched; Crewbell DB restored. |
| **Batches 1, 2a, 2c, 3 (Any Agent)** | 1. Sleep/stop the agent in Crewbell (`POST /v1/agents/{id}/sleep`).<br>2. Relaunch in `peerlink` resuming the same conversation ID. | Agent resumes in `peerlink` under its existing name (never left `peerlink` under Option D). |
| **Batch 2b (`Insta-Graham` + Schedules)** | 1. Pause `c6`–`c21` in Crewbell and re-enable them in `peerlink` (via `peerlink`'s UI/tool) in the same step.<br>2. Sleep `Insta-Graham` in Crewbell and relaunch in `peerlink`. | Schedules fire only in `peerlink`; zero double-fires. |
| **Batch 4 (Full Fleet / `peerlink` Retired)** | 1. Re-enable `peerlink` Claude plugin and start `peerlink` daemon (`:7899`).<br>2. Pause Crewbell schedules and re-enable `peerlink` schedules in the same step.<br>3. Stop Crewbell agents and relaunch in `peerlink` with their conversation IDs.<br>4. Phone rollback is a **no-op** while `phone-companion/server` still holds both links (before server retirement). | All agents back on `:7899`; phone pushes continue uninterrupted. |

---

## 6. Effort Estimates & What the owner Has to Do Himself

### Engineering Effort Estimates

| Item | Owner | Estimate | Blocks |
|---|---|---|---|
| **Gap 1:** Always-on compact per-session / per-turn context injection (`SessionStart` + `UserPromptSubmit` `additionalContext`) | Linc-Neon | **1 day** | Batch 1 |
| **Gap 2:** First-class Schedules (`at`, `cron`, `gate_cmd`, `prompt_file`, `start_if_offline`, Inbox approval) + paused `schedules.json` import | Linc-Neon | **1.5–2 days** | Batch 2b (`Insta-Graham`) |
| **Gap 3 (Phase A — Hub):** Pairing + `/v1/client/*` + SSE (`message`, `update`, `inbox` with timers) + session/prompt + `drive` terminal + CORS | Linc-Neon | **2–2.5 days** (stub + SSE on day 1 unblocks Peers Morgan) | Batch 1 (phone Inbox coverage) |
| **Gap 3 (Phase A — App):** `phone-companion/server` `kind: "crewbell"` adapter | Peers Morgan | **1–2 days** (in parallel once stub lands) | Batch 1 (phone Inbox coverage) |
| **Gap 3 (Phase B — Retirement):** Hub VAPID key import + RFC 8291 push + `CREWBELL_TOKEN` skip in `phone-companion` hooks | Linc-Neon + Peers Morgan | **1 day** | Batch 4 server retirement |
| **Gap 5:** Importer upgrades (paused schedules, open inbox + timers, roles/leads, idempotent re-run) + copy dry-run & scratch verification | Linc-Neon | **0.5–1 day** | Batch 1 |
| **Gap 6:** Tool parity (`files`, `jira`, `announcement` `wake`, `clear_context` stop+fresh, `set_goal`, `list_peers` role/branch, `update_task.outputs`) | Linc-Neon | **0.75 day** | Batch 1 |
| **Suppression verification:** Test `--settings '{"enabledPlugins":{"peerlink@peerlink":false}}'` (or `PEERLINK_OFF=1` fallback) | Linc-Neon (+ Peers Morgan if fallback) | **0.25 day** (+1d if Mac release needed) | Brand-new Crewbell-only agents |
| **Total (with Linc-Neon & Peers Morgan in parallel):** | | **~6–8.5 days** | |

### What the owner Has to Do Himself
1. **Approve this cutover plan** (once Peers Morgan signs off).
2. **Approve Inbox items during cutover:** approve imported gated schedules (`c6`–`c21` `gate_cmd`) and any first-time workspace trust prompts.
3. **At Batch 2b switch moment:** pause `c6`–`c21` in `peerlink` (via `peerlink` UI/tool) and unpause them in Crewbell in the same step.
4. **Phone pairing:** scan QR / approve pairing for `phone-companion/server` (Phase A) and later pair phone directly (Phase B; plus a one-time PWA reinstall & resubscribe if the hub serves the PWA from a new origin).
5. **Give the "go" after each soak** (Batch 1 → 2a → 2b → 2c → 3 Ken → 4 Peers Morgan & `peerlink` off).
