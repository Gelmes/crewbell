# Workflow chart brief (from Ken Johnson, the owner 12-22): a design + review pass of its own, no code yet

the owner liked pipelines. He wants them to grow into a **visual workflow chart**, the flow-chart counterpart to an org chart. His reason: he's human and can't see the full context and rules every agent has, so a visual flow gives transparency and control. He's fine with going "the LangChain/LangGraph route" here, while keeping subscription/OAuth CLI agents (no API keys).

## Requirements
- **Parallel work:** fan-out and fan-in (run steps at once, wait for all or any), not only serial. Plus conditions/branches, retries, human approval steps, and timeouts. Keep serial as the default where order matters. Respect max_live_agents (queue when full).
- **Kinds of workflow:**
  - *Known* workflows: saved and versioned templates, e.g. the content pipeline: Telegram ingest → script → edit → covers ∥ captions → post.
  - *Dynamic* workflows: created on the fly by agents (a lead plans a graph) or by the owner. An agent-made graph needs the owner's approval before it runs, unless it fits a pre-approved template.
- **Editable prompts:** each step shows and can edit its prompt or instructions, its inputs and outputs, and which agent or role runs it. Edits are versioned, with a diff view.
- **Transparency view:** click any step or agent to see what it actually got:
  - role, standing rules and project notes;
  - the task record;
  - the exact prompt;
  - context size and cost;
  - its outputs.
  Live run view: what's running, waiting, done or failed, and where it's stuck.
- **Org chart link:** a second view of the same data: who reports to whom, by space, lead and worker. Switch between "who" (org chart) and "how" (workflow chart).
- **Storage:** workflows as plain files (YAML/JSON) in the repo or hub, so agents can read and write them and git can diff them. The UI edits the same files.

## Process
1. Short research (½–1 page in COMPARISON.md): LangGraph Studio, n8n, Temporal UI, Dify, Flowise, CrewAI Flows, and how GitHub Actions draws a run graph. Take the best, drop the worst.
2. Write docs/WORKFLOW-CHART.md (model, execution semantics for parallelism, safety, UI) plus a mockup in mockups/ (workflow-chart.html) in the Crewbell brand.
3. Review it with Peers Morgan, ≤3 rounds, at design level.
4. Then STOP: the owner reviews the design and mockup before anything is built.

Finish the multi-machine design first, if it's in progress.

## the owner's review (12-22, m1657): APPROVED, build it, plus one addition
"I like the first design... the rest of it looked fine." Addition (general agent management, and used by workflows too): **set the model** (and reasoning effort):
- **Per agent:** default runtime + model + effort, editable in the Agents page and on the agent card. It applies at the next start or resume, with a note if a restart is needed.
- **Per workflow step:** an optional model/effort override (e.g. a cheap model for bulk steps, a strong one for synthesis).
- **Runtime-aware lists:**
  - Claude Code: current Claude models;
  - agy: gemini-4-neon/carbon/hydrogen, gemini-helium, with low/medium/high/xhigh effort.
  Don't hard-code the lists: read them from config so they stay current.
- Show model and effort in the cost view, so cost per model is visible.
