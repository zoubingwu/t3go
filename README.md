# t3go

**T3 Code in Go.** A lightweight, self-hosted server and CLI with an embedded browser client and support for the official T3 Code mobile app. Run coding agents on your own machine over Tailscale, with no outbound telemetry.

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

Open the printed pairing URL in your browser or scan the single-use QR code in the official mobile app. Projects, conversations and pairing data persist in the selected data directory.

Run `t3go update` for the latest stable release or `t3go update <version>` for a specific version. If you use v0.1.2 or earlier, install v0.1.3 manually first. Restart a foreground server to use the new binary. For a managed macOS or Linux service, run `t3go service install` with its original `--base-dir`.

## Browser client

Run `t3go` in your project directory to start the server and open the client in your default browser. With an existing `t3go serve` or managed service, use the URL printed by `t3go pair` once, then bookmark the server origin. The browser connects directly to the same server as the mobile app.

The embedded UI builds directly from the [T3 Code v0.1.16 React app](https://github.com/pingdotgg/t3code/tree/v0.1.16/apps/web). The [source patch](web/core.patch) selects the local pairing, project, thread and settings routes. Chat uses the upstream composer, timeline, session state and RPC client. The build excludes the pull request and issue panels, desktop shell, hosted sign-in and office document viewers.

The client includes all upstream settings routes, search and deep links. Individual controls follow the upstream desktop, permission and server capability checks. The interface and terminal use fonts installed on the device. Font family and size can be changed under Appearance. English and Simplified Chinese ship with the client. Ordinary Go builds embed one checked-in gzip-compressed tar archive and do not require Node.js.

Enable **Settings → Labs → Thread groups** on each machine where you want to organize threads. Linking machines no longer requires a Labs switch. Each connection still requires authorization.

Follow delegated tasks in the subagent panel. You can also search the terminal buffer and quote selected lines from a workspace file in chat. File uploads support up to 2 GiB over loopback and eligible Tailscale connections. Other routes and MCP uploads retain the 50 MiB limit.

Open a file link or attachment in chat to preview it. The embedded client uses browser playback for audio and video, with an optional local WebVTT captions file. Image and codec support depends on the browser. PDF files open in the native viewer when available. HTML previews show static content in a sandbox with scripts disabled.

Switch between source and rendered Markdown, SVG, HTML, CSV/TSV tables or expandable JSON, JSON Lines and XML trees (including RSS and Atom). Text previews read up to 1 MiB. Font previews support editable samples up to a 10 MiB font file. Hex view shows the first 4 KiB. Save the original file for the complete contents.

To rebuild the assets, run `pnpm --dir web run build`, then `make build`. This fetches the pinned source, applies the patch, copies the [preview components](web/preview) and installs its frozen dependency graph in a temporary checkout. Set `T3CODE_SOURCE` to a local clone containing the pinned tag to reuse it. Commit the patch and regenerated assets together. To run the browser fixture with Chrome installed, use `pnpm --dir web install --frozen-lockfile` and `node web/e2e.mjs ./t3go`. The upstream frontend is distributed under its [MIT license](web/UPSTREAM-LICENSE).

## Server logs

`t3go serve` writes timestamped events to stderr when the server starts or stops, a client pairs or connects, or an agent turn starts, needs approval or finishes. Use the thread and run IDs to follow one turn. Add `--log-level debug` for unary RPC timings or `--log-ws-events` to see the size of each outbound subscription update.

For a managed service, `t3go service status --base-dir "$HOME/.t3go"` shows the log path. Detailed RPC traces are stored separately in `userdata/logs/server.trace.ndjson` under the base directory. To see the busiest calls and their latency over the past hour, run `t3go trace summary --base-dir "$HOME/.t3go" --since 1h`.

## Compatibility matrix

The upstream column describes the official release, including its [10 built-in drivers](https://github.com/pingdotgg/t3code/blob/v0.1.16/apps/server/src/provider/builtInDrivers.ts). ✅ means the stated workflow matches upstream behavior. A protocol fixture can establish this match. 🟡 means partial support, 🧪 implemented with compatibility still unverified, and ❌ unavailable.

| Harness or feature | T3 Code 0.1.16 (upstream) | t3go 0.1.10 |
| --- | --- | --- |
| Codex | Built-in driver | ✅ Previously tested with the official iOS app over Tailscale. Protocol tests cover live model list updates, Standard/Fast selection, context delivery, approvals, live reply chunks while the provider pauses, interruption, continuation after restart, and answering asynchronous questions during an active turn or after a server restart. The Codex fixture covers one-time MCP approval in Full Access, session approval when offered, and cancellation of URL requests and forms with unresolved required fields. |
| Claude Agent | Built-in driver | ✅ Conversation, system instruction delivery and continuation tested with a protocol fixture. |
| Grok Build | The current upstream driver uses the Cursor SDK (`cursor`). Earlier versions also offered Grok over ACP (`grok`). | ❌ Both harnesses are unsupported. |
| fx | Built-in driver | 🧪 ACP adapter. |
| OpenCode | OpenCode 1.x and 2.x | ✅ HTTP/SSE fixtures cover tasks, continuation and instruction delivery on 1.x and 2.x. Owned-process fixtures check server registration and disabled skills in both versions. Protocol fixtures cover usage permission changes and 2.x workspace limits and budgets. |
| Antigravity (`agy`) | Built-in driver | ✅ CLI sign-in and cancellation. The ACP fixture covers approvals, file edits and continuation after restart. |
| Kiro | Built-in driver | ✅ ACP task execution and instruction delivery across turns, mode changes and compaction tested with a fixture. |
| Pi | Built-in driver | ✅ Pi 1.7.0 tested with a loopback model, including file approval and continuation. |
| Muse Code | Native MSP driver without dedicated plan mode | ✅ Streamed replies, approvals and continuation after restart match the MSP fixture. The adapter also implements questions. |
| ACP Registry | Local commands and catalog distributions | 🟡 Local commands, catalog search and binary, npm and uv installs. An npm fixture covers installation and task continuation. Session import is unavailable. |
| Mobile pairing | QR code pairing | ✅ Single-use pairing, device-bound WebSocket login and renewal of expired one-hour tokens within the rolling 30-day session window are covered by protocol fixtures. The previous upstream target was also tested with the official iOS app over Tailscale. |
| Web client pairing | Add a remote environment by pairing link | ✅ Cross-origin discovery, token exchange and a WebSocket RPC verified against upstream. |
| Terminal | Interactive terminal and reconnect | ✅ Terminal access and reconnect verified. |
| Projects and local Git | Workspaces, worktrees, file editing and Git operations | ✅ Scratch projects, worktrees, file changes, diffs, commit and push. Multiple repositories are supported. Recovery coverage varies by platform. |
| GitHub | Pull requests, reviews, issues and CI | ✅ PR creation, reviews, issues, CI logs and reruns verified against protocol fixtures. |
| Other code hosts | Azure DevOps, Bitbucket, Cursor Origin, Forgejo, GitCafe, GitLab and TanStack Source | 🟡 GitLab host settings persist across restart and match the official settings fixture. Integrated pull request and issue operations are available on GitHub. Local Git works with other remotes. |
| Linear issue tracking | Connect a Linear account, select a team for a project, and manage issues and comments. | ❌ The built-in issue tracker supports GitHub Issues only. |
| Web UI, desktop app and T3 Connect | Bundled clients and hosted connectivity | 🟡 Release binaries include the upstream browser UI for pairing, project and thread navigation, streaming chat, approvals and settings. Desktop packaging and T3 Connect are unavailable. |
| Voice and device control | Voice transcription and device host | ❌ Unavailable. |
| Workflow scripting | Workflow scripting SDK | 🟡 Requires the optional extras build. |
| Browser preview | Preview, input, rendering and recording | 🟡 Selected preview, input and status APIs. Server-side preview downloads Chrome Headless Shell on first use. Accessibility rendering requires extras. Full HTML rendering and recording are unavailable. |
| Database upgrades | Schema migrations | ✅ Creates schema 135. Both servers reopened each other’s databases. Upgrading a schema 133 fixture refreshed searchable link labels and added scheduled task gates. Databases older than schema 119 need an intermediate upgrade. |
| Product analytics and remote telemetry | Analytics and remote trace export | ❌ No outbound telemetry. Diagnostic traces stay on the server. |
| CLI and background services | CLI, updater and service management | 🟡 Selected commands. Self-update from t3go releases tested on macOS, Linux and Windows. Terminal download progress tested with a local release fixture on macOS. Service management tested on macOS. |
| Sessions and transport | Authentication, compression and subscriptions | ✅ Session revocation, MCP OAuth, HTTP compression (Zstandard, Brotli, gzip and deflate) and subscription reconnect. Direct mobile connections use bearer sessions. |
| Files and attachments | Project files, attachments and agent questions | 🟡 A 2 GiB loopback file upload succeeded. Forwarded public requests over 50 MiB were rejected. Signed workspace and draft file URLs, media seeking and downloads tested against v0.1.15. In Chrome, the official v0.1.15 web client opened MP4, WAV, PDF, HTML, SVG, TTF and CSV files against t3go. The [embedded viewer](#browser-client) adds its own controls and formats. Prompt attachment support varies by harness. |
| Thread groups | Optional group membership | ✅ Join, leave, repeat a change and reject a stale membership update with groups enabled. |
| Scheduled tasks | Run a shell script before a scheduled occurrence | 🟡 Gate edits and activation require terminal access or a full-access MCP caller in default interaction mode. Managed policies below Full access block script execution. A nonzero exit skips the scheduled occurrence. |
| Thread history and recovery | Search, archiving, queues and continuation | ✅ Search, archiving, queue management and restart continuation. Paired 0.1.15 fixtures cover mobile history windows, history jumps, compact shell updates and UTF-16 text deltas. |
| Agent tools and MCP sign-in | Environment, project and thread settings, tool discovery and OAuth gateway | ✅ Fixtures cover inherited settings, redacted credentials, local config discovery, OAuth sign-in, thread-scoped forwarding, restart and sign-out. |
| Linked thread moves | Move the conversation, index and working tree to a linked environment | 🟡 Tested between Go and the official server in both directions on loopback, including interrupted acknowledgment, adoption, staged edits and untracked files. Transfers containing submodules or Git LFS pointers are refused. |
| Workspace and environment changes | Move a thread to another workspace and rename an environment | ✅ Compared workspace transitions, CLI naming, discovery and subscription updates with the official server. |
| MCP, subagents and handoffs | Tools, delegation, worktrees and forks | 🟡 Local delegation and fork workflows are tested. Coverage varies by agent. |
| Guest sharing and notifications | Guest access and mobile push | 🟡 Local guest messaging, history and access controls tested. Hosted sharing and push delivery await end-to-end verification. |
| Settings, secrets and policy | Settings sync, private secret requests and managed configuration | 🟡 Protocol tests cover environment and project defaults, model preferences and provider settings. Linux fixtures cover managed defaults, locks and restart behavior. Private secret requests support file delivery and one-use references. |
| Model usage and feedback | Usage reports, rate refresh and feedback triage | 🟡 Compared local Codex usage summaries and configured HTTP quota snapshots with the official server. Coverage for other usage sources and feedback is partial. |
| Storage retention | Worktree, log and artifact cleanup | 🟡 Compared rotated-log cleanup, tracked file protection across retention modes and squash-merge worktree cleanup with the official server. |
| Background agent settings | Prompt suggestions, idle compaction and wake behavior | 🟡 Compared Codex prompt suggestions with the official server. Claude idle compaction and host wake behavior have partial coverage. |

See the [changelog](CHANGELOG.md) for release history.
