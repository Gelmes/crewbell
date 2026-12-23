# Switch-over plan brief (from Ken Johnson, the owner said yes on 12-22)

Write docs/CUTOVER-PLAN.md: how all of the owner's agents move from peerlink to Crewbell. Review it with Peers Morgan (≤3 rounds, design level), then STOP for the owner's review before building or moving anything.

## Gaps found by Ken (verify them against the code)
1. **Schedules:** peerlink's schedule tool (one-off "at" and cron, optional gate command, start-agent-if-none, prompt_file, approval for spawning schedules) runs Insta-Graham's daily posts and Monday summary (c6–c21 etc.). Crewbell only has a per-agent schedule_expr run style. Add real schedules, plus import of ~/.peerlink/schedules.json.
2. **The phone app:** port phone-companion (per Peers Morgan's m1638 plan). Needs /v1/client/*, device pairing, and hub-side Web Push (VAPID). Peers Morgan does the app side.
3. **A peerlink↔Crewbell bridge** for a gradual move: messages, tasks and inbox items cross between the two while agents are split. Compare it with a one-evening big-bang move; recommend one.
4. **The real import:** first a dry run on a COPY of ~/.peerlink, then the real import. Covers agents with conversation IDs, tasks, rules r1–r5, schedules, open inbox items, spaces and leads, and ID counters.
5. **Parity check of the peerlink tools agents use:** list_peers, send_message (kinds, options, defaults, reply_to, files), task/update_task, close_thread, set_summary, request_spawn (claude and agy, worker), retire, rule, schedule, link, set_goal, set_role, rename, clear_context, check_approval, plus Discord/chat bridges if used. Mark each as have / missing / not needed.

## The plan should cover
- Order and batches: Linc-Neon is already on Crewbell. Next, 2 low-stakes Claude agents (e.g. Tampa Bay, Theo-Rhee), then the rest, then Ken (the lead) last or with the bridge.
- A soak period per batch, and the success criteria.
- How the Claude plugin is installed for all agents, and when the peerlink plugin is turned off.
- A tested rollback at every step (peerlink data is left untouched).
- An effort estimate per gap, and what the owner has to do himself (approvals, phone pairing).
Same rules: local commits only, the live peerlink untouched, and the owner reviews before execution.
