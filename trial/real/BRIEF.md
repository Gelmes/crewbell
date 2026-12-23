# Real-agent trial brief (from Ken Johnson, the owner approved m1528)

You are Linc-Neon, Crewbell's designer and builder. Refresh from README.md, docs/ and docs/TRIAL-REPORT.md.

1. Run an isolated Crewbell hub for this trial: its own --home (e.g. trial/real/home) and port (e.g. 7910). Not ~/.crewbell or :7900, and never ~/.peerlink.
2. Spawn 1 real Claude Code session (plugins/claude-code) and 1 real agy session (plugins/agy) through Crewbell's own approval flow. the owner approves them in that trial hub's web UI. Tell him in his peerlink inbox (send_message to "user", expects_reply, options) as soon as an approval is waiting, and include the exact `crewbell open --home ... --port ...` command so he can see that inbox.
3. Test like a user would:
   - the agents message each other;
   - one hands the other a task and it's completed;
   - one asks the owner a button question in the Crewbell inbox;
   - restart each agent: same name, no duplicates, unread messages delivered;
   - the web UI shows it all.
4. Tiny tasks only. The live peerlink, its plugin and real agents stay untouched. Load the Crewbell plugin only in the trial sessions.
5. Stop the trial hub and agents afterwards. Add the results, and anything rough, to docs/TRIAL-REPORT.md. Commit locally only.
6. Peers Morgan takes a quick look. Then message Ken Johnson with the result.
