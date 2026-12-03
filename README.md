# t3go

The first t3go release is `0.1.0`. Its major and minor versions track the T3 Code compatibility target, and t3go patch releases are numbered independently. Backend fixes use `0.1.1`, `0.1.2`, and so on. When t3go targets T3 Code `0.2.x`, its first release in that series will be `0.2.0`. The current Go implementation covers a subset of the server and is tested against upstream `0.1.13`. The default executable serves the API used by the official mobile app.

GitHub is the supported code host for this release. Local Git features, including branches, diffs and worktrees, also work with repositories hosted elsewhere. To enable device sign-in, include `github_app_client_id=<client-id>` in `T3CODE_FEATURE_FLAGS` before starting the server. Use the public client ID of a GitHub App with device flow enabled.

`t3go --version`, MCP, and the local runtime file report the t3go release from `VERSION`. The environment descriptor reports `UPSTREAM_VERSION`, which identifies the targeted API version. The upstream client uses this value to decide whether to prompt for a server update.

## Compatibility matrix

The API target for `t3go 0.1.0` is T3 Code `0.1.13`. The official iOS app paired over Tailscale with a macOS host running t3go. A separate client on the same tailnet opened the project, streamed terminal output, inspected a Git patch, then reconnected with its saved session and retrieved the terminal history and patch. The operator also confirmed that Codex worked in the official iOS app.

| Harness | Implemented workflow | Acceptance evidence |
| --- | --- | --- |
| Codex | Streaming chat, tool calls, approvals, questions, interruption and continuation | Client-protocol tests against the Go and upstream servers with a local Codex protocol fixture |
| Claude Agent | Streaming chat, tools, approvals, interruption and continuation | Client-protocol tests against both servers with a local Claude protocol fixture |
| Kiro | ACP chat, tool approvals, file edits and continuation | Two-turn client-protocol tests against both servers with a local Kiro protocol fixture |
| Pi | Model selection, streaming chat, tool approvals, interruption and continuation | Pi 1.7.0 with a loopback model. The test approved a real file write, interrupted a streaming response and continued a persisted session after a server restart |
| Antigravity (`agy`) | Google sign-in, model selection, tool approvals, session continuation and sign-out | agy 1.5.18 produced a Google authorization link and accepted cancellation. An ACP fixture exercised code submission, model selection, an approved file write, restart, continuation and sign-out. Live account execution is pending |
| OpenCode 2 | Local or configured service, model selection, streaming chat, approvals and continuation | Acceptance pending |
| fx, Grok, local ACP commands | ACP chat, model selection, approvals and continuation | Acceptance pending |

Git hosting support for this release targets GitHub. Cursor, Muse, OpenCode 1.x, catalog-installed ACP agents and T3 Connect are deferred.

## Downloads and releases

