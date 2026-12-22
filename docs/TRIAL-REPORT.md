# Crewbell Connectors & Live Trial Report

**Date:** 2026-12-22  
**Scope:** End-to-end validation of the compiled `bin/crewbell.exe` hub binary, Claude Code connector (`plugins/claude-code/`), Antigravity CLI (`agy`) connector (`plugins/agy/`), pluggable `herdr` launcher + Inbox spawn approval, and isolated live-binary trial (`trial/run_trial.mjs`).  
**Isolation guarantee:** Ran exclusively on port `7905` with scratch home `trial/.crewbell-trial` and separate agent folders `trial/claude-agent/` and `trial/agy-agent/`. Live `peerlink` (port `7899`, `~/.peerlink`) and `~/.crewbell` were never touched.

---

## 1. Plugin & Connector Validation

| Check | Command / Target | Result |
|---|---|---|
| Claude Code plugin manifest & hooks schema | `claude plugin validate plugins/claude-code` | **PASS** — validated `SessionStart`, `UserPromptSubmit`, `Stop` matcher groups + `mcpServers: crewbell` |
| Claude hook JS syntax | `node --check plugins/claude-code/hooks/crewbell-hook.mjs` | **PASS** |
| Coexistence inertness | `crewbell-hook.mjs Stop` with `CREWBELL_TOKEN` unset | **PASS** — prints `{}` immediately, never touches `peerlink` |
| Distinct framing | `[Crewbell] <from> · cb:m<N>` | **PASS** — `UserPromptSubmit` matches only `\bcb:(m\d+)\b`, ignoring `peerlink` prompts (`↘ ... · m123`) |
| Full Go unit + scenario suite | `go vet ./... && go test -count=1 ./...` | **PASS** — **12/12 packages green** |

---

## 2. Live Binary Trial Results (`node trial/run_trial.mjs`)

All **11/11 live checks** passed against a running `bin/crewbell.exe serve --port 7905 --home trial/.crewbell-trial` process:

| # | Scenario Exercised | Observed Result |
|---|---|---|
| 1 | Isolated hub startup & `/v1/health` | **PASS** — `v0.1.0-dev`, `protocol: 1` on `127.0.0.1:7905` |
| 2 | One-time login link → `HttpOnly; SameSite=Strict` session cookie + replay guard | **PASS** — `302` set-cookie on first redeem; replay rejected `401` |
| 3 | Separate-folder agents (`claude-trial`, `agy-trial`) & unique live names | **PASS** — allocated `a1`, `a2`; duplicate `CLAUDE-TRIAL` rejected `409` (no `-2` suffix) |
| 4 | Launch token minting (`gen=1`) | **PASS** — owner-authenticated `POST /v1/agents/{id}/launches` |
| 5a | Claude hook inert without `CREWBELL_TOKEN` | **PASS** — `{}` |
| 5b | `agy-trial` sends peer message via canonical `/v1/mcp` | **PASS** — `Sent (m1) to claude-trial.` |
| 5c | Real Claude `Stop` hook pulls & frames `[Crewbell] agy-trial · cb:m1` | **PASS** — `decision: "block"`, acks `transport` only (not premature `seen_in_turn`) |
| 5d | Real Claude `UserPromptSubmit` confirms `seen_in_turn` | **PASS** — subsequent `POST /v1/deliveries/pull` returns `0` due messages |
| 6 | Tasks, Inbox question with buttons, 24h Inbox-safety policy, audited `close_thread` | **PASS** — `t1` created; 30m default rejected `400`; empty-reason `close_thread` rejected `400`; owner resolved `Yes` |
| 7 | **Fork / runtime continuation fencing** (`POST /v1/agents/a1/continue`, `intent: "continue"`) | **PASS** — minted `gen=2`, old `gen=1` received **`409 Generation Superseded`**, new `gen=2` worked cleanly, roster stayed `agy-trial, claude-trial` (**zero `-2` suffixes, zero duplicates**) |
| 8 | Graceful shutdown (`crewbell.exe stop --port 7905`) | **PASS** — `Stopped Crewbell hub on 127.0.0.1:7905` |

---

## 3. Pluggable Launcher & Spawn Approval

Verified in `internal/launcher/launcher_test.go` and `tests/scenarios/spawn_test.go`:
- `POST /v1/spawns` / `request_spawn` queues a `spawn` Inbox item (`pending_approval`) and launches **nothing** until owner approval.
- Approving in the Inbox creates the agent, mints `gen=1`, and invokes the pluggable `Backend` (`HerdrBackend` builds `hc run -d --rm --cwd <dir> --title <name> --label crewbell.agent=<id> -- crewbell exec CREWBELL_*=... -- <claude|agy>`).

---

## 4. Remaining Pre-Cutover Notes (Owner's Call Later)

- Installing `plugins/claude-code` or running `agy mcp add crewbell -- crewbell mcp` / `agy plugin install ./plugins/agy` is opt-in and left for whenever the owner chooses to run a live interactive session or cut over.
- Add a square PNG icon (512–2048px) and `author` field to `plugins/claude-code/.claude-plugin/plugin.json` before submitting to the public Claude plugin catalog (flagged as non-blocking warnings by `claude plugin validate`).
