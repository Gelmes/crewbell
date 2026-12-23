# Peerlink-Next System Design

> **Round 1 changes (from design review):**
> - Added **within-generation fencing & process binding**: tokens bind to their first OS process (`pid` + start time); one live stream per generation (same-process reload replaces cleanly; child/other-process reuse is refused `409`).
> - Replaced invisible draft sessions with an explicit **one-tap Claim / New Agent / Ignore** choice for manually opened sessions (aligning with the 2-minute quickstart).
> - Stated the **same-OS-user threat model** explicitly: file permissions (`0600`) don't stop local agents, so owner auth relies on memory-only tokens + out-of-band confirmation (host screen **or** paired-phone passkey/biometric step-up).
> - Standardized on **one canonical MCP tool schema** served by the hub to all runtimes (Claude Code included), reducing adapters to thin lifecycle hooks only.
> - Added **conversation-ID preservation** in the v0.9 importer so resumed agents keep their existing conversations; stated **v1 is single-machine** (multi-machine federation post-v1); replaced personal rule IDs with generic **"Inbox-Safety Policy"**.

> **Round 2 changes (from product review):**
> - Added **Always-Running & System Tray** design (start at login via Windows Startup/Task, macOS LaunchAgent, Linux systemd user unit / XDG autostart + native tray/menu bar icon).
> - Added **Idempotent Open-UI command** (`<app> open` / `/<app> web`): opens the already-running web session in the browser directly, starting the hub *only* if it isn't running.
> - Proposed **new public name** (`Crewbell` top pick; `Waydesk` and `Signalpost` alternates — verified zero clashes on GitHub/npm).

**Status:** Phase 2 Draft (Round 3) — clean-slate architecture for a public, open-source, local-first multi-agent coordination hub.  
**Related docs:** [REVIEW.md](REVIEW.md) · [COMPARISON.md](COMPARISON.md) · [UI-DESIGN.md](UI-DESIGN.md)

---

## 1. Design Philosophy & v1 Scope

Peerlink-Next is designed from scratch around five invariants:
1. **Small core, clean extensions:** Core handles identity, messaging/delivery, tasks, declared spaces, rules, Inbox, schedules, and canonical MCP tools. Chat bridges, issue trackers, terminal UI mods, worktrees, advisory file locks, and multi-machine federation live outside the core behind a versioned extension API.
2. **Single-hub, multi-machine ready:** Crewbell uses a **one-hub + lightweight-nodes** topology (plus paired phone/browser clients). v1 runs single-machine by default (`machine_id = "local"`, bound to `127.0.0.1`), while keeping the `machine_id` and per-machine `Backend` seams clean so remote nodes and paired phones plug in without rework (Section 13). Multi-hub federation is not needed.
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

---

## 13. Multi-Machine Server Mode & Phone / Client Pairing

> **Status:** Approved by Peers Morgan (Round 2, with 4 implementation-time notes added below). **Design-first; implementation follows the local pilot.**

**Implementation notes (from Round 2 approval):**
1. **Node outbox idempotency:** Every queued outbound call carries a node-minted idempotency key (`op_id`), deduped at the hub, so reconnect drains never duplicate messages or acks.
2. **Offline node revocation:** If a node is offline when revoked, its local agents continue until it reconnects; on reconnect, the hub responds `409 Device Revoked` and the node immediately stops all its local agents and wipes its device key.
3. **Pairing code hardening:** Pairing codes are single-use, short-lived (~10 minutes), and rate-limited per source to prevent brute-force guessing.
4. **Per-machine timezones:** Each node reports its local IANA timezone; `WorkdayKey` and `day_end_cutoff` evaluate in each machine's local time rather than the hub's timezone.

Crewbell scales across multiple developer machines and mobile devices using a **single-hub + lightweight-nodes + paired-clients** architecture—replacing ad-hoc per-machine daemons with one unified coordination hub and one Inbox.

### 13.1 Topology & v1 Seams (No Rework Later)

- **One Hub (server):** Holds the authoritative SQLite state (agents, spaces, tasks, deliveries, Inbox, pipelines, device registry), serves the Web UI and `/v1/client/*` API, and terminates Web Push (VAPID keys live on the hub).
- **Lightweight Nodes (`role: node`):** Run on every other machine that hosts agents. A node connects **outbound only** to the hub over one long-lived authenticated stream (WebSocket or HTTP/2 over TLS)—no open inbound ports on home or laptop networks.
  - Agents on a remote machine talk **only** to their local node (`127.0.0.1`), which relays `/v1/mcp`, deliveries, telemetry, and terminal I/O over the node stream.
  - Each node maintains a small durable **local outbox** so transient hub outages never drop messages or tool acks; on reconnect, the outbox drains idempotently.
