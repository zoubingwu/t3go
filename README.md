# t3go

**T3 Code in Go.** A lightweight, self-hosted server and CLI for the official T3 Code mobile app. Run coding agents on your own machine over Tailscale, with no outbound telemetry.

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

The default **t3go 0.1.0** release targets **T3 Code 0.1.13**. Status applies to the workflow named in each row.

✅ Verified · 🟡 Partial support · 🧪 Implemented, end-to-end verification pending · ❌ Unavailable in the release

[T3 Code 0.1.13 registers 11 drivers](https://github.com/pingdotgg/t3code/blob/v0.1.13/apps/server/src/provider/builtInDrivers.ts). Ten target named harnesses. ACP Registry connects additional agents through a local command or a catalog distribution.

| Harness / driver | 0.1.0 | Next release (unreleased) | Task coverage |
| --- | :---: | :---: | --- |
| Codex | ✅ | ✅ | Official iOS app over Tailscale. Protocol fixtures cover approvals, streaming, interruption and continuation after restart. |
| Claude Agent | ✅ | ✅ | Conversation and continuation tested with a protocol fixture. |
| Cursor | ❌ | ❌ | Cursor SDK integration omitted. |
| Grok | 🧪 | 🧪 | ACP task adapter implemented. |
| fx | 🧪 | 🧪 | ACP task adapter implemented. |
| OpenCode | 🟡 | 🟡 | 0.1.0 supports 2.x. The next release also handles 1.x, with a loopback HTTP/SSE fixture for tasks and continuation. |
| Antigravity (`agy`) | 🟡 | 🟡 | Real CLI sign-in link and cancellation verified. Task execution and continuation tested with a fixture. |
| Kiro | ✅ | ✅ | ACP task execution tested with a protocol fixture. |
| Pi | ✅ | ✅ | Pi 1.7.0 tested with a loopback model, including file approval and continuation. |
| Muse Code | ❌ | 🟡 | The next release supports native MSP tasks, approval and questions. A protocol fixture covers streamed replies, approval and continuation after restart. Dedicated plan mode is unavailable upstream. |
| ACP Registry | 🟡 | 🟡 | 0.1.0 supports local commands. The next release adds catalog search and binary, npm and uv installs. A local npm fixture covers search, installation and task continuation. Registry session import is unavailable. |

| Official T3 Code feature | t3go | What you can use |
| --- | :---: | --- |
| Mobile pairing | ✅ | Official iOS app over Tailscale with a single-use QR code. |
| Project workspaces, terminal, Git diffs and GitHub PRs | ✅ | Core flows include terminal reconnect, file changes, commit, push and PR creation. GitHub protocol checks use fixtures. |
| Other code hosts and Linear | ❌ | GitHub is the only integrated host. Local Git still works with other remotes. |
| Bundled web UI, desktop app and T3 Connect | ❌ | Use the official mobile app with a direct tailnet connection. |
| Voice transcription and device control | ❌ | The release omits the server-side voice and device-host backends. |
| Workflows and browser preview | 🟡 | The workflow scripting SDK and browser accessibility renderer require the optional extras build. |
| Database upgrades | 🟡 | New databases use the final 0.1.13 schema. Upgrade older schemas with the official server first. |
| Product analytics and remote telemetry export | ❌ | Omitted by design. Diagnostic traces stay on the server. |

<details>
<summary>More server features and compatibility limits</summary>

| Official T3 Code feature | t3go | Coverage and limits |
| --- | :---: | --- |
| CLI and background services | 🟡 | Six platform archives. Service management is tested on macOS; other platforms have different levels of runtime coverage. |
| Projects and local Git | 🟡 | Scratch projects, multiple repositories, worktrees and file editing are supported. Some failure recovery and platform combinations remain unverified. |
| GitHub integrations | 🟡 | PR review, issues, CI logs and reruns have fixture coverage. Azure DevOps, Bitbucket, Cursor Origin, Forgejo, GitCafe, GitLab and TanStack Source integrations are omitted. |
| Browser tooling | 🟡 | Selected preview, input and status APIs work. Full HTML rendering and recording are unavailable. |
| Sessions and transport | 🟡 | Session revocation, MCP OAuth, compression and subscription reconnect are tested. Mobile direct-connect uses a bearer session. |
| Files, attachments and agent questions | 🟡 | Project files, images and text extraction from supported documents work. Attachment support varies by prompt and harness. |
| Thread history and recovery | 🟡 | Tested flows include search, archiving, queue management and continuation after restart. Recovery and steering vary by agent. |
| MCP, subagents and handoffs | 🟡 | Local tools, delegation, worktrees and conversation forks have protocol coverage. Cross-host and cross-agent combinations have partial coverage. |
| Guest sharing and notifications | 🟡 | Guest messages, history and access controls have local connector coverage. Hosted sharing and mobile push delivery await end-to-end verification. |
| Settings, secrets and managed policy | 🟡 | Settings sync, keybindings, themes and selected policy and secret sources are implemented. Managed deployments have partial coverage. |
| Model usage and feedback | 🟡 | Selected quota checks, model discovery, title and review-guide generation work. Full usage reporting, rate refresh and triage are outside the verified scope. |

</details>

See the [changelog](CHANGELOG.md) for release history.
