# Peers Morgan review (relayed by Ken, m1635)

## ON-DEMAND-AGENTS.md: round 2 of 3, APPROVED at design level
All 8 points are addressed. Three refinements before or while building:
(a) Ask for a handoff only when the next start will be fresh (the day-end cutoff, or a context over the limit). A mid-day owner Sleep or idle sleep will resume the same conversation, so a snapshot is enough and it saves a turn per sleep.
(b) The max_live_agents queue: promote queued wakes FIFO when a slot frees up. An explicit owner Start bypasses the cap with a warning. State whether always-on agents count toward the cap.
(c) Commit the untracked docs/ON-DEMAND-AGENTS.md, docs/NEXT-PHASE-BRIEF.md and trial/real/.

## Multi-machine / server mode: round 1
SYSTEM-DESIGN.md still says hub-to-hub federation is post-v1, but the brief describes one hub plus nodes. Rewrite that section, and add v1 seams now so this needs no rework later:
1. A machine_id on agents and launches (default 'local'); pick the launcher Backend per machine. Every launcher call (start, send, read, keys, stop, inspect, RAM sampling) goes through an interface a remote node can implement. The side panel and idle wakeup must never call hc directly from the hub.
2. Nodes connect outbound only, over one long-lived authenticated stream (WebSocket or HTTP/2). The hub sends commands down it; agents talk only to their local node, which relays. A node keeps a small outbox, so a hub outage doesn't lose messages.
3. Device identity: one ed25519 key per node, paired with `crewbell join` plus a one-time code approved in the inbox (Syncthing-style). Being on the tailnet is NOT authentication: Tailscale is only the transport.
4. Revoking a device fences every live generation on that machine at once and rejects its launch tokens. Spell out the sequence.
5. The node enforces its per-machine allowed folders itself (a compromised hub can't launch outside them), and approves spawns locally or from the inbox.
6. The bind address and Host allowlist become config (localhost by default; a tailnet IP or public HTTPS name by opt-in). Remote browser sessions add a passkey step-up.
7. Offline machine: its agents show 'machine offline', messages queue at the hub, and nothing starts them elsewhere.
Keep the Tailscale / Syncthing / MCP remote transport comparison to about half a page.

## Added by Ken (the owner): phone/app pairing
Include phone/client pairing (a QR code with a one-time code, its own device key, a client role with no agent launching) in the multi-machine section. See the end of docs/NEXT-PHASE-BRIEF.md.
Correction (the owner): clients CAN start agents with the right permission or an approval. See "Correction 12-22" in NEXT-PHASE-BRIEF.md.

## Peers Morgan on phone pairing (m1638), relayed by Ken
**Recommendation: PORT phone-companion, don't build a new client.**
- **Keep:** its PWA front end (public/: chat, terminal with gestures, approval cards, inbox, push service worker, the Fold5 layouts).
- **Drop:** the per-PC Node server (server/, ~3k lines). Its jobs (transcripts, hc attach, Claude hook intake, web push) move into the Crewbell node and hub.
- Use phone-companion/docs/peerlink-app-api.md as the client API spec.
- **Improvement over today:** the app pairs ONCE with the hub, with one token and one SSE stream, and the hub merges machines. Today it holds one link per daemon.

**Migration:**
1. Define /v1/client/* (inbox, messages, tasks, agents, sessions/prompts, terminal).
2. Add a Crewbell adapter next to server/peerclient.js, with a per-link kind of peerlink or crewbell, so both run during the pilot.
3. Move push to the hub (VAPID keys there).
4. Terminal and chat are served by the node, relayed by the hub.
5. Retire the server (phone-companion/docs/retire-server.md).
Peers Morgan does the app side once the client API exists.

**Pairing:**
- a QR code with the hub URL and a one-time code;
- the PWA makes a non-extractable WebCrypto device key (ECDSA P-256 or Ed25519, kept in IndexedDB) and signs challenges with it;
- the owner approves the device in the inbox;
- revoking it is instant and kills its live streams.

**Two catches, with Ken's decisions in line with the owner's "permissions" rule:**
(1) A **'drive' permission**: terminal input and replying in a session. It's OFF by default for new devices, gated by a passkey or biometric step-up, and audit-logged. the owner can grant it to his own phone, which he uses for the terminal today.
(2) **Push payload:** Web Push is already end-to-end encrypted to the device (RFC 8291). Allow the agent name and tool name in the payload, so Allow/Deny works from the notification. Fetch everything else on open, and keep the step-up for risky approvals.

## Peers Morgan follow-up (m1641)
- Map 'drive' (terminal or session typing) onto the levels: it belongs to 'start agents' and above, scoped to the same machines and folders, and needs step-up. Whether phones get terminal typing at all is pending the owner (m1639).
- Design the levels as **capability sets checked by BOTH the hub and the node**. The node refuses a start outside its folders even if the client holds 'full owner'.

## the owner's decision (12-22): phone terminal typing = YES
He uses it A LOT. Biometric/passkey step-up is fine, but NOT for every keystroke or message:
- One step-up unlocks typing for a window. Suggested: a sliding ~30–60 min while in active use (configurable), or until the device locks or the app is backgrounded for more than ~10 min.
- Keep separate, rarer step-ups only for truly risky actions (approving a dangerous tool, granting permissions, pairing or revoking devices).
- Typing stays audit-logged and scoped to permitted machines and folders.
