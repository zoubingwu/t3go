# Changelog

## 0.1.13 - 2026-12-20

- Match T3 Code v0.1.16 when handling Codex MCP confirmations. Full Access automatically approves ordinary requests for one use at a time. Git push hooks still require confirmation.
- In other modes, choose session or persistent approval when the MCP server offers it. URL requests and forms with unresolved required fields are cancelled automatically.

## 0.1.12 - 2026-12-20

- Review confirmation and URL requests from any MCP server in Codex sessions. Requests from tools such as `node_repl` now wait for your decision instead of being automatically cancelled.

## 0.1.11 - 2026-12-15

- Deliver answers to asynchronous Codex questions while a turn is running. This prevents later messages from getting stuck in the queue after the turn finishes and restores Send now for idle threads.

## 0.1.10 - 2026-12-13

- Connect to the T3 Code v0.1.16 API and use the updated embedded browser client. Enable thread groups in Settings → Labs, follow subagents in the side panel, search terminal output and quote selected file lines in chat.
- Upload files up to 2 GiB over loopback or eligible Tailscale connections. Other routes and MCP uploads keep the 50 MiB limit.
- Request a completion notice with `notifyOnCompletion` when launching a local or linked thread. The caller receives one notice after the first run and its delegated work finish, even if the launch was retried. Delivery is best effort for up to 24 hours.
- Run a shell script before a scheduled task and skip that occurrence if the script exits with a nonzero status. Editing or enabling a gated task requires terminal access or full-access MCP in default interaction mode. Managed policies below Full access block script execution.
- Resume terminal output after reconnecting and use Zstandard compression on supported HTTP clients. Linking machines still requires authorization and no longer needs a Labs switch.
- Upgrade the local database to schema 135 and improve search for Markdown link labels.

## 0.1.9 - 2026-12-13

- Open file links and attachments in the embedded browser client. Play audio and video, add WebVTT captions, preview PDFs and images, and try fonts with your own sample text. Playback and inline PDF support depend on the browser.
- Switch between source and rendered Markdown, SVG, static HTML, CSV and TSV tables, or expandable JSON, JSON Lines and XML trees. Inspect the first 4 KiB of a file in hex or download the original.
- Open workspace files in the official T3 Code web client using signed file links. Audio and video support seeking.
- See updated Codex models while connected and choose Standard or Fast on supported models.
- Control access to OpenCode usage data. With permission, view available usage limits and workspace budgets in OpenCode 2.x.

## 0.1.8 - 2026-12-12

- Open the embedded T3 Code browser client by running `t3go`, or use `t3go pair` with an existing server. Manage projects and threads, stream replies, answer questions, approve commands, and interrupt or continue work. The browser connects directly to your server.
- Use the upstream settings pages, including Appearance, local fonts and the theme editor. Create, duplicate and edit custom themes in the browser.
- Paired devices can renew expired one-hour access tokens within a rolling 30-day session window. Browser pairing supports the device-proof headers used by the upstream client.
- Follow server activity in the terminal, including connections, agent turns and approval requests. Use `--log-level debug` for RPC timings or `--log-ws-events` for subscription updates.

## 0.1.7 - 2026-12-11

- Fix stalled replies in the mobile app. When an agent sends a burst of text and pauses, the server now delivers the remaining text within its 200 ms batching window so the conversation can update before the reply finishes.

## 0.1.6 - 2026-12-10

- Target the T3 Code 0.1.15 mobile and CLI API. New databases use schema 133, and databases from 0.1.13 upgrade from schema 119 on startup. Earlier databases must first reach schema 119.
- Load long conversations in pages and stream incremental text updates to mobile clients. Stopping a Codex turn during startup now preserves its checkpoint and delivers the stop when the provider returns its turn ID.
- Rename an environment from the CLI and move threads between workspaces. Linked environments can transfer conversations with staged changes, unstaged edits and untracked files, and recover if the transfer acknowledgment is lost. Transfers containing submodules or Git LFS pointers are refused.
- Configure agent tools per environment, project or thread. Discover local MCP servers, sign in through OAuth, and forward requests with the current thread's permissions. OpenCode 1.x and 2.x receive the thread's MCP servers and skill settings.
- Remove the legacy Grok ACP harness and exclude the Cursor SDK-based Grok Build harness from provider discovery.
- Open text, Markdown and source attachments inline as plain text. Office, OpenDocument, EPUB, RTF and notebook attachments remain available as original files. Automatic document text extraction has been removed. Previously saved text copies remain readable.

## 0.1.5 - 2026-12-08

- Show download progress in the terminal during `t3go update`. The progress bar displays the percentage and downloaded size. When the total size is unavailable, the CLI shows the amount downloaded so far.

## 0.1.4 - 2026-12-08

- Align runtime instructions for supported agent harnesses. Answer Codex asynchronous questions after a turn finishes or the server restarts.
- Serve signed links for local Markdown images. Agents can request private form fields with one-use references or delivery to a file.
- Match the official server's environment and model settings updates. Persist GitLab host settings and apply organization-managed defaults and locks.
- Report local model usage and configured quota snapshots. Usage summaries support IANA time zones on standalone builds.
- Add configurable storage retention. Worktree cleanup waits for active provider work and preserves tracked edits, including edits hidden by Git index flags.
- Apply background agent settings for Codex prompt suggestions, Claude idle compaction and keeping the host awake during agent work.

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
