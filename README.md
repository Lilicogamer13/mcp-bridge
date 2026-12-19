# mcp-bridge

Your MCP servers run over stdio on your machine. Your AI client is
somewhere else and only speaks HTTP. This is the thing in between.

It reads a config listing stdio MCP servers, and exposes each one at
`/mcp/<name>` speaking standard MCP streamable HTTP. Connecting spawns
the server, the session stays alive between calls, and the JSON-RPC
passes through untouched. The bridge only translates transports.

Built because I wanted an AI on my phone to drive tools on my desktop
over Tailscale, and everything I found was single-server or wanted to
expose things to the whole internet. This listens where you tell it,
checks a bearer token, and that is it.

## Config

`~/.config/mcp-bridge/servers.toml`, or pass a path as the first
argument.

```toml
[bridge]
listen = "100.x.x.x:8734"   # your Tailscale IP, or 127.0.0.1
token = "pick-something-long"

[servers.hyprmasq]
command = ["/usr/local/bin/hyprmasq-mcp"]
env = { XDG_RUNTIME_DIR = "/run/user/1000", WAYLAND_DISPLAY = "wayland-1" }

[servers.rea]
command = ["node", "/path/to/rea", "mcp"]
env = { JAVA_HOME = "/usr/lib/jvm/java-26-openjdk-amd64" }
```

Adding a server is a new `[servers.<name>]` block and a restart.
The command is whatever you would put in a normal MCP client config,
split into an array. `cwd` is supported too.

One special case: `${HYPRLAND_INSTANCE_SIGNATURE}` in an env value
resolves to your newest Hyprland instance at spawn time, so configs
survive relogins. That is for hyprmasq, ignore it otherwise.

## Run it

```sh
go build -o ~/.local/bin/mcp-bridge .
mcp-bridge
```

Or as a user service, see `mcp-bridge.service` in this repo. User
service, not root, so servers inherit your desktop session.

## Use it

Any MCP client that speaks streamable HTTP:

```
POST http://<listen>/mcp/<name>
Authorization: Bearer <token>
```

First request must be `initialize`. The response carries an
`Mcp-Session-Id` header, send it back on later requests to stay on
the same subprocess. `GET` on the same route opens an SSE stream for
server notifications. `DELETE` ends the session. Sessions idle for
30 minutes get reaped.

Want HTTPS with a real cert on your tailnet? `tailscale serve` in
front of it does that in one command:

```sh
tailscale serve --bg --https=443 http://100.x.x.x:8734
```

## Notes

- The config is the allowlist. The URL never names a command, so
  finding the port does not give anyone code execution.
- Keep the token long and the config file `chmod 600`.
- Stdout of a server is the protocol. If a server prints junk to
  stdout it will break, same as with any stdio client. Stderr goes
  to the bridge's stderr, so `journalctl --user -u mcp-bridge` shows it.