- **v1 Seams (kept clean from day one):**
  - Every `agent` and `launch` carries a `machine_id` (default `"local"`).
  - The hub selects a `launcher.Backend` **per `machine_id`**. Every launcher/terminal operation (`Launch`, `Send`, `Read`, `Keys`, `Stop`, `Inspect`, and process-tree RAM sampling) goes strictly through the `Backend`/`Controller` interface so a `RemoteNodeBackend` implements the exact same contract. The Web UI terminal side panel and idle wakeup **never** invoke `hc` directly from the hub.

### 13.2 Device Identity, Pairing & Instant Revocation

Every remote machine (**node**) and mobile/browser device (**client**) gets its own revocable asymmetric identity—no shared passwords, and **being on the Tailscale tailnet is transport only, never authentication**.

1. **Node Pairing (`crewbell join <hub-url>`):**
   - The node generates a per-device **Ed25519 keypair** (stored in OS keychain / protected local state) and sends a join request with a one-time pairing code (Syncthing-style).
   - The hub queues a `pair` item in the owner's **Inbox** showing device name, role (`node`), public-key fingerprint, and declared allowed folders. Nothing is trusted until the owner approves in the Inbox.
2. **Phone / Client Pairing (QR Code):**
   - The hub Web UI (**Machines & Devices** page) displays a QR code containing the hub URL + short-lived one-time pairing code.
   - The PWA scans the QR code, generates a **non-extractable WebCrypto keypair** (ECDSA P-256 or Ed25519, stored in IndexedDB), signs the hub's challenge, and awaits owner approval in the Inbox.
3. **Instant Device Revocation Sequence:**
   - When the owner revokes a device (`POST /v1/devices/{id}/revoke`, requiring step-up):
     1. Hub marks the device `revoked_at = now` in SQLite atomically.
     2. Hub immediately closes the device's live stream(s) (`409 Device Revoked`).
     3. **If the device is a `node`:** Hub atomically advances/fences **every active launch generation** (`launches.fenced_at = now`) for all agents on that `machine_id`, closes their delivery streams, and rejects any subsequent launch-token request from that machine with `409 Generation Superseded`.
     4. **If the device is a `client`:** Hub invalidates all active client session tokens, SSE streams, and Web Push subscriptions for that device immediately.
     5. Hub writes an audited `device.revoke` event to `events.log`.

### 13.3 Security Model: Capabilities Checked by Both Hub & Node

Remote agents execute code, so every remote action is treated as remote code execution:

- **Per-device capability sets (enforced by BOTH hub and node):**
  - **View-only:** `inbox:read`, `agents:read`, `tasks:read`, `cost:read`.
  - **Answer & Approve *(default for newly paired clients)*:** View-only + `inbox:resolve` (standard questions/approvals), `messages:send`.
  - **Start Agents *(explicitly granted)*:** Answer & Approve + `agents:start`, `agents:sleep`, `spawns:request`, and **`drive`** (terminal/session typing), **scoped to specific `machine_id`s, allowed folders, and runtimes/models**.
  - **Full Owner:** All capabilities including `devices:manage`, `permissions:grant`, `agents:retire`, and hub settings.
- **Node-enforced folder boundary (defense in depth):** Each node keeps its own local `allowed_folders` config and enforces it independently on every launch, spawn, and `drive` command. **Even if the hub is compromised or a client holds `full owner`, the node refuses any launch outside its locally configured `allowed_folders`.** Spawns can be approved either from the hub Inbox or locally on the node.
- **Configurable Bind, Host Allowlist & TLS:**
  - Hub `bind_addr` and `allowed_hosts` become explicit config (default `127.0.0.1:7901` / localhost-only).
  - Opt-in remote access supports either a **Tailscale/WireGuard IP** (recommended zero-port path) or a **public HTTPS domain** (reverse proxy / Caddy / TLS). Plaintext HTTP is refused off-localhost.
  - All remote browser sessions require a **WebAuthn passkey / biometric step-up** (in addition to device key auth).
