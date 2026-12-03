# t3go

Run coding agents on your own machine from the official T3 Code mobile app. t3go is a standalone Go server and CLI. Connect over Tailscale to send tasks, approve tool calls, use a terminal and review Git changes. GitHub is the supported code host. Diagnostic traces stay on your server.

## Quick start

1. Download the archive for your OS and CPU from [GitHub Releases](https://github.com/zoubingwu/t3go/releases) and put `t3go` on your PATH.
2. Install and sign in to your agent CLI on the server. Connect the server and phone to the same tailnet.
3. Start the server, then run the pairing command in a second terminal.

```sh
t3go serve --base-dir "$HOME/.t3go" --host "$(tailscale ip -4)" --port 3774
```

```sh
t3go pair --base-dir "$HOME/.t3go"
```

Scan the single-use QR code in the official mobile app. Projects, conversations and pairing data persist in the selected data directory.

## Compatibility matrix

t3go **0.1.0** targets the **T3 Code 0.1.13** API. The server ships without a web frontend.

| Agent | Tested workflows |
| --- | --- |
| Codex | Official iOS app over Tailscale. Protocol tests also cover streaming, approvals, questions, interruption and continuation. |
| Claude Agent, Kiro | Chat, tool approvals and continuation with protocol fixtures. |
| Pi | Pi 1.7.0 with a loopback model. Approved file writes, interruption and continuation after restart. |
| Antigravity (`agy`) | Google sign-in link and cancellation with agy 1.5.18. Approvals and continuation tested with a fixture. |
| OpenCode 2, fx, Grok, local ACP | Adapters implemented. End-to-end acceptance pending. |

See the [changelog](CHANGELOG.md) for release notes and the [compatibility inventory](docs/compatibility.md) for detailed coverage.
