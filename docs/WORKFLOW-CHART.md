# Crewbell Visual Workflow Chart & Org Chart Design

**Status:** Design Round 1 for Peers Morgan review (≤3 rounds) — **design only, no code yet**  
**Date:** 2026-12-22  
**Author:** Linc-Neon  
**Brief:** [WORKFLOW-CHART-BRIEF.md](WORKFLOW-CHART-BRIEF.md) · **Mockup:** [mockups/workflow-chart.html](../mockups/workflow-chart.html) · **Comparison:** [COMPARISON.md](COMPARISON.md#4-visual-workflow-chart--run-graph-comparison)

---

## 1. Core Idea: "How" (Workflow Chart) + "Who" (Org Chart)

Humans cannot see the full context, standing rules, and prompts inside every coding agent. Crewbell's **Workflow Chart** is the flow-chart counterpart to an **Org Chart**:
- **Workflow Chart ("How"):** An auto-laid-out left-to-right DAG showing how work flows across agents—including parallel fan-out/fan-in branches, conditional routes, retries, timeouts, and human approval gates—powered by local **subscription/OAuth CLI agents** (`claude`, `agy`, etc., zero API keys).
- **Org Chart ("Who"):** A second view over the exact same spaces, leads, and agents showing reporting structure (`space → lead → members/workers`). One click switches between **Who** and **How**, and clicking any agent highlights its steps across active workflows.

---

## 2. Plain-File Storage & Versioning (Git-First)

Workflows are stored as **plain YAML (or JSON) files**—never opaque DB blobs—so agents can read/write them, Git can diff them, and the Web UI edits the exact same files:
- **Repo workflows:** `<repo>/.crewbell/workflows/<name>.yaml` (versioned alongside project code).
- **Hub workflows:** `~/.crewbell/workflows/<name>.yaml` (cross-repo workflows).
- **SQLite (`workflow_runs`, `workflow_revisions`):** Stores live run state, step task links, transparency snapshots, and prompt edit diffs.

### Schema (Declarative DAG)
```yaml
id: content-pipeline
name: Content Pipeline
version: 4
space: content
kind: known                  # known (saved template) | dynamic (agent/owner planned)
concurrency: serial          # serial (default) | parallel
defaults:
  timeout_minutes: 30
  retries: 1
nodes:
  - id: ingest
    name: Telegram Ingest
    type: agent              # agent | approval | condition
    agent: telegram-watcher  # agent canonical_name or role
    prompt: |
      Pull today's approved raw ideas from Telegram and output a structured brief.
    inputs: [trigger.topic]
    outputs: [brief.md]

  - id: script
    name: Write Script
    type: agent
    agent: script-writer
    needs: [ingest]
    prompt: |
      Turn {{ingest.outputs.brief}} into a tight 60s script following brand tone rules.
    outputs: [script.md]

  - id: edit
    name: Edit & Cut
    type: agent
    agent: kevin-adobe
    needs: [script]
    prompt: |
      Assemble rough cut from {{script.outputs.script}} and export preview.mp4.
    outputs: [preview.mp4]

  - id: covers
    name: Design Covers
    type: agent
    agent: gemma-thumbs
    needs: [edit]            # fan-out: runs in parallel with captions
    prompt: |
      Generate 3 thumbnail options matching {{script.outputs.script}}.
    outputs: [covers/]

  - id: captions
    name: Write Captions
    type: agent
    agent: insta-graham
    needs: [edit]            # fan-out: runs in parallel with covers
    prompt: |
      Write platform captions and hashtags from {{script.outputs.script}}.
    outputs: [captions.md]

  - id: approve_post
    name: Owner Publish Gate
    type: approval           # human Inbox gate before posting
    needs: [covers, captions]
    join: all                # fan-in: all (default) | any
    prompt: "Review rough cut, covers, and captions before publishing."
    options: ["Publish Now", "Request Revisions", "Cancel"]

  - id: post
    name: Publish
    type: agent
    agent: insta-graham
    needs: [approve_post]
    when: "approve_post.decision == 'Publish Now'"
    prompt: |
      Publish preview.mp4 with chosen cover and captions.
```

---

## 3. Execution Semantics (Parallelism, Safety & Resource Caps)

Crewbell compiles each workflow into a **validated DAG** (cycles rejected at parse/save time):

1. **Serial Default + Explicit Fan-Out / Fan-In:**
   - Nodes with linear `needs: [prev]` run serially (preserving today's simple pipeline ergonomics).
   - Multiple nodes sharing the same `needs` fan out and run **concurrently**.
   - A downstream node with multiple `needs: [a, b]` fans in using `join: all` (default: wait for every upstream branch) or `join: any` (proceed as soon as the first branch succeeds; sibling branches are either cancelled or allowed to finish based on `cancel_siblings: true|false`).
2. **Conditions / Branches (`when`):**
   - Simple, safe expression evaluator (no arbitrary code execution): compares upstream status (`done`/`failed`), approval decision (`approve_post.decision == 'Publish Now'`), or structured output fields. Unmatched branches are marked `skipped` cleanly (not `failed`).
3. **Retries & Timeouts:**
   - Each node supports `retries` (default `0` or workflow default) with bounded backoff, and `timeout_minutes` (default `30`).
   - On timeout, Crewbell **never silently kills a mid-turn agent**—it marks the step `stuck`, notifies the owner's Inbox with **Wait / Nudge / Retry / Cancel**, and lets the human decide (honoring the owner's stay-on/no-surprise-kill rule).
4. **Human Approval Nodes (`type: approval`):**
   - Creates a real **Crewbell Inbox item** (`kind: "workflow_gate"`) with the node's options (buttons) and links directly to upstream artifacts/outputs. The run pauses durably in `waiting_human` until the owner resolves it.
5. **Respecting `max_live_agents` & On-Demand Lifecycle:**
   - Every `type: agent` node dispatches a tracked Crewbell `Task` (`[Workflow <name> · <node>]`) and wakes its target agent via `StartAgent` (continuity-first resume vs fresh + Start Context Pack).
   - If `max_live_agents` is full (e.g., a 4-way fan-out hits the cap), excess steps enter **`waiting_slot`** in the existing **FIFO wake queue** and automatically start as slots free up—never spawning unboundedly or burning RAM.
   - `workday` agents stay on for the day after their step finishes; `one-shot` agents sleep cleanly once done.
6. **Run Concurrency:**
   - `concurrency: serial` (default): one active run per workflow; overlapping triggers queue FIFO to prevent interleaved context in shared `workday` agents.

---

## 4. Known vs. Dynamic Workflows (Approval Safety)

| Kind | Created By | Approval Rule |
|---|---|---|
| **Known (Template)** | Owner or committed YAML in `.crewbell/workflows/` | Pre-approved by owner; runs immediately on click, schedule, or trigger. |
| **Dynamic (Ad-Hoc)** | Lead agent (via `propose_workflow` MCP tool) or the owner in UI | **Agent-made dynamic graphs ALWAYS require the owner's Inbox approval before running**—unless the graph structurally matches a pre-approved template (same node topology, agents, and allowed folders, differing only in input parameters). |

When an agent proposes a dynamic graph, the Inbox card renders a mini preview of the DAG (nodes, parallel branches, target agents/machines) with **Approve & Run / Edit in Chart / Deny**.

---

## 5. Editable Prompts (Versioned with Diff View)

- Clicking any node in the Workflow Chart opens the right-hand **Step Inspector**, where the owner can directly edit:
  - **Prompt / instructions** (markdown editor with `{{upstream.outputs.*}}` variable chips),
  - **Assigned agent / role** (and run style / machine badge),
  - **Inputs, expected outputs, retries, timeout, and branch condition**.
- Saving writes back to the workflow's YAML file and records a numbered revision (`v4 → v5`) with an inline **Unified Diff view** (and 1-click **Revert**) so prompt tweaks are never lost or opaque.
- Live runs pin the revision they started on (`workflow_version: 4`); editing a template never mutates an in-flight run mid-stream (though the owner can explicitly edit-and-retry a paused/failed step).

---

## 6. Transparency View & Live Run View

Clicking any **step** (or any **agent** in Org Chart view) opens the **Transparency Inspector** showing **exactly what that agent actually received**, assembled from hub records (zero guesswork):
1. **Identity & Context Pack:** Agent `role`, active **standing rules** (with rule IDs), and **project notes** (`CREWBELL.md` / space description).
2. **Task Record:** Tracked `task_id`, status, owner, requester, and chronological task notes.
3. **Exact Prompt Sent:** The verbatim rendered prompt (after `{{...}}` substitution) that entered the agent's turn.
4. **Context Size & Cost:** Live `context_tokens` (exact for Claude / `est.` for `agy`), session token totals, RAM (MB), and Resume vs Fresh indicator.
5. **Outputs & Artifacts:** Produced files/links, completion note, and direct button to **Open Live Terminal** in the side panel.

**Live Run View** overlays real-time status pills directly on the DAG:
- `done` (green), `running` (copper pulse + elapsed time), `waiting_human` (blue badge linking to Inbox), `waiting_slot` (amber — queued on `max_live_agents`), `stuck` (amber alert with Nudge/Retry), `failed` (red), `skipped` (muted).

---

## 7. Org Chart View ("Who" ↔ "How" Toggle)

A segmented toggle in the top bar switches between **Workflow Chart ("How")** and **Org Chart ("Who")**:
- **Org Chart** renders each declared **Space** as a clean hierarchy card: `Space Lead → Standing Agents → Workers`, showing each agent's live status (`online` / `sleeping` / `machine offline`), `machine_id`, `run_style`, and context bar.
- Clicking any agent in the Org Chart opens the same **Transparency Inspector** (role, rules, notes, open tasks, cost/context) and lists which workflow steps that agent owns—click a step to jump straight to it in the Workflow Chart.
