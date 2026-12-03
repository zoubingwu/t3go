# Working on t3go

## Compatibility

- Implement the behavior observed by the official mobile client and CLI. Prioritize pairing, agent tasks, streaming, approvals, interruption and continuation, terminal access, Git and GitHub.
- Keep the default Go build self-contained. The mobile app connects directly to the API. Keep diagnostic traces local and use the final SQLite schema for new databases.
- `VERSION` identifies t3go. `UPSTREAM_VERSION` identifies the compatible T3 server API advertised to the client. Keep patch numbering independent.
- Keep the public [README compatibility matrix](README.md#compatibility-matrix) aligned with tested workflows. Mark a workflow ✅ when a protocol fixture or a live test establishes that its behavior matches the pinned upstream release. Scope each mark to the behavior exercised. Track per-interface evidence in the gitignored `docs/feature-inventory.md`. Refresh it with `python3 scripts/scan-upstream.py /path/to/pinned-t3code --cli /path/to/official/t3` using a clean checkout and the matching official executable.
- Write repository documentation, comments and examples in English. Use Unicode escapes when a test needs Han characters as input.

## Build and verify

Use the Go version in `go.mod`. From the repository root:

```sh
make build
go vet ./...
node e2e/compatibility.mjs ./t3go
```

The smoke test uses Node.js 24 or newer and an isolated data directory. It exercises one-use pairing, a Codex protocol fixture, approval, streaming, retained history after restart and local-only diagnostics. Use the matching script under `e2e/` for a change to a specific workflow. Record fixture results and real mobile tests separately. Keep new E2E tests focused and skip unit tests.

Use `make extras` for changes to the optional workflow scripting SDK or browser accessibility renderer. It builds these helpers from the pinned upstream checkout using Git, Node.js and pnpm.

## Commits and releases

Keep commits atomic. When asked to prepare or publish a release, use the [t3go-release skill](.agents/skills/t3go-release/SKILL.md). The tag workflow builds the platform archives and publishes the changelog and checksums.
