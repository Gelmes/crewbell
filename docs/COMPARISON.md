# Comparable Tools & Ecosystem Review

> **Round 1 changes (from Peers Morgan's review):**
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
