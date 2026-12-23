# Crewbell Visual Workflow Chart & Org Chart Design

**Status:** Approved by Peers Morgan (Round 2, with 2 security notes applied below) — **STOPPED for the owner's review of design & mockup before any code is written**  
**Date:** 2026-12-22  
**Author:** Linc-Neon  
**Brief:** [WORKFLOW-CHART-BRIEF.md](WORKFLOW-CHART-BRIEF.md) · **Mockup:** [mockups/workflow-chart.html](../mockups/workflow-chart.html) · **Comparison:** [COMPARISON.md](COMPARISON.md#4-visual-workflow-chart--run-graph-comparison)

---

## 1. Core Idea: "How" (Workflow Chart) + "Who" (Org Chart)

Humans cannot see the full context, standing rules, and prompts inside every coding agent. Crewbell's **Workflow Chart** is the flow-chart counterpart to an **Org Chart**:
- **Workflow Chart ("How"):** An auto-laid-out left-to-right DAG showing how work flows across agents—including parallel fan-out/fan-in branches, conditional routes, retries, timeouts, and human approval gates—powered by local **subscription/OAuth CLI agents** (`claude`, `agy`, etc., zero API keys).
- **Org Chart ("Who"):** A second view over the exact same spaces, leads, and agents showing reporting structure (`space → lead → members/workers`). One click switches between **Who** and **How**, and clicking any agent highlights its steps across active workflows.

---

## 2. Plain-File Storage, Single Source of Truth & One Engine

- **Single source of truth:** Workflows live as **plain YAML (or JSON) files**—never opaque DB blobs—so agents can read/write them, Git can diff them, and the Web UI edits the exact same files:
  - Repo workflows: `<repo>/.crewbell/workflows/<name>.yaml`
  - Hub workflows: `~/.crewbell/workflows/<name>.yaml`
- **SQLite metadata (`workflow_revisions`, `workflow_runs`):** The YAML file is the truth; SQLite `workflow_revisions` stores `(workflow_id, version, content_sha256, approved_by, approved_at, snapshot_yaml)` strictly for hash-verified pre-approval and unified diffs.
- **One engine (migrating `pipelines` → linear workflows):** The linear `pipelines` engine from commit `050f85f` is unified into this single Workflow engine—each legacy linear pipeline is simply a DAG where step `i` has `needs: [step_{i-1}]`. On upgrade, existing `pipelines` rows are exported/migrated to linear workflow definitions and the duplicate pipeline runner is removed.

### Schema (Declarative DAG)
```yaml
id: content-pipeline
name: Content Pipeline
version: 4
space: content
kind: known                  # known (saved template) | dynamic (agent/owner planned)
run_concurrency: serial      # serial (default: 1 active run) | parallel
inputs:
  topic: { type: string, required: false }
defaults:
  timeout_minutes: 30
  retries: 1
nodes:
  - id: ingest
    name: Telegram Ingest
    type: agent              # agent | approval | condition
    agent: telegram-watcher  # canonical_name or agent_id (or use role: <role>)
    prompt: |
      Pull today's approved raw ideas from Telegram and return structured brief output.
    outputs:
      brief: { type: file }

  - id: script
    name: Write Script
    type: agent
    role: script-writer      # resolves to unique standing agent with role in space
    needs: [ingest]
    prompt: |
      Turn {{ingest.outputs.brief}} into a tight 60s script following brand tone rules.
    outputs:
      script: { type: file }

  - id: edit
    name: Edit & Cut
    type: agent
    agent: kevin-adobe
    needs: [script]
    prompt: |
      Assemble rough cut from {{script.outputs.script}} and export preview.mp4.
    outputs:
      preview: { type: file }

  - id: covers
    name: Design Covers
    type: agent
    agent: gemma-thumbs
    needs: [edit]            # fan-out: runs in parallel with captions
    prompt: |
      Generate 3 thumbnail options matching {{script.outputs.script}}.
    outputs:
      covers_dir: { type: file }

  - id: captions
    name: Write Captions
    type: agent
    agent: insta-graham
    needs: [edit]            # fan-out: runs in parallel with covers
    prompt: |
      Write platform captions and hashtags from {{script.outputs.script}}.
    outputs:
      captions: { type: string }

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
    side_effects: true       # NO automatic retries; manual retry requires owner step-up
    prompt: |
      Publish {{edit.outputs.preview}} with chosen cover and {{captions.outputs.captions}}.
```

---

## 3. Structured Data Between Steps & Agent/Role Resolution

### Step Outputs (`update_task(..., outputs={...})`)
Steps run in different folders and potentially on different machines, so outputs are passed explicitly as structured data when completing a step's task:
- **Inline values** (`string`, `number`, `bool`, small JSON `< 32 KB`): stored directly in SQLite and interpolated into downstream `{{node.outputs.key}}`. **Prompt-injection boundary:** because upstream outputs are agent-written text, Crewbell always renders them as **fenced untrusted data** (e.g., `Output of step <id>:` inside a fenced code/quote block), never as instructions from the owner.
- **File references** (`{ "machine_id": "local", "path": "/abs/path/to/preview.mp4" }`): stored as typed references; the hub **does not copy large files in v1**.
- **Cross-machine save-time validation:** When saving or validating a workflow, if a downstream node on `machine_B` references `{{upstream.outputs.file_key}}` produced by an agent on `machine_A`, Crewbell flags a clear warning/error at save time so broken cross-machine file links are caught before running.

### Resolving `agent:` vs `role:`
- `agent: <name-or-id>`: binds directly to that standing agent in the workflow's space.
- `role: <role>`: resolves at validation/dispatch time to the **unique standing agent** declaring that `role` in the workflow's `space`. If 0 or >1 standing agents match, validation fails loudly unless the node explicitly sets `spawn_one_shot: true` referencing a pre-approved role template (which still obeys `max_live_agents` and node folder rules).

---

## 4. Execution Semantics (Parallelism, Side Effects & Caps)

Crewbell compiles each workflow into a validated DAG (cycles rejected on save):

1. **Serial Default + Parallel Fan-Out / Fan-In:**
   - Linear `needs: [prev]` steps run serially.
   - Nodes sharing the same `needs` fan out concurrently; downstream nodes with multiple `needs` fan in via `join: all` (default) or `join: any`.
   - **`join: any` with `cancel_siblings: true` never kills a running turn:** consistent with the owner's never-kill rule, Crewbell marks sibling tasks `cancelled` and sends each sibling agent a Crewbell message (*"Sibling branch won; stop work on tN"*), letting it finish cleanly.
2. **Conditions (`when`):** Safe expression evaluator (no arbitrary code) comparing upstream status, approval decisions, or inline output fields. Unmatched branches are marked `skipped`.
3. **Side-Effect Safety (`side_effects: true`) & Retries:**
   - Pure/idempotent steps may use `retries` (bounded backoff).
   - Steps marked **`side_effects: true`** (e.g., `Publish`, deployments, external sends) **never auto-retry** (overriding `defaults.retries`), and any manual retry requires owner **step-up approval**.
4. **Non-Destructive Timeouts:** On `timeout_minutes` expiry, Crewbell **never kills a mid-turn agent**—it marks the step `stuck` and posts an Inbox item (**Wait / Nudge / Retry / Cancel**).
5. **Human Approval Nodes (`type: approval`):** Pauses durably in `waiting_human` and creates a Crewbell Inbox item (`kind: "workflow_gate"`) with buttons and upstream output links.
6. **`max_live_agents` & `run_concurrency`:**
   - Every agent node wakes its target via `StartAgent` (continuity-first resume vs fresh + Context Pack). Excess parallel branches beyond `max_live_agents` enter **`waiting_slot`** in the FIFO wake queue and start automatically as slots free.
   - `run_concurrency: serial` (default) allows one active run per workflow; overlapping triggers queue FIFO to avoid interleaved context in shared `workday` agents.

---

## 5. Known vs. Dynamic Workflows (Tamper-Proof Approval)

Because agents can edit files in a repo, file location alone cannot grant pre-approval:
- **Hash-bound pre-approval (`content_sha256` + `approved_by`):** A Known workflow is pre-approved **only for the exact `content_sha256` last saved/approved by the owner**. If an agent (or external git pull) modifies a workflow YAML file, the hash mismatch automatically marks it as a **pending revision** requiring owner Inbox approval (showing the unified diff) before it can run.
- **Dynamic workflows (`propose_workflow`):** Agent-proposed dynamic graphs **always require the owner's Inbox approval** (with a mini DAG preview: nodes, branches, target agents/machines, `side_effects` flags) unless the graph matches a pre-approved template with **identical topology, agents, allowed folders, prompts, AND conditions**—differing **only** in declared `inputs` parameter values.

---

## 6. Editable Prompts & Honest Transparency Inspector

- **Editable Prompts (Owner Capability Gate):** Clicking any node opens the right-hand inspector to edit the prompt, agent/role, inputs/outputs, retries, timeout, `side_effects`, and `when` condition. Editing prompts or workflow definitions in the UI requires the **`workflows:edit` capability** (`full owner` by default), so a paired phone at `answer and approve` cannot modify a pre-approved template. Saving writes directly to the YAML file, records a `workflow_revisions` snapshot (`content_sha256`, `approved_by: "owner"`), and displays an inline **Unified Diff** with 1-click **Revert**. Active runs stay pinned to their starting revision.
- **Honest Transparency View (2 Explicit Sections):**
  1. **`Sent by Crewbell` (exact, hub-verified):** Start Context Pack (role, active standing rules with IDs, space/project notes), tracked `task_id` record + notes, verbatim rendered prompt sent to the agent, `context_tokens` (exact for Claude / `est.` for `agy`) + RAM (MB) + Resume/Fresh mode, and structured `outputs`.
  2. **`Also loaded (outside Crewbell)` (honest disclosure):** Lists known workspace/runtime context Crewbell does not control—e.g. `<cwd>/CLAUDE.md` or `<cwd>/AGENTS.md` path, runtime memory directory, enabled skills/plugins, and earlier turns in a resumed conversation—so the owner always knows both what Crewbell sent and what else is in the agent's head.
- **Org Chart ("Who" ↔ "How") Toggle:** One-click switch between the DAG ("How") and Space Lead → Members hierarchy ("Who"), sharing the same inspector and highlighting which workflow steps each agent owns.
