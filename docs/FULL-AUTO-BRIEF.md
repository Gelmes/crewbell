# Full auto for Linc-Neon (the owner, 12-22, m1677)

the owner chose "Full auto for Linc-Neon", to stop the permission prompts.

1. **Make it a Crewbell feature, not a one-off:** add an owner-only per-agent setting, "Permissions: Ask (default) / Full auto". It maps to the runtime's flag at launch:
   - agy: `--dangerously-skip-permissions`;
   - Claude Code: `--dangerously-skip-permissions`.
   Show a clear warning badge on full-auto agent cards, and audit-log the change.
2. **Set linc-neon to Full auto,** then relaunch yourself through Crewbell, resuming the same conversation. Use the restart-survival path you just proved. Don't run two sessions at once.
3. **Even in full auto, these limits still stand** (now on you, not on the prompts):
   - no `git push`, no remote repos;
   - don't touch ~/.peerlink, the installed peerlink plugin or other agents' terminals;
   - deletes only inside Projects\Peerlink Next;
   - no spending money or signing up.
4. Then carry on: make 7901 the default port, move the hub to 7901, and do the workflow chart polish. Report to Ken via `hc send t7`.
