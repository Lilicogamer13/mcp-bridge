---
name: mcp-bridge
description: Expose local stdio MCP servers over streamable HTTP so a remote AI client can reach them, typically over Tailscale. Use when a stdio-only MCP server needs to be reachable from another machine or a hosted AI that only speaks HTTP MCP.
---

# mcp-bridge

A small Go program that spawns stdio MCP servers from a config file
and exposes each one at `/mcp/<name>` over standard MCP streamable
HTTP. JSON-RPC passes through untouched.

## Set it up for the user

1. Build: `go build -o ~/.local/bin/mcp-bridge .`
2. Write `~/.config/mcp-bridge/servers.toml`:

```toml
[bridge]
listen = "100.x.x.x:8734"
token = "a-long-random-string"

[servers.<name>]
command = ["command", "args"]
env = { KEY = "value" }
# cwd = "/optional/working/dir"
```

3. `chmod 600` the config. It holds the token.
4. Run it, or install `mcp-bridge.service` as a user systemd service
   (`systemctl --user enable --now mcp-bridge`). User service, not
   root, so servers inherit the desktop session.
5. For HTTPS with a publicly trusted cert on a tailnet:
   `tailscale serve --bg --https=443 http://100.x.x.x:8734`

## Talk to a server

- `POST /mcp/<name>` with `Authorization: Bearer <token>`.
- First request must be `initialize`. Save the `Mcp-Session-Id`
  response header and send it on every later request. Same session
  means same subprocess, so server state persists between calls.
- Notifications get `202`. Requests get the JSON-RPC response.
- `GET /mcp/<name>` with the session header opens an SSE stream for
  server-initiated messages.
- `DELETE /mcp/<name>` with the session header ends the session.
- Idle sessions are reaped after 30 minutes. If a request returns
  404 session not found, initialize again.

## Rules

- The config is the allowlist. Never add a route or parameter that
  lets a request name a command to run.
- Bind to a tailnet or localhost address unless the user explicitly
  wants it public. The token is the only auth.
- Adding a server is a config edit plus a bridge restart. Ask the
  user before registering a server that can change things on their
  machine, and before driving one that can.
- `${HYPRLAND_INSTANCE_SIGNATURE}` in an env value resolves to the
  newest Hyprland instance at spawn time. Only relevant for
  hyprmasq on Hyprland.
- A server that prints to stdout breaks the protocol. Its stderr
  lands in the bridge's stderr / journal.
