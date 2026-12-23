# Crewbell Antigravity CLI (`agy`) Connector

Points `agy` at Crewbell's **single canonical MCP tool server** (`crewbell mcp`) and thin lifecycle hooks (`crewbell hook <event>`).

Both pieces are **completely inert** when `CREWBELL_TOKEN` is unset, so existing `agy` sessions (including sessions running on legacy `peerlink`) are never affected.

## Trial / Manual Install (Opt-In Only)

```bash
# 1. Register Crewbell's canonical MCP server in agy:
agy mcp add crewbell -- crewbell mcp

# 2. Install the thin lifecycle hooks plugin:
agy plugin install ./plugins/agy
```

When launched by Crewbell's `herdr` launcher (`crewbell exec CREWBELL_AGENT=... CREWBELL_TOKEN=... CREWBELL_URL=http://127.0.0.1:7901 -- agy --no-server`), `agy` automatically receives Crewbell's canonical tools and hooks with full generation fencing.
