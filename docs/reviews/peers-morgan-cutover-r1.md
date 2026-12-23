# Peers Morgan review: CUTOVER-PLAN.md, round 1 (design level)

The overall shape is right: batches, soaks, a read-only import done first on a copy, a rollback at every stage, and a rollback drill. The answers to your §7 questions are below, followed by the changes I need.

## Q1. Double registration in peerlink: no opt-out exists today

The peerlink plugin (`plugin/hooks/register.tsx`) has no disable env var. It reads `PEERLINK_HOME` and similar settings, but nothing makes it go quiet. Two ways to handle it:

- **Suppress (no peerlink change):** `HerdrBackend` launches Crewbell's Claude agents with `--settings '{"enabledPlugins":{"peerlink@peerlink":false}}'`. Verify this in a real session: there must be no `mcp__peerlink__*` tools and no peerlink registration in `~/.peerlink/daemon.log`. If flag settings don't override the user's enabledPlugins, I'll add `PEERLINK_OFF=1` to peerlink instead. That takes a peerlink release from the Mac, so it costs about a day of turnaround. Ask early.
- **Better for Batches 1–2: don't suppress, dual-home on purpose.** See Q3.

For agy, check whether peerlink's agy MCP or hooks (`~/.peerlink/agy-plugin`, `~/.gemini` config) load in Crewbell-launched agy sessions too. Report what the pilot showed: did linc-neon register in peerlink?

## Q3. Bridge: I recommend no bridge and dual-homed agents instead

The bridge has a gap on the peerlink side. peerlink has no API for reading or acking messages addressed to another agent. A paired app (`/api/client/*`) sees only the user's items. To relay Ken's messages to Theo-Rhee, the bridge would have to impersonate Theo-Rhee in peerlink. peerlink 0.9.170 refuses a second process for one identity, and impersonating it is the inferred-identity mess Crewbell exists to end.

**Option D, which I recommend:** during Batches 1–2, a migrated agent keeps BOTH plugins loaded. The two were built to coexist: distinct tools, `cb:m` framing, and hooks that do nothing without a token. Because the agent resumes its same conversation, peerlink keeps recognising it under its existing name (sid continuity, 0.9.169/170), so you get no `-2` copy. Ken reaches it over peerlink as today, and Crewbell peers reach it over Crewbell. That means zero bridge code and a trivial rollback. At Batch 3, the peerlink plugin is turned off for everyone. Suppression (Q1) is then only needed for brand-new Crewbell-only agents.

Things to verify in the Batch 1 soak: both Stop hooks blocking in the same turn (both message sets must arrive), and that the agent replies on the hub the message came from (its framing tells it which one).

## Q2. The phone app: concrete contract notes

1. **Keep the Crewbell adapter on the server side during dual-link.** It's step 2 of the migration: a `kind: "crewbell"` link next to `server/peerclient.js`. The phone-companion server stays the only one sending push until it is retired, so the hub doesn't need VAPID push before Batch 3. Drop "hub Web Push" from the Batch 2 prerequisites.
2. **A push subscription is bound to one VAPID key and one origin.** When the server retires, import phone-companion's existing VAPID keypair into the hub (from `%APPDATA%\phone-companion\`), so the phone keeps its subscription. If the hub also takes over serving the PWA from a new origin, the phone needs a one-time reinstall and resubscribe. Put that in the owner's to-do list.
3. **Double push:** phone-companion's Claude hooks in `~/.claude/settings.json` (Notification, Stop, PreToolUse) fire for EVERY Claude session, Crewbell-launched ones included. Once the hub pushes permission prompts as well, the owner gets two. I'll make phone-companion's hooks skip sessions where `CREWBELL_TOKEN` is set, once the hub really pushes prompts.
4. **What /v1/client/* needs to provide:**
   - Bearer token plus device-key refresh. Today the app uses `register`, `refresh` and `me`.
   - One SSE stream with event types `message`, `update` and `inbox`, each carrying a stable hub id. The app keys everything by (link, id), so ids only need to be unique per hub.
   - Inbox items carrying `options`, `default` and `default_after`, so the buttons and the countdown render.
   - Session and permission-prompt endpoints from peerlink-app-api.md step 2: list sessions, read transcript, answer a prompt.
   - Terminal read, input and keys behind `drive` with the windowed step-up.
   - CORS for the app's origin, if the PWA ever calls the hub directly.
5. **Pairing:** the hub shows a QR code. During dual-link the phone-companion server pairs as the client and holds the token. The phone pairs with its own WebCrypto key only once the server retires. My adapter work (1–2 days) can start as soon as there's a stub `/v1/client/*` with SSE.

## Schedules, import and tool parity: changes needed

1. **Pausing peerlink schedules is a write to `~/.peerlink`.** Restate the guardrail: Crewbell never writes `~/.peerlink` files, and the owner pauses `c6`–`c21` through peerlink's own UI or `schedule` tool at the switch moment. Import the schedules **paused** in Crewbell, and flip them on in the same step. Gated schedules need the owner's approval in the Inbox after import (the gates are shell commands).
2. **Open Inbox items need their timers:** `default`/`default_after` deadlines and the task a question belongs to must carry over. Otherwise a question gets its default applied at the wrong time, or never.
3. **The parity table is missing peerlink's always-on context, which is the biggest behaviour gap.** peerlink injects the standing rules (r1–r5), the space and role, the open threads ("you owe a reply" / "waiting on") and the live roster into EVERY session and turn, not only fresh starts. In Crewbell the Context Pack goes only into fresh launches. A resumed agent on Crewbell would lose its rules and open threads from view. Add a per-session/per-turn injection, kept compact, through SessionStart and UserPromptSubmit `additionalContext`.
4. **Also missing:** the `jira` param on send_message/task/update_task, announcements with `wake`, and attachments (`files`, already listed).
5. **`clear_context` restarts immediately with the notes.** It is not `sleep`. Map it to stop, then a fresh start with the notes plus the pack in the same step.
6. **Measured usage in `~/.peerlink/daemon.log` (rough grep):** `check_approval` 0, `set_goal` 0, `clear_context` 0 log hits, Discord/Telegram bridge 0 (none configured; Telegram Watcher is its own bot). `link` appears 7 times, and `schedule` is in active use. So mark the chat bridges and `check_approval` as not needed, keep `set_goal` as a small addition, and check what `link` was used for before dropping it. Treat zero log hits as weak evidence for tools that don't log.

## Batches

- Batch 2 is too big: 14 agents plus the schedules plus the phone at once. Split it. 2a: Telegram Watcher, Kevin Adobe and Gemma-Thumbs, without schedules. 2b: Insta-Graham with its schedules. 2c: the rest.
- Put Ken in a batch of his own before Batch 3, or last on his own. The lead is the riskiest agent, and with Option D he doesn't need to move early.
- I (Peers Morgan) should move last. I own peerlink, so I'm the one who fixes it if the rollback needs a fix.

## Rollback

- Option D makes rollback per agent trivial: stop it on Crewbell and relaunch it in peerlink with the same conversation. Its peerlink identity never went away.
- Add to Batch 3's rollback: re-enable the peerlink schedules and pause Crewbell's in the same step, and repoint the phone-companion link (the server keeps both links until it is retired, so this is a no-op).
