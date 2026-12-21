# Peerlink-Next System Design

> **Round 1 changes (from Peers Morgan's review):**
> - Added **within-generation fencing & process binding**: tokens bind to their first OS process (`pid` + start time); one live stream per generation (same-process reload replaces cleanly; child/other-process reuse is refused `409`).
> - Replaced invisible draft sessions with an explicit **one-tap Claim / New Agent / Ignore** choice for manually opened sessions (aligning with the 2-minute quickstart).
> - Stated the **same-OS-user threat model** explicitly: file permissions (`0600`) don't stop local agents, so owner auth relies on memory-only tokens + out-of-band confirmation (host screen **or** paired-phone passkey/biometric step-up).
> - Standardized on **one canonical MCP tool schema** served by the hub to all runtimes (Claude Code included), reducing adapters to thin lifecycle hooks only.
> - Added **conversation-ID preservation** in the v0.9 importer so resumed agents keep their existing conversations; stated **v1 is single-machine** (multi-machine federation post-v1); replaced personal rule IDs with generic **"Inbox-Safety Policy"**.

> **Round 2 changes (from the owner's review):**
> - Added **Always-Running & System Tray** design (start at login via Windows Startup/Task, macOS LaunchAgent, Linux systemd user unit / XDG autostart + native tray/menu bar icon).
> - Added **Idempotent Open-UI command** (`<app> open` / `/<app> web`): opens the already-running web session in the browser directly, starting the hub *only* if it isn't running.
> - Proposed **new public name** (`Crewbell` top pick; `Waydesk` and `Signalpost` alternates — verified zero clashes on GitHub/npm).

**Status:** Phase 2 Draft (Round 3) — clean-slate architecture for a public, open-source, local-first multi-agent coordination hub.  
**Related docs:** [REVIEW.md](REVIEW.md) · [COMPARISON.md](COMPARISON.md) · [UI-DESIGN.md](UI-DESIGN.md)

---

## 1. Design Philosophy & v1 Scope

Peerlink-Next is designed from scratch around five invariants:
1. **Small core, clean extensions:** Core handles identity, messaging/delivery, tasks, declared spaces, rules, Inbox, schedules, and canonical MCP tools. Chat bridges, issue trackers, terminal UI mods, worktrees, advisory file locks, and multi-machine federation live outside the core behind a versioned extension API.
2. **Single-machine v1:** v1 targets one developer machine (with optional remote phone/browser access over HTTPS/Tailscale). Multi-machine hub-to-hub federation is explicitly deferred to post-v1.
3. **Explicit identity, never guessed:** Every agent has an immutable `agent_id`, per-launch scoped credentials, monotonic generation fencing, and process-bound single-stream enforcement. Names are display labels only.
4. **Honest, capability-aware delivery:** Deliveries are keyed to `agent_id` in durable SQLite, pushed over persistent streams, and confirmed according to what each runtime's hooks can actually prove.
5. **Structural human safety under a same-OS-user threat model:** Agents run as the same OS user, so owner authority rests on memory-only tokens and out-of-band step-up confirmation (host screen or paired-phone passkey/biometrics), never on file permissions alone.
6. **Opinionated defaults over knob bloat:** Expose only the small set of settings a human actually cares about (spaces & leads, standing rules, approvals & trust—auto-approve rules, worker cap, night guard with safe defaults—quiet hours/escalation, Inbox default delay, paired devices, optional extensions). Auto-tune internal mechanics (burst batching, retry backoff, log rotation, context thresholds) instead of exposing dozens of UI toggles; rare power-user overrides live only in `config.yaml`.

---

## 2. Technology Stack Selection

Python is not required. We evaluated four stacks against the Phase 2 criteria:

| Criterion | **Go** *(Recommended)* | **TypeScript / Node** *(Runner-up)* | **Python** | **Rust** |
|---|---|---|---|---|
| **Windows first-class** | Native Win32/ConPTY libs, zero PATH/shim traps | Good, though native SQLite/PTY addons need rebuilds | Fragile (`pythonw`, Store stubs, PATH, quoting) | Excellent native Win32 support |
| **One-command / single-binary install** | **Single static binary** (~15 MB) via `brew`, `winget`, `scoop`, GitHub Releases | Requires Node runtime (or experimental single-exe bundling) | Requires Python 3.10+ + `pipx`/`uv` | Single static binary |
| **Long-running daemon reliability** | Goroutines, low idle RAM (~15–25 MB), rock-solid HTTP/SSE/WS, pure-Go SQLite (`modernc.org/sqlite`) | Good event loop; higher RAM (~50–80 MB) | GIL + thread-per-long-poll limits | Best RAM/perf, steepest complexity |
| **MCP SDK & agent connections** | Official `modelcontextprotocol/go-sdk`; hub serves canonical MCP directly | Most mature `@modelcontextprotocol/sdk`; native match for Claude Code TS hooks | Official `mcp` Python SDK | Growing `rmcp` ecosystem |
| **Web UI ergonomics** | Small TypeScript/Preact (or vanilla TS) frontend compiled & embedded via `go:embed` | Shared TS types between server, MCP, and UI | Separate frontend or awkward embedded strings | Separate frontend embedded in binary |
| **OSS contributor accessibility** | Very approachable, fast compile, uniform `gofmt` style | Largest contributor pool (JS/TS everywhere) | Very large pool, weaker typing at scale | Highest barrier to casual contributors |
| **Scenario test ergonomics** | `go test` spawns real hub binaries in milliseconds, parallel & race-checked (`-race`) | Good (`vitest`), slower process startup | Good (`unittest`), slower & flakier under threads | Great, slower compile cycles |

### Decision (Settled)
- **Chosen stack: Go** for the hub daemon, CLI, launcher adapters, and canonical MCP server (`crewbell serve`, `crewbell mcp`), with a small **TypeScript web UI** embedded directly into the single binary via `go:embed` (and a thin TypeScript hook shim for Claude Code).
- **License (Settled):** **Apache-2.0**.

---

## 3. System Architecture & Unified MCP Surface

```
┌────────────────────────────────────────────────────────────────────────────┐
│                     Thin Per-Runtime Hook Adapters                         │
│   (Hooks ONLY: wake, busy, confirm_in_turn, structured_prompts — no tools) │
│   Claude Code Hooks (TS)   │   Antigravity CLI Hooks   │   Generic MCP     │
└──────────────┬─────────────┴──────────────┬────────────┴──────────┬────────┘
               │ Persistent SSE/WS          │ Canonical MCP Tools   │
               │ (Per-launch bearer token)  │ (Served by Hub)       │
               ▼                            ▼                       ▼
┌────────────────────────────────────────────────────────────────────────────┐
│                       Peerlink Hub (Single Binary)                         │
│  ┌─────────────┐ ┌──────────────┐ ┌──────────────┐ ┌────────────────────┐  │
│  │  Identity & │ │  Delivery &  │ │ Spaces,Team, │ │ Inbox, Approvals,  │  │
│  │  Fencing    │ │  Capabilities│ │ Tasks, Rules │ │ Schedules, Limits  │  │
│  └──────┬──────┘ └──────┬───────┘ └──────┬───────┘ └─────────┬──────────┘  │
│         └───────────────┴────────────────┴───────────────────┘             │
│                                  │                                         │
│                   ┌──────────────┴──────────────┐                          │
│                   ▼                             ▼                          │
│        ┌─────────────────────┐      ┌────────────────────────┐             │
│        │  SQLite (WAL Mode)  │      │ Structured Event Log   │             │
│        │  (Durable State)    │      │ (greppable events.log) │             │
│        └─────────────────────┘      └────────────────────────┘             │
├────────────────────────────────────────────────────────────────────────────┤
│  Pluggable Launcher Interface       │  Versioned Extension API (SSE+REST)  │
│  (Herdr · tmux · OS terminal)       │  (Discord·Slack·TG·Teams·Jira·Mods)  │
└─────────────────────────────────────┴──────────────────────────────────────┘
```

### One Canonical Tool Schema
The hub serves the **single canonical MCP tool server** (stdio bridge `peerlink mcp` or Streamable HTTP `/v1/mcp`) to **every** runtime—Claude Code, Antigravity CLI, Codex, and future MCP clients alike. Tool names, descriptions, and input schemas live in **one place**. Per-runtime adapters shrink to thin lifecycle hook shims (wake, busy state, turn confirmation, and structured prompt forwarding).

### Repository Layout
```
peerlink-next/
├── cmd/peerlink/           # CLI entrypoint (serve, mcp, init, claim, import, status)
├── internal/
│   ├── store/              # SQLite WAL migrations & typed repositories
│   ├── identity/           # Agents, process-bound tokens, launch generations, fencing
│   ├── delivery/           # Agent-keyed queue, push streams, capability state machine
│   ├── spaces/             # Declared spaces, leads, explicit links, shared folders
│   ├── tasks/              # Task lifecycle, parent/subtask tree, shared notes
│   ├── inbox/              # Default human Inbox, 4-action decisions, safety policy, proposals
│   ├── rules/              # Standing rules & per-agent diff computation
│   ├── schedules/          # Recurring cron + gates + missed-run policy
│   ├── launcher/           # Launcher interface + isolated herdr / tmux / native backends
│   ├── mcp/                # Canonical MCP server (single tool schema for all runtimes)
│   ├── api/                # Versioned REST + SSE/WS server + auth/scope middleware
│   └── migrate/            # Non-destructive v0.9 importer (preserving conversation IDs)
├── web/                    # Small TypeScript Web UI (embedded into binary)
├── plugins/claude/         # Thin Claude Code hook-only adapter
├── extensions/             # Optional out-of-core extensions (chat bridges, etc.)
└── tests/scenarios/        # Real-hub multi-agent scenario test suite
```

---

## 4. Code Standards

- **Modularity:** One clear responsibility per package; unidirectional dependencies (`api` / `mcp` → domain packages → `store`). Subprocess and network I/O never run inside database transactions.
- **File size:**
  - **Normal target:** ~300–500 lines per file.
  - **Guideline:** ~1,000 lines per file (not a strict hard cap—going somewhat over is acceptable when splitting would hurt clarity, with a short note in the file header or PR explaining why).
  - **Enforcement:** Automated lint/CI check emits a **warning** above 1,000 lines rather than failing the build.
- **Function size:** Keep functions focused (~50–80 lines guideline); extract helpers for complex branching or state transitions.
- **Naming:** Short, clear, domain-driven names; zero personal names, hostnames, or private paths in code, tests, or fixtures.
- **Tests:** Every internal package has co-located unit tests (using in-memory SQLite); `tests/scenarios/` runs real hub binaries with fake agents for end-to-end crash, fencing, delivery, and upgrade tests.
- **Lint & Format:** Automated formatting (`gofmt` / `prettier`), static analysis (`golangci-lint` / `eslint`), and CI matrix running on **Windows, macOS, and Linux** on every PR.

---

## 5. State Model, Security Assumptions & Observability

- **Single transactional store (`peerlink.db`, SQLite WAL):** Holds `agents` (including `last_conversation_id`), `launches`, `connections`, `messages`, `deliveries`, `tasks`, `rules`, `schedules`, `inbox_items`, `proposals`, `spaces`, and `extensions`. All multi-table updates happen in one atomic transaction.
- **Core security assumption (same-OS-user agents):** Because coding agents run as the **same OS user** as the hub, file permissions (`0600`) protect only against *other OS users*, **not** against local agents. Therefore:
  - Agent launch tokens are strictly scoped to one `(agent_id, generation)` and can never perform owner actions.
  - Owner credentials (browser session tokens, paired-device keys) are **never** stored in a plaintext file readable by agents—browser sessions live in hub memory (or OS keychain), and sensitive owner actions require **out-of-band confirmation**: either a native host-screen dialog **or** a **paired-phone WebAuthn passkey / biometric step-up** (so owners can act securely away from home).
- **Short human-readable IDs (kept):** Monotonic counters persisted in SQLite issue `a1` (agent), `m123` (message), `t60` (task), `r5` (rule), `c4` (schedule), `p12` (admin proposal), `s93` (spawn).
- **Single greppable event log (`events.log`):** Append-only, size-rotated, one concise line per event (`ts level event agent=a4 gen=3 msg=m123 ...`).

---

## 6. Session Identity & Launch-Generation Lifecycle

### Core Principle: Two-Level Fencing (Across & Within Generations)
Identity is **declared, never inferred**. An agent (`a4`) is a durable entity with a canonical display name (`api`). Every launch or resume mints a **new launch generation** (`gen = prev + 1`) and a **scoped bearer token** (`tok_a4_g3_...`).

1. **Across generations:** The hub stores `active_generation` on `agents`. Any call from `gen < active_generation` is permanently refused (`409 Generation Superseded`). A stale process reconnecting after a network blip can **never** steal the agent back.
2. **Within one generation (preventing hot-reload ghosts & inherited-env leaks):**
   - When a generation token is first presented, the hub **binds it to that process's identity (`pid` + process start time)**.
   - The hub allows **at most one live stream per generation**:
     - A new stream from the **same process** (e.g., a plugin hot-reload) cleanly **replaces** the old stream and closes the old one (`409 Stream Replaced`).
     - A stream from a **different process** presenting the same token (e.g., a child shell inheriting `PEERLINK_TOKEN`, or a manual `claude --resume` started inside an agent's terminal) is **refused (`409 Token Bound to Another Process`)** and instructed to mint a new generation via `peerlink claim`.
3. **Runtime-made continuations vs. user `/fork` (explicit intent, never inferred):**
   - Some runtimes spawn a new background process to continue the same conversation (e.g., Claude Code moving a session to a background PTY host via `--fork-session --resume <old> --session-id <new>`) while the original foreground process remains alive.
   - Unlike a user's `/fork` (which is a **copy**), a runtime-spawned background session is a **continuation**. The adapter explicitly declares **`intent: "continue"` (with `from_gen: N`)** vs **`intent: "copy"`** on connect—never left for the hub to guess:
     - `intent: "continue"` → Hub atomically mints `gen = N + 1` bound to the new process and **immediately fences the old foreground process (`409 Generation Superseded`)**.
     - `intent: "copy"` → Hub registers it as an unclaimed/separate agent so it never steals the original's identity or mail.
4. **Shared folders first-class:** Multiple standing agents (`a1`, `a2`) share one folder natively; `cwd` is metadata, never a lookup key.
5. **Explicit handling of manually opened sessions (no invisible drafts, no silent guessing):**
   - When a user manually opens a CLI session in a folder with no `PEERLINK_TOKEN`, the adapter connects as an **Unclaimed Session** and immediately presents a **one-tap / one-command choice** (in the terminal prompt and Web UI banner):
     - **Claim existing agent** (e.g., *"Attach as `api` (mints gen N+1)"*),
     - **Register as new agent** (pick a name in this folder), or
     - **Ignore** (keep this terminal out of Peerlink).
   - Nothing is silently inferred, and nothing is hidden.

### End-to-End Lifecycle of One Launch Generation

```
1. CREATE     Owner/lead declares agent `a4` (name: "api", space: "acme", cwd: "/projects/acme/api")
              → Hub creates `agents(id=a4, canonical_name="api", active_gen=0)`.

2. LAUNCH     Launcher requests launch for `a4` → Hub mints `gen=1`, `token=tok_a4_g1`, persists in `launches`.
              Launcher starts CLI process with `PEERLINK_AGENT=a4`, `PEERLINK_TOKEN=tok_a4_g1`.
              Process connects over SSE/WS, binds `tok_a4_g1` to `(pid, start_time)`, declares capabilities
              → `a4` is LIVE on `gen=1`.

3. RECONNECT  Network blip / hub restart → Same process reconnects with `tok_a4_g1`.
   (SAME GEN) Hub checks `gen == active_gen (1)` and matching `(pid, start_time)` → accepted seamlessly.
   HOT-RELOAD Same process reloads plugin → new stream replaces old stream; old stream gets `409 Stream Replaced`.
   CHILD LEAK Child process inherits `tok_a4_g1` → `(pid, start_time)` mismatch → refused `409 Token Bound`.

4. /CLEAR     User or agent runs `/clear` inside the same process → `last_conversation_id` updates on `a4`
              without changing `agent_id` or `gen`. Pending deliveries stay attached to `a4`.

5. RESUME     Case A (Reboot / Auto-park resume): Launcher calls `POST /v1/agents/a4/launches` →
   (NEW GEN)  Hub atomically increments `active_gen = 2`, mints `tok_a4_g2`, closes `gen=1` stream, and passes
              `last_conversation_id` to the CLI so it resumes its conversation.
              Case B (Manual `--resume` in a fresh terminal): User picks "Claim as `api`" (or runs
              `peerlink claim api`) → Hub mints `gen=2` bound to the new process and permanently fences `gen=1`.

6. RETIRE     Worker finishes (or owner ends agent) → Adapter calls `POST /v1/agents/a4/retire` and closes
              its stream cleanly (`DELETE /v1/connections/current`). Hub marks `a4` retired immediately—
              no 30s ghost window, no suffix creep on next start.
```

**Display name uniqueness:** `canonical_name` is **never** mutated by collisions. If two *simultaneously live* agents share a name, the UI renders a disambiguator badge (`api · #a4`) rather than renaming the agent to `api-2`.

---

## 7. Messaging, Delivery State Machine & Runtime Capabilities

### Push-First Transport
Adapters maintain a lightweight **persistent push stream** (SSE or WebSocket) to the hub, receiving messages, rule diffs, and commands immediately without 2-second polling churn. (HTTP polling remains only as a fallback for constrained MCP clients.)

### Per-Runtime Capability Matrix
Every adapter declares its capabilities on connect:

| Capability | Tier 1: Full Hooks (e.g. Claude Code) | Tier 2: Partial Hooks (e.g. Antigravity CLI `agy`) | Tier 3: Generic MCP-Only |
|---|---|---|---|
| `push_stream` | Yes (SSE/WS) | Yes (SSE/WS) | Optional (Streamable HTTP / poll) |
| `wake_idle` | Runtime submit API | Pluggable launcher / terminal input | None (waits for next tool call) |
| `confirm_in_turn` | **Full:** turn-start hook confirms message IDs entered context | **Degraded:** `PreInvocation`/`Stop` confirms turn ran (not prompt text) | **Degraded:** transport-delivered only |
| `busy_state` | Native turn hooks | Native `PreInvocation`/`Stop` hooks | Inferred from active tool calls |
| `structured_prompts` | Native permission/question hooks | Native tool hooks + optional screen fallback in launcher | None |

The UI shows an honest capability badge whenever an agent runs in a degraded delivery mode.

### Delivery State Machine (Keyed by `agent_id`)

```
  queued ──(hub pushes on stream)──► pushed ──(adapter receives)──► delivered_transport
                                                                           │
         ┌───────────────(Tier 1/2: turn hook fires)───────────────────────┤
         ▼                                                                 ▼ (Tier 3 degraded: terminal state)
    seen_in_turn ──(reply / task update / turn end)──► completed    [marked "delivered (unverified)"]
```

- **Who moves each state:**
  - `queued → pushed`: **Hub** pushes over the active generation's stream (respecting `wake_for: "needed"`, burst batching, and account usage-limit pauses).
  - `pushed → delivered_transport`: **Adapter** acks receipt. **Idempotency rule:** if an adapter receives a `msg_id` already in its local `seen` set, it **always re-acks** instead of ignoring it—eliminating silent 10× retry drops.
  - `delivered_transport → seen_in_turn`: **Turn hook** confirms the message entered context (Tier 1) or a turn started immediately after delivery (Tier 2). Retries trigger on missing `seen_in_turn` (with exponential backoff).
  - `holding`: Non-waking FYIs and announcements stay in `holding` without triggering retries until the next natural turn.
  - `stuck`: If a Tier 1 wake fails, the adapter retries with bounded backoff (2s, 5s, 10s) before entering `stuck`. While `stuck`, the hub notifies the Inbox/lead and offers one-click **Nudge / Reload** via the launcher.
  - `dead_letter`: After bounded retries (24h max age, surviving restarts), the hub marks the delivery `dead_letter` and notifies the sender once.

---

## 8. Spaces, Tasks, Rules, Schedules & Inbox-Safety Policy

- **Declared Spaces:** A declarative file (`spaces.yaml` / `spaces.json`, editable in Web UI or Git) defines each space, its parent, its explicit `lead` (`agent_id`), and member agents/roles. Optional `.peerlink` files in repos provide lightweight defaults for solo setups, but **never** auto-elect lone leads.
- **Tasks:** Immutable `task_id` (`t60`), owned by `agent_id`, supporting `parent_id` trees, `open → in_progress → done | failed | cancelled`, and single-note broadcast to all subtasks.
- **Rules:** Standing rules (`r1`, `r2`…) scoped globally or per space, injected into turns as **diffs only** so system-prompt caches stay warm.
- **Schedules:** First-class **recurring** schedules (`cron` or interval) bound to `agent_id`, with optional gate commands and an explicit **missed-run policy** (`skip`, `run_once`, or `queue`).
- **Inbox (Default Human Channel) & Inbox-Safety Policy:**
  - User-directed questions, decisions, permission prompts, human tasks, and **admin proposals** land in the Inbox by default.
  - **4-action decision model:** `Approve`, `Edit`, `Reject` (with reason), `Respond`.
  - **Hub Inbox-Safety Policy:** Configurable minimum default delay (defaults to **`24h` / `1d`**; never silently falls back to `30m`), and closing an unanswered user Inbox item requires a non-empty `reason` and automatically posts a 1-line notice to the user.

---

## 9. Core / Extension API Boundary

All external integrations—chat bridges (Discord, Telegram, Slack, Teams), issue trackers (Jira/Linear), terminal UI mods (`herdr` sync), git worktrees, advisory file locks, Web Push, and future multi-machine federation—sit **outside the core** behind one versioned boundary:

- **Versioned HTTP + SSE API (`/v1/...`):**
  - `GET /v1/events` (SSE stream filtered by scope: `inbox.*`, `agent.*`, `task.*`, `message.*`, `prompt.*`).
  - `POST /v1/inbox/{id}/resolve`, `POST /v1/messages`, `POST /v1/agents/{id}/proposals`, `GET /v1/agents`, `GET /v1/tasks`.
- **Scoped Credentials:**
  - `agent:<id>:<gen>` (process-bound) — only acts as itself.
  - `extension:<name>` — explicitly granted capabilities (`inbox:read`, `inbox:resolve`, `messages:bridge`) approved by the owner.
  - `client:<app>` — paired phone/web scopes (`read`, `converse`, `manage`, `drive`, `owner` with host-screen or phone passkey/biometric step-up).

---

## 10. Protocol Versioning, Upgrades, Side-by-Side Dev & Migration

- **Protocol Versioning:** Every connection sends `X-Peerlink-Protocol: 1`. The hub supports an **N-1 compatibility window**.
- **Independent Hub Upgrades:** Agents **never** kill or replace the hub. Upgrading is an explicit user/CLI action (`peerlink upgrade` / `peerlink restart`); adapters reconnect cleanly with their existing generation token.
- **Side-by-Side Dev Isolation:** `PEERLINK_PROFILE=dev` (or `--home <dir> --port <p>`) runs an isolated hub beside the live one so developers and agents never break the bus they ride on.
- **Migration from v0.9:** `peerlink import --from ~/.peerlink [--dry-run]` reads legacy JSON/JSONL files **read-only**, imports agents, spaces, tasks, rules, schedules, ID counters, **and each agent's existing conversation ID(s)** (`last_conversation_id`), so after cutover every agent resumes its own existing conversation seamlessly.

---

## 11. Always-Running Lifecycle, Tray Icon & Open-UI Command

Users should never have to relaunch the hub or re-sign into the web UI by hand after a reboot:

- **Start at Login (the hub itself is the OS login service, opt-in and on by default for desktop installs):**
  - **Windows:** Per-user Startup / Registry Run entry (or Task Scheduler logon task) running the hub headlessly with no console window.
  - **macOS:** Per-user `LaunchAgent` (`~/Library/LaunchAgents/`).
  - **Linux:** `systemd --user` service (with XDG `~/.config/autostart` fallback).
- **Optional System Tray / Menu Bar Companion (thin `/v1` client):** A separate, optional tray client (Windows system tray, macOS menu bar, Linux AppIndicator) that talks to the hub strictly over `/v1` REST + SSE. It shows live status, unread Inbox badge, and quick actions (**Open Inbox**, **Pause Notifications**, **Restart Hub**, **Quit**). If the tray crashes or is never installed, the hub does not notice—the CLI and web UI are complete on their own, keeping per-OS GUI code out of the hub core.
- **Idempotent Open-UI Command (`crewbell open` / `/crewbell web`):**
  - Checks if the hub is already healthy on localhost.
  - If **running**: opens the existing web URL directly in the default browser (preserving the active signed browser session—no re-authentication or second instance).
  - If **not running**: starts the hub cleanly in the background, waits for `/v1/health`, and then opens the browser once ready.

---

## 12. A Stranger's First 2 Minutes

A new open-source user on Windows, macOS, or Linux goes from zero to a working multi-agent team in under two minutes:

1. **Install (15s):** `winget install crewbell` / `brew install crewbell` / `curl -fsSL ... | sh` (single binary, zero Python/Node setup).
2. **Start & pin at login (5s):** `crewbell open` — starts the local hub on `127.0.0.1`, offers to enable **Start at login + Tray icon**, and opens the Web UI (Inbox). Future runs of `crewbell open` simply focus/open the already-running web session.
3. **Connect agents (45s):**
   - Run `crewbell connect claude` or `crewbell connect agy` (installs thin hooks + points the CLI at `crewbell mcp`).
   - Open two terminals in `/projects/acme/api` and `/projects/acme/web`. Each prompts once to register (`api` / `web`)—one tap/enter, no invisible drafts, no guessing.
4. **First interaction (45s):**
   - In `web`, ask: *"Ask `api` what endpoints return orders."*
   - `api` wakes up, replies, and any human decision or permission lands directly in the **Inbox** (and optionally on a paired phone via QR scan).
