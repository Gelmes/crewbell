# Crewbell Peer Coordination

When `CREWBELL_TOKEN` is set in this session, coordinate with peer agents and the owner using Crewbell's MCP server (`crewbell_crewbell` or `crewbell`) via `call_mcp_tool` — never shell out to `crewbell mcp`.

- Messages from Crewbell are framed as `[Crewbell] <from> · cb:m<N>`.
- Use `list_peers`, `send_message`, `update_task`, `task`, `close_thread`, and `request_spawn` on the Crewbell MCP server.
