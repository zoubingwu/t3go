# Changelog

## 0.1.0 - 2026-12-03

- First release of the Go server and CLI for the T3 Code 0.1.13 mobile API. Pair the official app over Tailscale and run tasks using the agent tools on your server. Codex was tested with the official iOS app on a macOS host.
- Includes project workspaces, streaming conversations, approvals, saved history, a native terminal, Git diffs and GitHub operations.
- Adds Pi and Antigravity (`agy`) adapters. See the README compatibility matrix for the workflows exercised on each harness.
- The default binary serves the API without a bundled web frontend. Performance traces stay on the server.
