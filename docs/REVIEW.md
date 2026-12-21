# Peerlink System-Level Review

> **Round 1 changes (from Peers Morgan's review):**
> - Replaced "newest lease wins" with **launch-generation fencing** (per-launch credential + monotonic generation, including on reboot-resume and manual `--resume`) so stale processes can never steal an agent back.
> - Added **per-agent credentials** as an explicit trust boundary (eliminating shared-key impersonation).
> - Added **per-runtime capability declarations** (`wake`, `confirm_in_turn`, `busy`, `prompts`) with explicit degraded modes and **push over polling**.
> - Added **protocol versioning, independent hub upgrades, and side-by-side dev isolation**, plus a **Migration & Coexistence** section for existing v0.9 users.
> - Clarified **small core vs. extensions** boundary, **shared folders as a first-class topology**, **Inbox as the default human channel**, **observability (short IDs + greppable event log)**, and **Phase 2 modularity & stack criteria** (~300–500 LOC norm, ~1,000 LOC guideline with lint/CI warning per latest guidance).

**Purpose:** Evaluate the current `peerlink` system (v0.9.169/170, 427 commits of operational history, and live multi-agent usage) at the **system level** to decide what a clean-slate, public open-source **Peerlink-Next** should keep, redesign, or drop.

**Inputs:** Live codebase inspection, `PEERLINK-SYSTEM-AND-LESSONS.md`, the 427-commit history, and our ecosystem survey in [COMPARISON.md](COMPARISON.md).

---

## 1. What Peerlink Got Right (Keep)

Peerlink proved out a uniquely valuable product model that no single competitor covers ([COMPARISON.md](COMPARISON.md)):

- **The core mental model:** Named peer agents working across repos, tracked tasks with shared records and parent/subtask trees, scoped spaces with leads, short-lived workers that retire when done, and standing user rules broadcast as diffs.
- **One calm human Inbox:** Collecting questions (with option buttons), approvals, human tasks, and terminal permission prompts into one place—reachable via web UI, paired phone apps, and optional chat bridges.
- **Strong owner-only trust boundary (strengthened with per-agent auth):** Agents cannot approve their own spawns, alter trust/security settings, or silently elevate privileges; external MCP clients are sandboxed and framed as untrusted input. *Enhancement:* replace the single shared hub key with **per-agent credentials** so no agent can impersonate another.
- **Token-efficiency discipline:** Waking idle agents only when a reply/action is needed (FYIs ride on the next turn), batching bursts before waking, keeping system prompts stable by injecting roster/rule diffs into conversation turns, and pausing wakes across the fleet during account rate limits.
- **Observability:** Short, memorable IDs for every entity (`m123`, `t60`, `s93`, `r5`) and a single greppable event log make incident triage fast and humane.
- **Local-first, zero-cloud-dependency ethos:** Runs entirely on the user's machine with local auth, optional remote/phone access via user-controlled tunnels, and a scenario test rig that runs real daemon processes against fake agents.
- **MCP as the portable integration seam:** Non-Claude agents joining via an MCP server + thin lifecycle hooks proved far cleaner than tightly coupled IDE/CLI internals.

---

## 2. What Went Wrong at the System Level (Drop / Redesign)

Across 427 commits, the majority of recurring bugs clustered around **seven structural flaws**. Patching individual symptoms kept producing regressions because the underlying abstractions were wrong.

### 2.1 Inferred Identity & Shared Credentials (Largest Source of Bugs)
- **The flaw:** An agent has no stable ID or credential presented on every connection. Instead, the hub *guesses* which agent a session is from heuristics (conversation ID, `succeeds` chain, terminal key, folder name, PID). A single display string doubles as identity, address, and UI label—and every agent shares one hub key, meaning any agent can act as any other.
- **Systemic consequences:**
  - Restarting an agent (especially Antigravity CLI agents) collides with its own still-expiring prior session and permanently accumulates numeric suffixes (`Name-2`, `Name-3`, `Name-4`).
  - Plugin hot-reloads or resumed sessions leave "ghost" copies heartbeating old IDs, hijacking names and swallowing messages/schedules meant for the real session.
  - Opening an empty/forked tab or renaming an agent in a shared folder spawns duplicate agents and stray roster records.
- **Redesign principle:**
  - **Explicit, immutable `agent_id` + per-agent/per-launch credential:** Names are display labels only; folders, terminals, and conversation IDs are metadata, never keys.
  - **Launch-generation fencing (not "newest connection wins"):** Each launch or process mints a monotonically increasing generation (and launch token). Reconnecting after a network blip does *not* let a stale process steal an agent back—older generations are permanently fenced off and refused. Both **resume-after-reboot** and a user's manual **`--resume`** explicitly mint a new generation (via the launcher or a quick hub claim handshake) that supersedes the prior one.
  - **Shared folders as a first-class topology:** Multiple standing agents (e.g., a space lead and a specialist) intentionally share one folder; the hub supports N agents per folder natively.

### 2.2 Transport-Level Acks, Polling, & Unmodeled Runtime Differences
- **The flaw:** "Delivered" currently means "handed to a plugin/adapter over HTTP", not "entered the model's context". Delivery state is keyed to ephemeral `session_id`s and tracked partly in memory, while every agent polls every few seconds.
- **Systemic consequences:**
  - If a single ack fails (e.g., during an `agy` startup session-ID transition), the client ignores subsequent redeliveries as "already seen" while the hub retries 10 times and permanently drops a message the agent already acted on.
  - Claude sessions whose prompt submission fails enter a one-way "stuck" state requiring manual human typing, with overlapping client heuristics racing against reloads and user prompts.
  - Different CLIs have different hook surfaces (e.g., `agy` has no `UserPromptSubmit`-style hook), so assuming uniform confirmation semantics breaks silently.
- **Redesign principle:**
  - Key deliveries to durable **`agent_id`** with **idempotent acks** (clients always re-ack already-seen IDs).
  - Model **per-runtime capabilities** explicitly (`wake`, `confirm_in_turn`, `busy_state`, `structured_prompts`) with a clear **degraded mode** (confirm from inside the turn when the runtime supports it; fall back to turn-start / transport confirmation with honest status when it does not).
  - Prefer **push / persistent streams** (SSE or WebSocket) over constant polling, with bounded automatic recovery for stuck turns.

### 2.3 Hub Owning Terminals & Screen-Scraping Prompts
- **The flaw:** The core daemon directly manages three launcher backends (`herdr`, `tmux`, macOS Terminal), syncs terminal tabs/labels, and detects/answers permission prompts by scraping terminal text with regexes and simulating keystrokes.
- **Systemic consequences:** High fragility across OSes (especially Windows quoting, missing `tmux`, ConPTY), dozens of sync/label regressions, and brittle prompt parsing whenever a CLI changes its TUI layout.
- **Redesign principle:** Separate **coordination** (the hub) from **runtime/terminal launching** (a pluggable adapter). Use structured runtime hooks/APIs for prompts and wakes wherever available; treat terminal typing/scraping strictly as an isolated, optional fallback.

### 2.4 Inferred Team Topology Instead of Declared Spaces
- **The flaw:** Spaces, leads, and folder ownership are pieced together dynamically from `.peerlink` files, folder overrides, spawn parameters, and "lone lead" auto-election.
- **Systemic consequences:** Workers accidentally inheriting lead roles, nested spaces losing parents on restart, and confusing precedence when multiple agents share one folder.
- **Redesign principle:** Support **declared team/space definitions** (declarative config per space listing members, roles, and lead) alongside lightweight `.peerlink` defaults—no implicit lead guessing.

### 2.5 Uncoordinated File State Inside a 13.6k-Line Monolith
- **The flaw:** Nearly half the codebase lives in one 13,575-line Python file with module-level globals, one coarse lock, embedded web UI strings, and 12+ separate JSON/JSONL files written independently—plus critical state (`agy` launches, in-flight deliveries, session chains) kept only in memory.
- **Systemic consequences:** Cross-file crash inconsistencies, lock contention during subprocess/network I/O, slow iteration, and high blast radius for every change.
- **Redesign principle:** Small, focused modules with clear boundaries backed by a **single transactional local database (SQLite in WAL mode)** so all state—including launches, generations, and delivery leases—is atomic and crash-safe.

### 2.6 Unsafe Inbox Defaults, Missed Terminal Prompts, & Name-Bound Schedules
- **The flaw:** Users routinely miss prompts buried in background terminals (requiring standing rules just to steer agents to the Inbox). Meanwhile, user questions default to a 30-minute auto-default (10-minute minimum), agents can silently close unanswered user Inbox items via `close_thread`, and schedules target mutable agent names while piling up one-off copies instead of using recurrence.
- **Systemic consequences:** Human decisions silently vanish before the user sees them; scheduled runs route to stale/wrong sessions or collide with post-reboot resumes.
- **Redesign principle:**
  - Make the **Inbox the default channel to the user** out of the box, so agents don't need standing rules to reach a human.
  - Enforce **Inbox safety structurally** in the hub (minimum 1-day default wait; closing an unanswered user item requires an explicit reason and sends a one-line notice).
  - Bind **recurring schedules to immutable `agent_id`s** with clear missed-run policies.

### 2.7 Upgrade Races, Version Skew, & Cross-Platform Drag
- **The flaw:** Versions live in five places, running agents aggressively kill and replace the daemon (causing upgrade races and breaking the bus under the agents developing it), and Windows was treated as a secondary target despite being a primary runtime OS.
- **Redesign principle:**
  - **Versioned protocol with a compatibility window:** Hub and adapters negotiate a protocol version; minor drift never breaks running agents.
  - **Independent hub upgrades & side-by-side dev:** Agents never replace the hub. Developers (and agents) can run a dev/test hub cleanly beside a live hub (isolated home, port, and env) without interference.
  - **Admin proposals:** Agents can propose owner-only changes (deleting a stray agent, changing a setting) into the Inbox for one-tap human approval.
  - **First-class Windows + macOS + Linux CI** from day one.

---

## 3. Keep vs. Drop & Core vs. Extensions

A key lesson from 427 commits is **scope creep**: four chat bridges, Jira linking, terminal UI mods, paired phone-app extras, and git worktrees all grew inside one core file. In Peerlink-Next, **the core stays small**, and everything else plugs in behind a stable extension/event boundary.

| Area | v1 Core (Small & Solid) | Drop / Replace | Optional Extension (Post-v1 / Plugin) |
|---|---|---|---|
| **Coordination** | Agents, Spaces, Declared Leads, Links, Tasks, Rules, Workers | Inferred lone-leads, folder-equals-agent | Advisory file locks (from MCP Agent Mail) |
| **Identity** | Hub-issued `agent_id`, per-agent credentials, generation fencing, shared folders | Heuristic `agent_for()`, permanent `-2/-3` suffixes, shared hub key | — |
| **Delivery** | Agent-keyed durable delivery, push streams, capability matrix, idempotent acks, stuck recovery | Session-keyed in-memory `handed`, silent redelivery drops, constant polling | — |
| **Inbox & Approvals** | Default human Inbox, 4-action decisions (`Approve/Edit/Reject/Respond`), structural `>=1d` defaults, admin proposals | 30m auto-defaults, silent user-item `close_thread` | Chat bridges (Discord, Telegram, Slack, Teams), Web Push |
| **Schedules** | Recurring cron + gates bound to `agent_id`, missed-run policy | Name-bound one-off schedule piles | — |
| **Runtime / Terminals** | Universal MCP server + thin per-runtime hooks, pluggable launcher interface | Core daemon owning 3 launchers + screen-scraping | `herdr` tab sync/mods, git worktree isolation, live PTY bridge |
| **UI & Observability** | Clean web UI (desktop + mobile), short IDs, greppable event log | JS embedded in Python strings | Issue-tracker links (Jira/Linear), kanban diff viewer |

---

## 4. Migration & Coexistence (For Existing v0.9 Users)

While Peerlink-Next is a **fresh, clean-slate design** (backward-compatible v0.9 `/api/*` routes are optional, not a design constraint), existing users need a safe, low-risk path off v0.9:

- **Side-by-side coexistence:** Peerlink-Next uses its own default port, data directory, and env prefix so it can run beside a live v0.9 daemon during testing and gradual agent cutover—zero interference with live agents.
- **One-way non-destructive importer:** A CLI command imports existing v0.9 state (tasks, standing rules, schedules, roles, spaces, and roster—preserving ID counters so IDs don't collide) into the new database without modifying `~/.peerlink/`.
- **Staged cutover & instant rollback:** Users can validate the imported state and move spaces or agents over incrementally; v0.9 data stays intact until cutover is complete.

---

## 5. Architectural Requirements for Phase 2

Phase 2 (`SYSTEM-DESIGN.md` and `UI-DESIGN.md`) must explicitly satisfy:

1. **Modularity & Code Standards:**
   - Small, focused modules with clear boundaries and per-module unit tests plus real-process scenario tests.
   - **File size:** ~300–500 lines as the normal target; **~1,000 lines as a guideline** (not a strict hard cap—going somewhat over is fine when justified and noted in the file or PR), enforced as a **warning** (not a build failure) in lint/CI.
2. **Stack Selection Criteria** (comparing Python, TypeScript/Node, Go, and Rust in `SYSTEM-DESIGN.md`):
   - **Windows as a first-class OS** alongside macOS and Linux.
   - **One-command install** and single-binary (or near-zero-setup) distribution for strangers.
   - **Long-running daemon reliability** (concurrency, SQLite, push streams, low memory).
   - **Mature MCP SDK** and clean integration with Claude Code plugins, Antigravity CLI (`agy`), and future runtimes.
   - **Web UI ergonomics** and **ease of contribution** for a public open-source repo.
   - **Scenario-test ergonomics** (spawning real hub processes with fake agents in CI).

---

## 6. Open-Source Readiness & Licensing

Peerlink-Next will be published as a **public open-source project on GitHub**:

- **Upstream license & reuse limits:** The existing fork descends from `dfunq/peerlink`, which is under the **MIT License** (`Copyright (c) 2026 dfunq`). A clean-room redesign carries no copyleft obligations; if any UI assets, docs, or code snippets are adapted from upstream, MIT allows reuse with attribution preserved in `THIRD_PARTY_LICENSES.md` / `NOTICE`.
- **Chosen license (Settled):** **Apache-2.0** (adds an explicit patent grant and contributor protection for teams/companies, and is fully compatible with MIT dependencies/inspiration).
- **Chosen name (Settled):** **`Crewbell`** (distinct from `dfunq/peerlink` on GitHub and developer registries; `crewbell.dev` for web docs).
- **Public-by-default hygiene:** Zero personal names, machine hostnames, local paths, or private projects anywhere in code, tests, docs, or mockups; zero-config first run; every external integration opt-in.
