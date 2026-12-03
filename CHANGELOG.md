# Changelog

## 0.1.3 - 2026-12-03

- Run `t3go update` to install the latest stable t3go release, or `t3go update <version>` to select a version. The CLI checks the archive's SHA-256 checksum and the new binary's version before replacing the installed executable. Downgrades require `--allow-downgrade`.
- If you use v0.1.2 or earlier, install v0.1.3 manually once to enable future CLI updates.
- Remove unsupported commands from CLI help, including hosted T3 Connect and its device commands. Use `t3go up --lan` and `t3go pair` for direct LAN or Tailscale access.

## 0.1.2 - 2026-12-03

- Fix remote environment pairing from the T3 Code web client. A client on another origin can now discover the server, exchange a pairing code for a bearer token, and connect over WebSocket. Cookie sessions still require a trusted origin.

## 0.1.1 - 2026-12-03

- Run Muse Code tasks over its native MSP protocol, including streamed replies, approvals and continuation after a server restart.
- Run OpenCode 1.x tasks through its HTTP API and event stream. OpenCode 2.x remains supported.
- Find ACP agents in the registry and launch them from binary, npm or uv distributions. Browsing agent status does not install packages.
- Targets the T3 Code 0.1.13 mobile API. The README lists coverage for all 11 upstream drivers, including the unsupported Cursor driver.

## 0.1.0 - 2026-12-03

- First release of the Go server and CLI for the T3 Code 0.1.13 mobile API. Pair the official app over Tailscale and run tasks using the agent tools on your server. Codex was tested with the official iOS app on a macOS host.
- Includes project workspaces, streaming conversations, approvals, saved history, a native terminal, Git diffs and GitHub operations.
- Adds Pi and Antigravity (`agy`) adapters. See the README compatibility matrix for the workflows exercised on each harness.
- The default binary serves the API without a bundled web frontend. Performance traces stay on the server.
