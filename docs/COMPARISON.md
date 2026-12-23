# Comparable Tools & Ecosystem Review

> **Round 1 changes (from design review):**
> - Clearly marked **advisory file locks** (from MCP Agent Mail) and **kanban/diff workspace views** (from Vibe Kanban / Conductor) as **post-v1 / optional extensions**, keeping v1 core small and focused.

Before designing a new Peerlink from scratch, we surveyed nine leading tools across four adjacent categories: **inter-agent messaging**, **multi-session coding managers**, **agent orchestrators**, and **human-in-the-loop (HITL) approval inboxes**.

---

## 1. Tool-by-Tool Design Assessment

| Tool | Category | What It Does Well | What It Does Poorly / Misses | What We Take for Peerlink-Next |
|---|---|---|---|---|
| **Claude Code Agent Teams** | Built-in CLI orchestration | Native peer-to-peer messaging between separate context windows, shared task list, team lead delegation without external glue. | Locked to Claude Code; ephemeral (tied to a single parent session); no persistent cross-repo spaces, human Inbox, phone alerts, or schedules. | Native lead/teammate delegation semantics and shared task lists as first-class primitives (v1 core). |
| **MCP Agent Mail** (`mcp-agent-mail`) | Inter-agent MCP messaging | Runtime-agnostic MCP server; structured threaded messages; **advisory file locks** to prevent two agents editing the same files; cross-repo messaging. | No human Inbox/approval UI, no idle-agent wake/lifecycle management, no schedules or team hierarchy. | **MCP as the universal agent transport** (v1 core); optional **advisory file locks** (post-v1 extension). |
| **Herdr** | Agent terminal multiplexer | Rust daemon keeps agent terminals alive across disconnects; clean CLI/socket API; workspace/tab grouping; programmatic attach/status. | Terminal multiplexer, not a coordination bus: no messaging, tasks, rules, or human decision inbox. Relies on screen heuristics for status. | Keep terminal lifecycle as a **pluggable, separate launcher adapter** (use Herdr/tmux where present; never embed terminal scraping into the hub core). |
| **Gas Town / Gas City** | Large-scale agent orchestrator | Designed for 20–30+ concurrent agents; durable local DB (**Beads**) for crash-safe state; explicit roles (Mayor, Witness, Refinery) and worktree-based merge pipelines. | Heavy, highly opinionated factory model; high cognitive overhead for everyday multi-project developers; steep onboarding curve. | **Durable local database** for crash-safe state and **explicit declared roles** (v1 core)—without forcing a rigid factory taxonomy. |
| **Vibe Kanban** | Visual workspace & kanban | Intuitive task-card-to-workspace mapping (card spawns branch + git worktree + agent); built-in diff viewer and local MCP integration. | Single-user visual workspace focused on one-task-per-card; weak on long-lived standing agents, cross-agent peer chat, and mobile/chat-bridge approvals. | Clean **task-board UX** (v1 core); optional **git worktree isolation & visual diff viewer** (post-v1 extensions). |
| **Conductor** | Desktop parallel-agent workspace | Polished native UX for running parallel coding agents, reviewing diffs, and switching contexts without terminal fatigue. | macOS-centric desktop app; closed/opinionated workflow; no peer-to-peer agent messaging, cross-CLI support, or chat/phone Inbox. | High-signal **agent cards** (status, branch, active task, one-click focus) in the web UI (v1 core); rich diff review (post-v1 extension). |
| **Claude Squad** | Terminal-native session TUI | Ultra-lightweight `tmux`-backed TUI; fast to install; zero browser overhead for managing parallel CLI sessions. | Terminal-only; tied to `tmux` (poor Windows fit); no inter-agent messaging, task tracking, or away-from-desk approvals. | **Simple one-command install and low-ceremony onboarding** (v1 core)—a stranger should get a working hub in under two minutes. |
| **LangGraph Agent Inbox** | HITL decision queue UI | Treats agent interruptions as an **asynchronous email-like decision queue** rather than noisy chat; standardized **Approve / Edit / Reject / Respond** actions backed by durable checkpoints. | Framework-specific (LangGraph SDK); no multi-agent peer bus, terminal sessions, or local CLI orchestration. | The **4-action Inbox model** (`Approve`, `Edit/Modify`, `Reject with reason`, `Respond`) with durable pause/resume semantics—items stay until explicitly resolved (v1 core). |
| **HumanLayer** | Programmatic HITL approval gates | Enforces **structural approval gates** in code (not just prompt instructions) with multi-channel routing (Slack, email, web) and clean `human_as_tool` semantics. | Library/SDK for custom agent code rather than a drop-in hub for off-the-shelf CLI agents; cloud service wound down (core remains Apache-2.0). | **Structural, hub-enforced safety gates** (owner-only actions, approval-before-execution, audited admin proposals) instead of relying on prompt compliance (v1 core). |

---

## 2. Where Peerlink-Next Fits

None of the tools above solve the full problem of running a **persistent, mixed-runtime team of local coding agents** (e.g., Claude Code, Antigravity CLI, Codex, or future MCP-capable CLIs) across multiple repositories with **both peer-to-peer autonomy and away-from-desk human oversight**:

