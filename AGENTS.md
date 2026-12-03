# Working on t3go

## Compatibility

- Implement the behavior observed by the official mobile client and CLI. Prioritize pairing, agent tasks, streaming, approvals, interruption and continuation, terminal access, Git and GitHub.
- Keep the default Go build self-contained. The mobile app connects directly to the API. Keep diagnostic traces local and use the final SQLite schema for new databases.
- `VERSION` identifies t3go. `UPSTREAM_VERSION` identifies the compatible T3 server API advertised to the client. Keep patch numbering independent.
- Track implementation and acceptance evidence in the gitignored `docs/feature-inventory.md`. To regenerate it from the pinned upstream source and CLI, follow the [scan instructions](docs/compatibility.md#重现扫描). Keep the public README matrix aligned with what has been tested.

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
