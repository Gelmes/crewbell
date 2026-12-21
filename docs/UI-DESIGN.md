# Peerlink-Next UI & Experience Design

> **Round 1 changes (from Peers Morgan's review):**
> - Added **paired-phone owner step-up** via WebAuthn passkey / Face ID / Touch ID so owners can approve sensitive setting changes while away from home (not only on the host screen).
> - Added a **Notification & Escalation Policy** (quiet hours, re-ping / escalate unanswered items after N hours, and scheduled digest) so important items aren't missed.
> - Added a **"Where Things Stand" per-space Digest** view beside the Inbox (open tasks, blockers, waiting items, recent wins) so users get instant status without pinging a lead.
> - Replaced personal rule references with generic **Inbox-Safety Policy** wording.

> **Round 2 changes (from the owner's review):**
> - Created an original brand identity (**Crewbell** — Warm Alabaster `#f9f9f8`, Warm Charcoal `#111110`, high-contrast monochrome actions, and Signal Copper `#c84b24` / `#ea673b`), completely distinct from Peerlink's emerald theme and dark-IDE palettes.
> - Added original SVG logo ([logo.svg](../mockups/logo.svg)), full brand/palette sheet ([palette.html](../mockups/palette.html)), and rebuilt both interactive mockups in the new identity.
> - Added **Start at Login + System Tray / Menu Bar** indicator and **idempotent Open-UI** behavior (`open` reuses the running web session, starting the hub only if stopped).
> - Included **new name recommendations** (checked against GitHub & npm for clashes).

**Status:** Phase 2 Draft (Round 3) — web UI, Inbox-first workflow, per-space Digest, mobile/phone experience, approvals, and brand identity.  
**Visual Assets & Interactive Mockups (open in any browser, zero real names or paths):**
- Original Logo (SVG): [logo.svg](../mockups/logo.svg)
- Brand & Palette Sheet: [palette.html](../mockups/palette.html)
- Desktop Web UI (Inbox + Digest + Agents + Tasks): [desktop-inbox.html](../mockups/desktop-inbox.html)
- Mobile / Phone Inbox, Passkey Step-Up & Escalations: [mobile-inbox.html](../mockups/mobile-inbox.html)

---

## 1. Core UX Philosophy: Calm Inbox First

When running 5–20 coding agents in parallel, the user's real bottleneck is **attention**, not raw terminal logs. Peerlink-Next makes the **Inbox the main screen**—an email-like decision queue where everything waiting on a human lands in one calm, prioritized stream, paired with a **"Where Things Stand" Digest** so you always know how every space is progressing without asking a lead.

### Key UX Principles
1. **Inbox is Home:** Opening Peerlink lands directly on **Inbox** with a clear badge count of items genuinely waiting on you.
2. **Separate Blockers from FYIs:** Urgent items (*Permissions*, *Questions*, *Approvals*, *Admin Proposals*, *Human Tasks*) sit at the top. Informational FYIs sit in a distinct, collapsible section below with one-click Dismiss.
3. **Consistent Visual Grammar, Action-Specific Buttons:** Every card shares one clean layout, with clear action-specific buttons (`Allow Once` / `Deny`, `Done` / `Couldn't Do It`, option buttons + custom reply, `Apply Change` / `Decline`) and Undo where reversible.
4. **Honest Agent Status:** Every agent card shows live state (`Working`, `Idle`, `Waiting on You`, `Stuck`), runtime (`Claude` / `agy` / `MCP`), and an explicit indicator if its runtime is in degraded delivery mode.
5. **No Surprise Disappearances (Inbox-Safety Policy):** Questions with a fallback default display a clear countdown badge (configurable minimum delay, defaulting to **24h / 1d**). Unanswered items **escalate** rather than quietly vanishing.
6. **Zero Real Data & Accessible Defaults:** High-contrast dark and light themes, keyboard shortcuts (`j`/`k` navigate, `a` approve, `r` reply), and responsive desktop + mobile layouts.
7. **Minimal, Meaningful Settings:** No wall of toggles nobody touches. Setup exposes only ~8 things users actually change: **Spaces & Leads**, **Standing Rules**, **Approvals & Trust** (auto-approve per space, worker cap, night guard—safe defaults, never hidden in auto-tuning), **Quiet Hours & Escalation**, **Inbox Default Delay** (default `24h`), **Paired Devices**, **Optional Extensions**, and **Theme**. Internal timings (batching, retry backoff, log rotation, context thresholds) are auto-tuned by the hub—not surfaced in the UI.

---

## 2. Information Architecture (6 Views)

| Nav Item | Purpose | Primary Actions |
|---|---|---|
| **Inbox** *(Default / Home)* | Everything waiting on the human, ordered by urgency & wait time | Approve/Deny permissions, answer questions, approve spawns/rules/admin proposals, complete human tasks, dismiss FYIs |
| **Digest ("Where Things Stand")** | Per-space at-a-glance status summary beside the Inbox | Review open tasks, active blockers, waiting items, and recent completed wins per space—without pinging a lead |
| **Agents** | Live fleet grouped by declared Space (List + Org Chart toggle) | Inspect status/branch/task/context %, claim unclaimed manual sessions, focus terminal, nudge stuck agent, start/retire |
| **Tasks** | Tracked work board (Open · In Progress · Blocked · Done) + List on mobile | Create task, inspect parent/subtask tree, add shared notes that broadcast to subtasks, reassign/cancel |
| **Messages** | Clean conversation threads between peers and human | Filter by space/agent, click short IDs (`m123`, `t60`, `r5`) to jump straight to context, send direct message |
| **Setup** | Spaces & Leads, Standing Rules, Recurring Schedules, Notification Policy, Paired Devices, Optional Extensions | Edit declared spaces, configure quiet hours & escalation timers, pair phone via QR, enable/disable chat bridges |

---

## 3. Inbox Card Types, Escalation & Notification Policy

### Card Types
1. **Permission Prompt (Amber — Highest urgency):** Shows the exact structured tool call and arguments (`run_command: git push ...`), synced across desktop, phone, and terminal (first answer wins).
2. **Agent Question (Blue):** Shows the question, linked task chip (`t60`), tappable option buttons, inline custom reply, and fallback default countdown (`≥ 1d` by default).
3. **Spawn / Schedule / Rule Approval (Emerald):** States exactly what approving will run (folder, runtime, model, role, cron cadence, missed-run policy) with `Approve`, `Edit`, and `Deny`.
4. **Admin Proposal (Purple):** Structured agent requests for owner-only changes (e.g. cleaning up retired workers, raising attachment limits). One tap to `Apply Change` or `Decline`—requiring step-up confirmation only for high-risk settings.
5. **Human Task (Teal):** Work only a human can do, with `Done` (optional note) or `Couldn't Do It`.
6. **FYI / Update (Muted gray — Separate section below):** Completion notices and audited close notices (`Dropped m118: <reason>`). One-click `Dismiss` or `Dismiss All`.

### Notification & Escalation Policy (Configurable in Setup)
Because busy users miss single notifications, Inbox items follow an explicit, calm escalation schedule:
- **Quiet Hours:** Configurable window (e.g., 22:00–08:00) where non-critical pushes hold silently until morning.
- **Unanswered Escalation:**
  - *Immediate:* Permission prompts and high-priority questions push once to paired phone / enabled chat bridge.
  - *Re-ping (default 2h):* Unanswered blockers send one gentle reminder badge/push.
  - *Escalation (default 6h):* Highlighted at the top of Inbox with an `Escalated` pill and optional secondary channel ping.
- **Scheduled Digest:** Optional morning/evening summary of **Where Things Stand** across all spaces (open items, blockers, and completed work).

---

## 4. Phone & Remote Experience (Including Away-From-Home Owner Step-Up)

- **Mobile-first Inbox:** Full-width stacked cards with thumb-friendly 44px+ buttons, sticky bottom tabs (`Inbox`, `Digest`, `Agents`, `Tasks`), and live SSE status banner.
- **Owner Step-Up on Paired Phone (Passkey / Biometrics):**
  - High-risk owner actions (changing security/limit settings, approving sensitive admin proposals, rotating keys) previously required clicking an on-screen dialog on the host PC—blocking owners when away from home.
  - In Peerlink-Next, a paired phone with `Owner` scope can complete step-up confirmation using a **WebAuthn passkey / Face ID / Touch ID** bound at pairing time, preserving the same-OS-user trust boundary while remaining fully usable from anywhere.
- **Scoped Device Pairing:** Setup → **Pair Phone** generates a one-time QR code with explicit scopes (`Read`, `Converse`, `Manage`, `Drive`, `Owner + Passkey`).

---

## 5. Brand Identity & Name (Settled: Crewbell)

### Chosen Name (Verified Across Developer Registries)
- **Settled Name: `Crewbell`** — evokes a *crew* of coding agents + the calm *bell/inbox* that rings only when they need a human. Zero clashes across GitHub, npm, PyPI, crates.io, pkg.go.dev, Homebrew, or winget (use `crewbell.dev` for web docs, as `crewbell.com` is an unrelated trade-contractor SaaS).
- *(Alternates considered: `Musterbell`, `Quaybell`.)*

### Visual Identity (Architectural, Public-Ready, WCAG AA ≥ 4.5:1)
Designed to feel like a calm flagship consumer/pro tool rather than an IDE or dark-mode code editor (zero Obsidian purple, zero VS Code blue-slate, zero Peerlink emerald):
- **Light Mode (Crisp Alabaster — default preview):** Warm Alabaster canvas (`#f9f9f8`), Pure White cards (`#ffffff`) with hairline stone borders (`#e5e4df`), Warm Carbon primary buttons/text (`#141413`), and **Signal Copper (`#c84b24`, 5.1:1 on white)** for attention badges and alerts.
- **Dark Mode (Refined Warm Charcoal):** Warm Charcoal canvas (`#111110`), Elevated Carbon cards (`#191918`) with subtle `#2c2c29` borders, Crisp Chalk primary buttons/text (`#f5f5f3`), and **Signal Copper (`#ea673b` / `#ff8a63`)** accents.
- **Logo ([mockups/logo.svg](../mockups/logo.svg)):** Architectural Warm Carbon tile with an ivory bell dome, three crew nodes, and a Warm Copper clapper dot—crisp at 18px in the optional tray/menu bar as well as at hero size.
- **Palette Sheet ([mockups/palette.html](../mockups/palette.html)):** Light & dark lockups, tray previews, full neutral & semantic swatches, and button contrast specimens.

---

## 6. Mockups Included

Open any file directly in a modern browser (no build step, no external dependencies, zero real names or paths):

1. **[mockups/logo.svg](../mockups/logo.svg)** & **[mockups/palette.html](../mockups/palette.html)** — Original Crewbell SVG mark, dark/light lockups, tray preview, and full color system.
2. **[mockups/desktop-inbox.html](../mockups/desktop-inbox.html)** — Desktop shell in the new Crewbell identity with Always-On / Tray status, **Inbox** (home), **Where Things Stand** (Digest), **Agents & Spaces** (with Unclaimed manual session banner), and **Tasks**.
3. **[mockups/mobile-inbox.html](../mockups/mobile-inbox.html)** — Phone viewport in the new Crewbell identity with thumb-friendly approval cards, **Owner Passkey / Biometric Step-Up** modal, escalation badges, and bottom tab bar.