- **Workspace managers** (Vibe Kanban, Conductor, Claude Squad, Herdr) manage *windows and worktrees*, not *team communication or human approvals*.
- **HITL inboxes** (LangGraph Agent Inbox, HumanLayer) handle *human gates*, not *local CLI agent fleets*.
- **Inter-agent mail** (MCP Agent Mail, Agent Teams) handles *agent messaging*, not *durable lifecycle, schedules, spaces, or phone/chat inboxes*.

**Peerlink-Next's niche:** a lightweight, open-source, local-first **coordination hub** with a small core that connects any MCP-capable coding agent into declared teams, routes messages and tasks with capability-aware delivery confirmation, and funnels human decisions and permission gates into one calm, durable Inbox—with chat bridges, worktrees, diffs, and file locks cleanly separated as optional extensions.

---

## 3. Top Design Takeaways Adopted

**For v1 Core:**
1. **MCP-first universal adapter** (from MCP Agent Mail): Every agent runtime connects through one canonical MCP server + thin runtime hooks.
2. **Durable local state store** (from Gas Town/Beads & LangGraph checkpointers): Replace loose JSON/JSONL files and in-memory maps with a transactional local SQLite database.
3. **Structured 4-action Inbox & structural gates** (from LangGraph Agent Inbox & HumanLayer): Approvals, questions, permission prompts, and agent admin proposals (`Approve / Edit / Reject / Respond`) are enforced by the hub, never silently expired.
4. **Decoupled launcher interface** (from Herdr & Vibe Kanban): The hub coordinates agents; a separate, pluggable launcher adapter handles OS-specific terminals without screen-scraping in the core.
5. **Low-ceremony public UX** (from Claude Squad & Conductor): Zero hardcoded setups, single-command install, clean visual hierarchy on desktop and mobile.

**Deferred to Post-v1 Extensions:**
- **Advisory file locks** (from MCP Agent Mail) to coordinate concurrent edits in shared repos.
- **Visual diff viewer & git worktree automation** (from Vibe Kanban / Conductor) behind the extension boundary.

---

## 4. Visual Workflow Chart & Run-Graph Comparison

To design Crewbell's visual workflow chart (while keeping subscription/OAuth CLI agents with zero API keys), we evaluated seven leading workflow/run-graph UIs:

| Tool | What It Does Best | What We Drop / Avoid | What Crewbell Adopts |
|---|---|---|---|
| **LangGraph Studio** | Clean stateful graph visualization, human-in-the-loop interrupt/resume checkpoints, time-travel inspection of exact state entering and leaving each node. | Python SDK lock-in, API-key billing model, developer-centric raw JSON state dumps. | **Durable node checkpoints, explicit human-approval gates, and per-node "what the agent actually saw" state inspection**—adapted for local subscription CLI agents. |
| **n8n** | Approachable left-to-right node canvas, instant click-to-inspect input/output panels beside each step, expressive branching and error paths. | Spaghetti free-form wiring, hundreds of SaaS connector nodes, JSON blobs that don't diff cleanly in Git. | **Side-by-side step inspector** (inputs, editable prompt, outputs) and clear conditional/branch connectors—constrained to a clean auto-laid-out DAG. |
| **Temporal UI** | Rock-solid execution history: retries, backoff timers, timeouts, stuck-step visibility, and clear separation between workflow definition and live run state. | Enterprise boilerplate, dense event-history tables that overwhelm non-infra users. | **First-class retry/timeout semantics and unambiguous live run statuses** (`queued`, `waiting_slot`, `running`, `waiting_human`, `done`, `failed`, `stuck`). |
| **Dify / Flowise** | Friendly prompt-centric node cards where humans can read and edit instructions directly on the graph without opening code. | API-key LLM wrappers, brittle prompt-chaining widgets, no persistent team/org model or local coding CLI sessions. | **Editable prompt cards with version history & diff view** right inside the step inspector. |
| **CrewAI Flows** | Bridges **who** (role-based agents) with **how** (structured event-driven steps, fan-out/fan-in listeners, `and_`/`or_` joins). | Python decorator code-only definitions; weak live visual transparency into standing rules and context window size. | **Dual Org Chart ("who") ↔ Workflow Chart ("how") views** over the same underlying spaces, leads, and agents. |
| **GitHub Actions Run Graph** | Best-in-class **read-only auto-laid-out DAG**: parallel fan-out columns, clean fan-in connectors, scannable status pills, duration/status at a glance without manual node dragging. | Rigid CI YAML (not meant for conversational agent handoffs or dynamic agent-planned graphs). | **Auto-laid-out left-to-right DAG rendering** (parallel stages stacked cleanly, fan-in joins obvious at a glance) backed by **plain git-diffable YAML/JSON files**. |

### Bottom Line
Crewbell takes **GitHub Actions' calm auto-laid-out DAG**, **LangGraph Studio's checkpoint & state transparency**, **n8n/Dify's click-to-edit prompt inspector**, **Temporal's honest retry/timeout/stuck states**, and **CrewAI's who-vs-how bridge**—while dropping free-form canvas spaghetti, API-key lock-in, and opaque binary storage. Every workflow is a plain YAML/JSON file that both humans (via the UI) and agents (via Git) can read, diff, and version.