Download an archive for macOS, Linux or Windows (amd64 or arm64) from [GitHub Releases](https://github.com/zoubingwu/t3go/releases). Each release includes SHA-256 checksums and the notes from [CHANGELOG.md](CHANGELOG.md). Build and release automation is documented in the [repository release skill](.agents/skills/t3go-release/SKILL.md).

## Run

```sh
make build
./t3go --version
./t3go serve --base-dir "$HOME/.t3go" --host "$(tailscale ip -4)" --port 3774
```

This binds t3go to the host's Tailscale IPv4 address. With the phone on the same tailnet, run the pairing command in a second terminal. Scan the single-use QR code inside the official T3 Code mobile app or paste the pairing URL into its connection screen.

```sh
./t3go pair --base-dir "$HOME/.t3go"
```

The optional extras build of the Labs workflow editor loads user-authored JavaScript and TypeScript with the scripting SDK from the pinned T3 Code release. Enable it with `workflowsEnabled` in server settings and make Node.js 24 or newer available as `node` on the server’s PATH. By default the editor reads and writes `<base-dir>/workflows`. Set `T3CODE_WORKFLOWS` to select another directory or a single definition file.

## Local diagnostics

The browser sends performance spans to the primary environment at `/api/observability/v1/traces`. The Go server writes them to `<base-dir>/userdata/logs/server.trace.ndjson`. This is a file on the server machine. The same file contains timings for supported backend RPCs. `T3CODE_TRACE_FILE` overrides the path. You can inspect the file with the Diagnostics view or the CLI.

```sh
t3go trace summary --base-dir "$HOME/.t3go" --since 1h
```

The Go backend has no product analytics sender or remote trace, metrics or log exporter. Selecting a model and sending a message invokes the chosen provider's CLI. Provider traffic is separate from these diagnostics.

## Database maintenance

Run `t3go doctor --base-dir "$HOME/.t3go" --dry-run` to see the database size, reclaimable pages and any projects or threads missing from the current database compared with the pre-0.1.0 copy. `--fix` applies recommended compaction. It prunes superseded history, enables incremental vacuum, rebuilds full-text search and checkpoints the write-ahead log. An interactive terminal can also select optional repairs. Deleting the old database requires that selection and a fresh check for missing records under an exclusive lock.

On databases with at least 1 GiB of freed pages and without incremental vacuum, the Storage settings page can show a repair notice. Manually launched servers provide the host command. A supported supervisor or desktop bootstrap lets a client with maintenance permission request repair. The server checks free disk space, replies, then shuts down and compacts the file. The parent is responsible for restarting it. A failed repair is reported after restart.

The running server reclaims up to 1,024 free pages per minute on incremental-vacuum databases. It prunes superseded events and content from deleted threads on a six-hour schedule, saving the last completion time across restarts.

## Build

Run `make build` with the Go toolchain to build the standalone server. Use `go install .` to install it into your Go binary directory. Pairing, discovery, attachments and WebSocket sessions are served directly by Go.

For the optional workflow scripting SDK and browser accessibility snapshot renderer, `make extras` generates the two backend helpers from the pinned upstream checkout and builds with the `t3extras` tag. This target also requires Git, Node.js and pnpm.

## Compatibility

See the [feature checklist](docs/compatibility.md) for the scope and acceptance criteria. Its scan instructions generate the local progress table at `docs/feature-inventory.md`.

Implemented paths include browser pairing, bearer sessions, WebSocket tickets, project creation and updates, thread launch in a project root, an existing worktree, or a newly provisioned worktree, Codex text and attachment turns, interactive command and file-change approvals, local trace ingestion, and diagnostic summaries. New databases start directly with the final T3 Code 0.1.13 SQLite schema. Both servers can open the same current-format database. Older schema revisions require upgrading with the official release before using t3go. At startup it imports V1 thread summaries and previews. It restores the remaining messages in the background or when a client opens the thread. Each committed batch survives a restart. The thread transcript endpoint exports visible history, including inherited fork rows, and enforces the upstream 50 MiB limit using the encoded JSONL size.

The client can send, reorder, edit and remove queued messages. On the default Codex path, ordinary messages wait for the current turn to finish. Stopping a thread holds its queue. A client can also stop a specific run with `run.interrupt` and choose whether later messages should proceed. If Codex has accepted the prompt, the server sends the native interrupt and records the result. If the prompt is still being prepared, the server cancels its pending start. A stop for a completed run leaves a newer active turn running. Users can resume the queue or start a selected message first. Queued images survive a restart, and a queued message can request a fresh conversation. With automatic continuation disabled, recovery cancels acknowledged work and holds unsent prompts after a process loss. Edits persist text, model selection and attachment changes. The server rechecks stored references before deleting dropped files and retries interrupted cleanup after restart. Stopping a parent also closes recorded provider-native child work, including nested children, while a user's independent run in a child thread can continue. After a server process loss, recovery records which background jobs were cancelled and preserves outstanding tasks delegated to another thread.

A Codex turn captures a Git baseline before the provider starts and a checkpoint after the turn ends. The next queued turn waits for the capture. Checkpoint commits use a private index and local Git refs. Changed tracked repositories and submodules have separate records. A server restart can finish a capture that was in progress. The turn and thread diff queries read these checkpoints and return separate patches for changed repositories.

The issue detail panel can list a ticket's linked threads across projects, including archived threads. Threads can add and remove those links locally. Reading or editing the ticket on an external tracker requires its tracker adapter.

Threads can change interaction mode, runtime permissions, model and provider instance. A live default Codex turn can receive service-tier updates. The next turn uses the selected model and interaction mode. Detaching an active Codex thread interrupts its native turn and unsubscribes that thread. Other attached threads keep their bindings.

The `subagent.stop` command cancels an unbound local task and updates its cards. A task with a bound child run keeps its normal completion path. Stopping a thread also clears idle, unbound tasks owned by that thread. Requests targeting a released Claude Agent session retain their retry and failure records.

Project settings can be saved through the settings editor or project actions. Project overrides, legacy settings and older SQLite project defaults are reconciled across restarts. Paired configuration subscribers receive settings updates from other clients and external edits to the settings file.

The Shortcuts settings editor can add, replace and remove bindings in `userdata/keybindings.json`. Concurrent saves preserve other edits, and subscribed clients receive changes from the editor and from external file edits. Older configurations gain missing defaults at startup while retaining custom shortcuts.

Use `t3go theme show` to list published palettes. Select a built-in with `t3go theme set ocean`, or publish a JSON file with `t3go theme set ./paper.json --id paper`. Paired browsers apply the default and render changes to files in `userdata/themes/`. Running `t3go theme clear` removes the server default and preserves the theme already selected in each browser. Each command accepts `--base-dir`.

Projects discover nested Git repositories and support explicitly tracked folders. The folder picker reads VS Code workspace files. Paired clients can create and remove single Git worktrees and multi-repository task folders. A project can supply its own layout command in t3.json after a user approves its exact text. A running worktree thread can add a tracked repository. Removing a task with dirty repositories preserves their checkouts and records for a later retry.

Opening “No project” creates a shared Scratch project in the server data directory. Each thread gets its own folder under scratch/. Concurrent opens reuse the project. Promoting a Scratch thread registers its folder in place and moves the other threads and scheduled tasks attached to that folder.

Creating a named project initializes a Git repository under the server’s projects directory, adds a README and project icon, and attempts an initial commit. If Git lacks an identity or a commit hook rejects the commit, the project remains available with the files staged.

Clients can upload pending attachments, retry an interrupted upload, discard pending files and persist pasted images. Identical retries keep the stored bytes. Concurrent uploads with different bytes receive a conflict. The native document worker extracts text from Word (.docx), Excel (.xlsx), PowerPoint (.pptx), OpenDocument (.odt, .ods, .odp), EPUB, Jupyter notebooks and RTF. An upload can be downloaded while its text is being extracted. Identical retries share the running worker. Sending a message copies pending uploads into the thread and rewrites the attachment references in its composer context. The default Codex adapter sends supported images as data URLs and includes saved file paths and available extracted text paths in its prompt.

The signed asset endpoint serves attachments, project icons, raster images stored in tool output, and published theme backgrounds. Icon discovery supports project configuration, common icon locations, HTML links and embedded PNGs inside macOS icon files. The Go and upstream servers can read each other's signed URLs after a restart with the same data directory.

A thread can start with text, attachments, or both, and use a selected subset of repositories. The server commits a new thread and its first message together. Replaying an accepted launch returns its receipt. The launch comparison exercises both binaries on macOS arm64 and Linux arm64. A separate local Codex fixture checks the working directory received by the provider in each workspace mode.

The integrated terminal runs a native PTY, streams output to attached viewers, negotiates their shared grid, and stores scrollback in the server data directory. Terminal behavior has been compared with the release on macOS arm64 and Linux arm64.

The Git branch picker lists and filters local and remote refs, shows occupied worktrees, creates and switches branches, and follows HEAD changes from other Git clients. The release and Go server have been compared on macOS arm64 and Linux arm64.

Git status subscriptions report working-tree changes, branch line totals and upstream divergence. A refresh can fetch remote-tracking refs. An explicit pull uses fast-forward only. At startup, projects with automatic pull enabled can fast-forward a clean default branch.

The Changes panel reads branch commits, produces patches and per-file statistics, and expands files at the working tree, branch merge base, or selected commit. Untracked previews use a temporary Git index.

Full server parity is outstanding. Major gaps include pull request status from hosting providers, unattended periodic project pulls, recovery of interrupted worktree preparation and cleanup when threads are archived or deleted, other providers, attachments in answers to provider questions, steering an active turn, delivering structured-output and cross-provider queued runs, automatic continuations after restart, task and workflow execution, Connect, desktop integration, managed policies, and native conversation history from individual providers. Existing installations can contain grants, projects, threads, or settings beyond the scope of the implemented adapters. Use a separate data directory when evaluating this version.

## Verification

```sh
go vet ./...
go build -race -o t3go .
node e2e/compatibility.mjs ./t3go
```

The end-to-end check starts an isolated server and a local HTTP collector, pairs over HTTP, exercises the WebSocket protocol, runs a deterministic local Codex app-server fixture, verifies the transcript after a restart, and checks local trace persistence and zero requests to the configured collector.

To compare document extraction with the official binary, run the workers and upload the same files to both servers. The archive comparison reads examples from the pinned upstream checkout. The concurrency comparison runs on macOS and Linux.

```sh
node e2e/document-archives.mjs /path/to/t3 /path/to/t3go /path/to/t3code-v0.1.13
node e2e/document-upload-concurrency.mjs /path/to/t3 /path/to/t3go
```

The theme comparison exercises the CLI and live configuration streams.

```sh
node e2e/themes.mjs /path/to/t3 /path/to/t3go
```
