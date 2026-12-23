# Next phase brief: on-demand agents (from Ken Johnson, the owner approved 12-22)

the owner's goal: stop running dozens of idle agents (measured: 42 Claude sessions ≈ 7.9 GB, plus node helpers ≈ 2.2 GB and agy ≈ 1 GB), without hurting context quality. The key fact: an open terminal does NOT avoid re-sending context. Every turn re-sends the history, and the prompt cache expires after minutes to an hour. Cost follows history size, not process uptime.

## Order
1. Fix the 5 trial follow-ups from Peers Morgan (seen_in_turn on Stop/SessionStart, Inbox space inheritance, Backend.Send waits until idle, etc.). Leave the author-email rewrite for the pre-public checklist.
2. Design (docs first, review with Peers Morgan, design level, ≤3 rounds), then build:
   - **Run styles per agent:**
     - always-on;
     - workday (DEFAULT);
     - wake-on-message;
     - scheduled;
     - one-shot.
   - **the owner's rule:** don't turn agents off too quickly. Handoffs can warp context. Once an agent is started for the day, it STAYS ON for the day: no short idle timeouts. It ends only at a day-end cutoff (configurable, e.g. 3–4 am), when the owner or the agent retires it, or when its style is explicitly one-shot or scheduled. Make idle timeouts opt-in, and generous when used (hours, not minutes).
   - **Continuity first:** prefer resuming the SAME conversation over a fresh one plus a handoff, when it's recent and not oversized. Use a handoff only when the history is too big, or across days. Show the context size per agent so the owner can see when a fresh start is worth it.
   - **Start context pack:** role, project notes, open tasks, last handoff, and an automatic handoff note when an agent retires.
   - **Pipelines:** saved multi-step workflows. Each step is a task handed to an agent, started on demand.
   - **Terminal side panel in the web UI:** a list of agents with Start / Open (a live terminal in the browser, via hc) / Retire. One click, no hc attach.
   - **Cost view:** RAM, context size and token use per agent.
3. Then pilot 1–2 real agents (e.g. the agy ones) on Crewbell, with everything else staying on peerlink.

Same rules as before: local commits only, the live peerlink untouched, code standards (~300–500 lines, 1k guideline), and design docs before code. Report to Ken Johnson (via peerlink if registered, else ask Ken to relay).

## Added 12-22: multi-machine / server mode (design now, build after the pilot)
the owner wants Crewbell to run as a server, so agents on different machines and networks can talk securely, with a setup process to connect agents and a client to connect remotely. Today it is NOT ready out of the box: v1 is single-machine and its Host allowlist only accepts 127.0.0.1/localhost. Design it into SYSTEM-DESIGN.md now so v1 choices don't block it:
- **Roles:** one hub (server); on every other machine, a lightweight node (client) that connects out to the hub and launches agents locally. Agents only ever talk to their local node or hub.
- **Pairing/setup:** `crewbell join <hub>` with a one-time pairing code approved in the hub's inbox. Each machine gets its own revocable device identity (keys or mTLS), with no shared passwords.
- **Transport:** TLS everywhere off-machine, and outbound-only connections from nodes, so there are no open ports at home.
  - Easiest path: over Tailscale/WireGuard (the owner already uses Tailscale).
  - Also support a public hub behind HTTPS, for the open-source users.
- **Security model:** remote agents can run commands, so treat it as remote code execution. Spawns on a machine need approval, with per-machine allowed folders, scoped tokens, rate limits, an audit log, and instant device revoke.
- **Identity:** agent names are unique per space across machines. Show the machine on each agent card. Offline queueing works across machines.
- **Web UI:** a Machines page (pair, rename, revoke, status). The remote UI is reachable only over the secure channel, with a passkey step-up.
- Compare how similar tools do this (e.g. Tailscale's own model, Syncthing device pairing, the MCP remote transport) briefly, at design level.

## Added 12-22: phone / app pairing (part of multi-machine)
the owner: phones must pair like today's phone-companion app (~/Documents/Checkout/phone-companion, owned by Peers Morgan). Design device ROLES on the same pairing system:
- **node:** runs agents.
- **client:** phone, tablet or another PC's browser. It can see the inbox, answer buttons, approve spawns, chat with agents and get push notifications, but never runs agents and has no shell.
Pairing:
- the hub shows a QR code (hub address + one-time code);
- the phone app scans it and creates its own device key;
- the owner confirms in the inbox;
- each device can be revoked on its own.
Also cover:
- push notifications (the app's own channel when off-tailnet, with no message content in the push payload) and a passkey or biometric step-up for risky approvals;
- a plan to reuse or port the existing phone-companion app (what to keep, the migration path) vs a new client, with Peers Morgan's input;
- the same security limits as nodes: scoped tokens, audit, instant revoke.

### Correction 12-22 (the owner): clients CAN start agents, with permission
A client (phone/browser) may start agents, and request or approve spawns, on a node, if it has the right permission or the action is approved. Use per-device permissions, set by the owner, e.g.:
- view-only;
- answer and approve;
- start agents (on chosen machines and folders, and runtimes/models);
- full owner.
Default for a newly paired client: answer and approve. Starting agents is granted explicitly. The agent always runs on a node (never on the phone itself), the node still enforces its allowed folders, and risky actions still need the passkey/biometric step-up. A client still gets no raw shell, unless a future "terminal" permission is granted explicitly and audited.