- **Phone Terminal Typing (`drive`) — Windowed Step-Up (the owner's Rule):**
  - Phone/client terminal typing and session replies are **supported** (`drive` capability, mapped to `start agents` and above, scoped to the same permitted machines and folders; **OFF by default** for new devices until explicitly granted).
  - **Windowed unlock, not per-keystroke:** A single biometric/passkey step-up unlocks `drive` for a **sliding active window** (default **45 minutes**, configurable 30–60 min while actively typing), automatically re-locking when the device locks or the app is backgrounded for more than **10 minutes**.
  - **Separate, rarer step-ups** are still required for truly high-risk actions: approving dangerous/destructive tools, granting/raising device permissions, and pairing or revoking devices.
  - Every `drive` input/keystroke and spawn is **rate-limited and audit-logged** on both hub and node.

### 13.4 Cross-Machine Identity, Offline Machines & Web UI

- **Global space uniqueness:** Agent `canonical_name` stays unique per space across all machines; every agent card displays its `machine_id` badge (e.g., `local`, `work-laptop`).
- **Offline machine behavior:** When a node's outbound stream disconnects:
  - Its agents immediately display **`machine offline`** (distinct from `sleeping`).
  - Messages and tasks addressed to those agents **queue durably at the hub** until that machine reconnects.
  - The hub **never** silently starts or migrates those agents onto another machine.
- **Machines & Devices Web UI:** One page to pair new nodes (`crewbell join` code) or phones (QR code), inspect online/offline status and allowed folders, edit per-device capability scopes, rename, or instantly revoke any device.

### 13.5 Phone Client Plan: Port `phone-companion` (Do Not Build From Scratch)

Instead of building a second mobile UI, Crewbell **ports the existing `phone-companion` PWA** (owned by Peers Morgan):
- **Keep:** The battle-tested PWA frontend (`public/`: chat, gesture terminal, approval cards, Inbox, Push Service Worker, and Fold5 layouts).
- **Drop:** The per-PC Node server (`server/`, ~3k lines). Its responsibilities (transcripts, `hc attach`/read/keys, Claude hook intake, Web Push) move into the Crewbell node and hub.
- **Key architectural win:** Today `phone-companion` holds one link per PC daemon. On Crewbell, the app pairs **once** with the hub (one WebCrypto key, one token, one SSE stream), and the hub merges all machines transparently.
- **Web Push privacy & utility:** Web Push payloads are already end-to-end encrypted to the device (RFC 8291). Include **only** the `agent_name` and `tool_name` (plus item ID) in the push payload so Allow/Deny notification actions work immediately; fetch full prompt details over authenticated HTTPS on open, and require step-up for risky approvals.
- **5-Step Migration Path (Peers Morgan owns app side once `/v1/client/*` lands):**
  1. Hub exposes `/v1/client/*` (inbox, messages, tasks, agents, sessions/prompts, terminal, push registration) matching `phone-companion/docs/peerlink-app-api.md`.
  2. Add a Crewbell adapter beside `server/peerclient.js` with per-link `kind: "peerlink" | "crewbell"` so both run side-by-side during the pilot.
  3. Move Web Push (VAPID keys + dispatch) into the hub.
  4. Serve terminal and chat from the Crewbell node, relayed through the hub.
  5. Retire `phone-companion/server/` per `phone-companion/docs/retire-server.md`.

### 13.6 Brief Comparison with Similar Models

| Model | What Crewbell Adopts | Where Crewbell Differs |
|---|---|---|
| **Tailscale / WireGuard** | Zero-open-port encrypted overlay transport as the easiest multi-machine path. | Tailnet membership is **not** auth—Crewbell still enforces per-device Ed25519/WebCrypto keys, capability scopes, and step-up so a compromised peer on the tailnet cannot control agents. |
| **Syncthing Device Pairing** | Per-device asymmetric keypair + one-time code / QR approval in the UI + independent per-device revoke. | Star topology (**one hub + outbound-only nodes**) instead of mesh sync, giving one authoritative SQLite Inbox and generation fencer without split-brain merges. |
| **MCP Remote (Streamable HTTP)** | Canonical `/v1/mcp` tool schema over HTTP so every runtime speaks one protocol. | Agents talk only to their **local node** (never directly across WAN); the node handles local folder enforcement, local outbox buffering, and outbound multiplexed relay to the hub. |
