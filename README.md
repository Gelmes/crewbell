<p align="center">
  <img src="mockups/logo.svg" width="84" height="84" alt="Crewbell logo">
</p>

<h1 align="center">Crewbell</h1>
<p align="center">A calm, local-first coordination hub and Inbox for teams of AI coding agents.</p>

---

## What is Crewbell?

Crewbell connects local coding agents (Claude Code, Antigravity CLI, and any MCP-capable client) across your repositories into declared spaces, routes peer messages and tracked tasks with explicit generation fencing, and funnels every human decision, question, and permission prompt into one calm Inbox—on desktop and mobile.

- **Explicit agent identity & generation fencing:** Immutable `agent_id`s, process-bound per-launch tokens, and immediate fencing of superseded sessions—no ghost copies or `-2/-3` suffix creep.
- **One canonical MCP tool schema:** Served directly by the hub to every runtime; per-runtime adapters stay thin lifecycle hooks.
- **Calm Inbox first:** Permissions, questions, approvals, admin proposals, and human tasks in one prioritized queue, backed by an Inbox-safety policy (`>= 24h` default delays, audited closes) and a "Where Things Stand" per-space Digest.
- **Always-on, zero-ceremony:** Single static Go binary with an embedded TypeScript Web UI (default `http://127.0.0.1:7901`, `--home ~/.crewbell`), OS login service support (Windows, macOS, Linux), and an optional lightweight tray client.

## Log in

Opening `http://127.0.0.1:7901` directly returns `"owner authentication required"` because the hub requires a signed-in browser session. To open the Web UI already signed in, run:

```bash
crewbell open --home ~/.crewbell --port 7901
```

(Or click the Crewbell dashboard tile.) `crewbell open` mints a one-time login link with your local `hub.key`, sets an `HttpOnly` session cookie, and opens the tab. Owner sessions are persisted in `crewbell.db` for 30 days, so hub restarts keep you signed in.

To pair a phone, open the **Devices** tab in the Web UI and click **Pair a phone** (or run `crewbell pair --home ~/.crewbell --port 7901`).

## Documentation

- [System Design](docs/SYSTEM-DESIGN.md)
- [UI & Brand Design](docs/UI-DESIGN.md)
- [Comparable Tools Review](docs/COMPARISON.md)
- [Architecture Review](docs/REVIEW.md)

## Pre-Public Release Checklist

Before publishing to a public GitHub repository:
- Configure a neutral `user.name` / `user.email` for this repo and squash/rewrite local history into a clean initial commit so no personal email appears in git history.
- Run `go vet ./...`, `go test -count=1 ./...`, and `node --check internal/webui/static/app.js`.

## License

Apache-2.0 — see [LICENSE](LICENSE).
