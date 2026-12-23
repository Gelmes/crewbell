# Crewbell On-Demand Agents, Pipelines, Terminal Panel & Cost View

**Status:** Approved by Peers Morgan (Round 2, with refinements a–c applied)  
**Date:** 2026-12-22  
**Author:** Linc-Neon  
**Approved Scope:** [NEXT-PHASE-BRIEF.md](NEXT-PHASE-BRIEF.md)

---

## 1. Problem & Core Principle

Running dozens of idle coding agents simultaneously consumes ~11 GB of local RAM (measured: 42 Claude sessions ≈ 7.9 GB + Node helpers ≈ 2.2 GB + `agy` ≈ 1 GB) **without** saving tokens: every turn re-sends conversation history, and prompt caches expire after minutes to an hour. Token cost follows history size, not process uptime.

Crewbell therefore separates **agent identity & state** (always durable in SQLite) from **OS process lifetime** (started on demand), governed by three strict rules:

1. **Clear lifecycle vocabulary (`sleep` vs `retire`):**
   - **`sleep`** is every temporary process stop (day-end cutoff, opt-in idle timeout, `one-shot`/`scheduled` completion, and the UI panel's **Sleep** button—available for all styles, including `always-on`). Sleeping agents keep their `agent_id`, `canonical_name`, `last_session_id`, and handoffs, and can wake on demand.
   - **`retire`** is **permanent** (`retired_at > 0`), never auto-woken, and **owner-only** in the UI.
2. **Stay on for the day (the owner's rule):** Never put agents to sleep too quickly. Frequent restarts/handoffs warp context. Once an agent starts for the workday, it **stays on for the day**—no short idle timeouts. It sleeps only at the configurable **day-end cutoff** (default `03:30` local time), when the owner clicks **Sleep**, when the agent calls `sleep`, or when its style is explicitly `one-shot` or `scheduled`. Idle timeouts are **opt-in only** and must be generous (**hours**, minimum `2h`, default `0` = disabled).
3. **Continuity first:** When starting an agent, prefer **resuming the same conversation** (`--resume` / `--conversation`) whenever it is from the same cutoff-adjusted workday and its context size is below threshold. Use a **fresh session + Start Context Pack** only across workdays, when context is oversized, when resume fails, or when the owner clicks **Start Fresh**.

---

## 2. Run Styles, Cutoff-Adjusted Workday & RAM Cap

Every agent has a `run_style`:

| Run Style | Default? | Starts When | Sleeps When |
|---|---|---|---|
| `workday` | **Yes (DEFAULT)** | Owner clicks Start, or peer message/task arrives | Day-end cutoff (when idle), owner Sleep, or agent `sleep` |
| `always-on` | No | Hub startup / owner Start | Owner Sleep only (never auto-slept at cutoff or idle) |
| `wake-on-message` | No | Peer message or task arrives (or owner Start) | Day-end cutoff (default), OR opt-in `idle_timeout_hours >= 2`, or owner Sleep |
| `scheduled` | No | Cron/wall-clock trigger (e.g. `09:00` weekdays) | Task/turn completes (or day-end cutoff if `stay_on_after_run: true`), or owner Sleep |
| `one-shot` | No | Task or pipeline step assigned | Automatically sleeps once its task transitions to `done` / `failed`, or owner Sleep |

### Cutoff-Adjusted Workday (`WorkdayKey(now, cutoff)`)
- Hub setting `day_end_cutoff` (stored in `settings` table, default `"03:30"` local time, configurable via `PUT /v1/settings` and Setup view).
- **`WorkdayKey(t, cutoff)`** computes the workday date in local time: if local clock time `< cutoff` (e.g. `01:00` with cutoff `03:30`), it returns the **previous calendar date** (`YYYY-MM-DD`). Both `last_session_day` and launch checks use `WorkdayKey`, so a `01:00` session belongs to the same workday and resumes seamlessly after midnight.

### Scheduler (`internal/lifecycle/scheduler.go`) — Never Kill Mid-Turn
- A lightweight 60s background ticker evaluates:
  1. **Day-end cutoff:** Once per workday after local time passes `day_end_cutoff`, iterates live `workday` and `wake-on-message` agents. **Never kills a turn in progress:** if an agent is busy (`busy == true` or `hc get` reports `working`), it **skips** that agent and retries on the next tick until idle, then runs the graceful sleep + handoff flow. (`always-on` agents are skipped.)
  2. **Opt-in idle timeout:** Only for agents with `idle_timeout_hours >= 2` (values `< 2` other than `0` are rejected with HTTP `400`). Skips busy agents; triggers graceful sleep when idle for `>= idle_timeout_hours`.
  3. **Scheduled runs:** Triggers `scheduled` agents whose schedule matches the current minute (deduped by `last_scheduled_minute`).

### RAM Budget Guard (`max_live_agents`)
- Hub setting `max_live_agents` (default `12`, configurable via `PUT /v1/settings` and Setup view).
- **`always-on` agents count toward `max_live_agents`** because they occupy real local RAM.
- When wake-on-message (e.g., a broadcast hitting 20 sleeping agents) would exceed `max_live_agents`:
  - Crewbell **does not spawn** past the cap; the sleeping agent is added to a **FIFO wake queue** and its message stays safely queued in `deliveries` (`state = 'queued'`).
  - Crewbell posts a deduped Inbox `fyi` explaining which sleeping agent(s) are waiting on the cap.
  - **Automatic FIFO promotion:** As soon as any live agent sleeps or retires and a slot frees, Crewbell promotes the oldest queued agent automatically.
  - **Owner override:** Clicking **Start** explicitly in the Web UI bypasses the cap (with a toast warning) so the owner is never locked out of starting an agent he needs right now.

---

## 3. Continuity First: Resume, Fallback & Agent-Written Handoffs

### Data Model Additions (`internal/store/schema.go`)
Extend `agents` table (idempotent `ALTER TABLE` migrations on existing DBs):
- `run_style TEXT NOT NULL DEFAULT 'workday'`
- `idle_timeout_hours INTEGER NOT NULL DEFAULT 0` (`0` = disabled; if `> 0` must be `>= 2`)
- `schedule_expr TEXT NOT NULL DEFAULT ''`
- `last_session_id TEXT NOT NULL DEFAULT ''` (CLI session/conversation ID captured by hooks)
- `last_session_day TEXT NOT NULL DEFAULT ''` (cutoff-adjusted `WorkdayKey`, `YYYY-MM-DD`)
- `context_tokens INTEGER NOT NULL DEFAULT 0`
- `context_source TEXT NOT NULL DEFAULT 'unknown'` (`exact` | `estimated` | `unknown`)
- `context_limit_tokens INTEGER NOT NULL DEFAULT 120000`
- `total_tokens_in INTEGER NOT NULL DEFAULT 0`
- `total_tokens_out INTEGER NOT NULL DEFAULT 0`
- `last_activity_at INTEGER NOT NULL DEFAULT 0`

New `agent_handoffs` table:
```sql
CREATE TABLE IF NOT EXISTS agent_handoffs (
  id TEXT PRIMARY KEY,
  agent_id TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  reason TEXT NOT NULL,          -- day_end | owner_sleep | agent_sleep | one_shot | idle_timeout | manual
  source TEXT NOT NULL,          -- agent_written | snapshot_fallback
  summary TEXT NOT NULL,
  open_tasks_json TEXT NOT NULL DEFAULT '[]',
  session_id TEXT NOT NULL DEFAULT '',
  context_tokens INTEGER NOT NULL DEFAULT 0
);
```

New `settings` table (`key TEXT PRIMARY KEY, value TEXT NOT NULL`) storing `day_end_cutoff` (`"03:30"`) and `max_live_agents` (`"12"`).

### Launch Decision Rule (`ChooseLaunchMode`) & Resume Fallback
When starting/waking an agent (`POST /v1/agents/{id}/start`, optional `{"force_fresh": bool}`):
1. **Resume** (`mode = "resume"`, passing `--resume <id>` to Claude or `--conversation <id>` to `agy`) if ALL hold:
   - `!force_fresh`
   - `agent.LastSessionID != ""`
   - `agent.LastSessionDay == WorkdayKey(now, cutoff)`
   - `agent.ContextTokens < agent.ContextLimitTokens`
2. **Fresh + Start Context Pack** (`mode = "fresh"`) otherwise:
   - Starts a clean CLI conversation and flags the launch so `SessionStart` injects the **Start Context Pack** alongside any unread messages.
3. **Automatic resume fallback:** If a resumed launch fails immediately (missing/corrupt session file, non-zero exit within startup window), Crewbell clears `last_session_id`, logs `launch.resume_fallback`, and automatically retries once as **Fresh + Start Context Pack**.

### Agent-Written Handoff on Sleep (`POST /v1/agents/{id}/sleep` & `sleep` MCP tool)
To avoid weak snapshot handoffs when context will reset—while keeping mid-day sleeps fast and cheap—Crewbell chooses the handoff path based on whether the next start will be **fresh** or **resume**:
1. Add `sleep(handoff?: string)` MCP tool (and optional `handoff` parameter on `retire`).
2. **When the next start will be fresh** (day-end cutoff, `context_tokens >= context_limit_tokens`, or `one-shot` completion):
   - Primary path is an **agent-written handoff**: Crewbell prompts the live idle agent to summarize key decisions, current state, and next steps, and call `sleep(handoff="...")`, waiting up to `N` minutes (default `3m`).
   - If the agent writes the handoff, stores it in `agent_handoffs` with `source = "agent_written"`.
   - **Only if** the agent is dead/unresponsive or times out after `N` minutes does Crewbell fall back to a hub snapshot (`source = "snapshot_fallback"`).
3. **When the next start will resume** (mid-day owner Sleep with `context_tokens < context_limit_tokens`):
   - A fast hub snapshot (`source = "snapshot_fallback"`) is recorded immediately and the terminal sleeps without burning an extra model turn, since the same conversation will be resumed.
4. In both cases, Crewbell stops the terminal via `HerdrBackend.Stop`, fences the current generation, sets `agents.status = 'sleeping'`, and promotes the next agent in the `max_live_agents` FIFO wake queue if any.

### Start Context Pack (`GET /v1/agents/{id}/context-pack`)
Assembled deterministically for fresh launches (never injected on `--resume`), capped ~2,400 chars:
1. **Identity & Role:** `canonical_name`, `space`, `role`, `summary`.
2. **Project Notes:** Space notes (and first ~600 chars of `<cwd>/CREWBELL.md` if present).
3. **Open Tasks:** Active `open` / `in_progress` tasks owned by this agent (IDs + titles + latest note).
4. **Last Handoff:** Most recent `agent_handoffs` record (`summary`, `source`, `reason`, timestamp).
5. **Standing Rules:** Active rules for the agent's space.

---

## 4. Saved Multi-Step Pipelines (Serial by Default)

### Data Model (`internal/store/pipelines.go`)
```sql
CREATE TABLE IF NOT EXISTS pipelines (
  id TEXT PRIMARY KEY,           -- p1, p2...
  name TEXT NOT NULL UNIQUE,
  space TEXT NOT NULL DEFAULT 'default',
  description TEXT NOT NULL DEFAULT '',
  concurrency TEXT NOT NULL DEFAULT 'serial', -- serial (default: 1 active run) | parallel
  steps_json TEXT NOT NULL,      -- [{name, agent_ref, prompt, run_style, on_failure}]
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS pipeline_runs (
  id TEXT PRIMARY KEY,           -- pr1, pr2...
  pipeline_id TEXT NOT NULL,
  status TEXT NOT NULL,          -- queued | running | done | failed | cancelled
  current_step INTEGER NOT NULL DEFAULT 0,
  step_states_json TEXT NOT NULL DEFAULT '[]', -- [{step, task_id, status, note}]
  input_text TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  finished_at INTEGER NOT NULL DEFAULT 0
);
```

### Execution & Concurrency (`internal/pipelines/runner.go`)
- **One active run per pipeline by default (`concurrency = "serial"`):** If a run is already `running` for pipeline `pN`, new `POST /v1/pipelines/{id}/run` requests are stored as `status = "queued"` and automatically promoted in FIFO order when the active run completes—preventing interleaved step context in shared `workday` agents.
- Each step creates a tracked `Task` (`[Pipeline <name> · Step k/N] <step.Name>`), wakes the target agent on demand (respecting `max_live_agents`), and sends the step prompt with `input_text` / previous step's completion note.
- When `update_task` marks the step task `done`, the runner advances to Step `k+1` (or marks the run `done`, posts a 1-line Inbox `fyi`, promotes the next `queued` run, and sleeps `one-shot` step agents via the handoff flow). On `failed`/`cancelled`, pauses/fails the run (unless `on_failure == "continue"`) and notifies the Inbox.

---

## 5. Terminal Side Panel in the Web UI (Owner-Only & Audited)

- Collapsible right-hand **Terminals** side panel (toggleable from any view) listing all non-retired agents with status badge (`online` / `sleeping`), `run_style` chip, `context_tokens` pill, and one-click actions:
  - **Start** (auto-chooses Resume vs Fresh; secondary **Start Fresh** action),
  - **Open** (opens live terminal viewport right in the browser — no `hc attach`),
  - **Sleep** (graceful handoff + temporary stop; works for all run styles including `always-on`),
  - **Retire** (permanent owner-only action behind a confirmation prompt, kept separate from Sleep).
- **Endpoints & Security:**
  - `GET /v1/agents/{id}/terminal/stream` (SSE screen stream from `hc read`, ~350ms poll only while open)
  - `POST /v1/agents/{id}/terminal/input` (`{"text": "..."}` -> `hc send`)
  - `POST /v1/agents/{id}/terminal/keys` (`{"keys": [...]}` -> `hc keys`)
  - **Strict access control:** All three endpoints require **owner authentication** (`requireOwner` — browser `HttpOnly; SameSite=Strict` session cookie or `hub.key` + existing `Host`/`Origin`/`Content-Type` checks). **Agent launch tokens are never accepted** on terminal control endpoints.
  - **Audit logging:** Every `terminal/input` and `terminal/keys` call is recorded in `events.log` (`terminal.input`, `terminal.keys`, with `agent`, `terminal`, and `bytes`/`keys`).

---

## 6. Cost View (RAM, Exact/Estimated Context Size & Token Use)

- **Endpoint:** `GET /v1/cost` (owner-authenticated) returns:
  - Summary: `live_agents`, `sleeping_agents`, `max_live_agents`, `total_ram_mb`, `estimated_saved_ram_mb`, `total_context_tokens`, `day_end_cutoff`.
  - Per-agent metrics: `agent_id`, `canonical_name`, `run_style`, `status`, `cli_kind`, `ram_mb` (sampled from OS process tree of live herdr terminal PID; `0` when sleeping), `context_tokens`, `context_source` (`exact` | `estimated`), `context_limit_tokens`, `recommended_mode` (`resume` | `fresh`), `total_tokens_in`, `total_tokens_out`, `last_session_day`.
- **Accurate Context & Token Reporting (`POST /v1/agents/telemetry`):**
  - **Claude Code:** Hook reads the session JSONL transcript (`transcript_path` from hook stdin), parses the **last assistant entry's `message.usage`** for exact current context: `context_tokens = input_tokens + cache_read_input_tokens + cache_creation_input_tokens` (`context_source = "exact"`), and sums `usage` across assistant entries for `total_tokens_in` / `total_tokens_out`.
  - **Antigravity CLI (`agy`):** Uses exact usage fields if present in transcript/stdin; otherwise estimates from conversation text size and explicitly marks `context_source = "estimated"` (rendered with an `est.` badge in the UI).
- **Web UI Cost Tab:** KPI strip + per-agent table with context progress bar (green `<70%`, amber `70–95%`, red `>=95%` "Fresh recommended") and inline **Start / Fresh / Open / Sleep** buttons.

---

## 7. Implementation Order

Modular, local commits only, live `peerlink` untouched:
1. **Store & Lifecycle:** migrations (`run_style`, `context_tokens`, `context_source`, `agent_handoffs`, `pipelines`, `pipeline_runs`, `settings`), `WorkdayKey`, `ChooseLaunchMode`, `ContextPack`, `Scheduler` (never kills mid-turn, `max_live_agents` guard, opt-in >=2h idle timeout).
2. **Launcher, Handoff & Telemetry:** `HerdrBackend` `Read`/`Keys`/`Stop`/`Inspect`, resume-failure automatic fallback, agent-written handoff sleep flow, OS process-tree RAM sampler, and Claude JSONL exact `usage` / `agy` estimated telemetry.
3. **Pipelines:** `internal/pipelines/runner.go` (serial default + FIFO queue) + `/v1/pipelines` & `/v1/pipeline-runs` API.
4. **Web UI:** Collapsible Terminal side panel (owner-only, audit-logged), Pipelines tab, Cost tab, and run-style/cutoff/cap controls.
5. **Tests:** Unit & scenario tests covering every rule above.
