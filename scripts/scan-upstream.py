"""Rebuild the 0.1.13 backend inventory from a clean upstream tag and its released CLI."""

import argparse
import json
import os
import re
import subprocess
import tempfile
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor
from functools import cache
from pathlib import Path

PIN = "bc0f04da94f64b5e487c598761a43b4cf06b2ac9"
GITHUB = f"https://github.com/pingdotgg/t3code/blob/{PIN}/"
ROOT = Path(__file__).resolve().parents[1]
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("checkout", type=Path)
parser.add_argument(
    "--cli", required=True, help="Path to the released executable, not its version-manager launcher"
)
parser.add_argument("--write-cli-help", action="store_true", help="Refresh the embedded help pages for the pinned release")
args = parser.parse_args()
up = args.checkout.resolve()


def checked(*command):
    return subprocess.check_output(command, text=True).strip()


if checked("git", "-C", up, "rev-parse", "HEAD") != PIN or checked(
    "git", "-C", up, "status", "--porcelain", "--untracked-files=no"
):
    raise ValueError("Use a clean checkout of v0.1.13")
if not re.fullmatch(r"(?:t3 v?)?0\.1\.13", checked(args.cli, "--version")):
    raise ValueError("Expected the released t3 0.1.13 CLI")


@cache
def read(path):
    return (up / path).read_text()


def link(path, position=0):
    number = read(path).count("\n", 0, position) + 1
    return f"[{Path(path).name} L{number}]({GITHUB}{path}#L{number})"


def cli_help():
    def extract(section, text):
        m = re.search(r"^" + section + r"\n(.*?)(?=\n[A-Z][A-Z ]+\n|\Z)", text, re.MULTILINE | re.DOTALL)
        return m[1].strip("\n") if m else ""

    with tempfile.TemporaryDirectory(prefix="t3go-cli-scan-") as home:
        env = {
            **os.environ,
            "T3CODE_HOME": home,
            "T3CODE_TELEMETRY_ENABLED": "false",
            "DO_NOT_TRACK": "1",
            "NO_COLOR": "1",
        }

        def page(parts):
            result = subprocess.run(
                [args.cli, *parts, "--help"], env=env, capture_output=True, check=True, text=True, timeout=30
            )
            text = result.stdout
            children = re.findall(r"^  ([\w-]+)\s", extract("SUBCOMMANDS", text), re.MULTILINE)
            flags = re.findall(r"(?<!\S)(--[\w-]+)", extract("FLAGS", text))
            return " ".join(parts), (extract("USAGE", text).strip(), flags, children, text)

        pages, pending = {}, [()]
        with ThreadPoolExecutor(max_workers=4) as pool:
            while pending:
                batch = dict(pool.map(page, pending))
                pages.update(batch)
                pending = [
                    (*path.split(), c)
                    for path, (_, _, children, _) in batch.items()
                    for c in children
                ]
        if args.write_cli_help:
            rendered = {
                name: re.sub(r"(?<![\w.-])t3(?![\w.-])", "t3go", fields[3]) for name, fields in sorted(pages.items())
            }
            target = ROOT / "internal/server/cli_help.json"
            target.write_text(json.dumps(rendered, ensure_ascii=False, indent=2) + "\n")
        return {name: fields[:3] for name, fields in pages.items()}


def matches(path, pattern):
    return re.finditer(pattern, read(path), re.MULTILINE)


PENDING, PARTIAL, DESIGN = "Pending", "Partial", "Privacy exception"
sections = {}


def add(section, feature, status, source, detail=""):
    sections.setdefault(section, []).append((feature, status, source, detail))


server = Path("apps/server/src")
contracts = Path("packages/contracts/src")
production = sorted(
    p.relative_to(up)
    for p in (up / server).rglob("*.ts")
    if not any(x in p.parts for x in ("testkit", "testUtils", "testing", "testFixtures"))
    and not re.search(r"\.(?:test|testkit)\.ts$", p.name)
)
rpcfile, orchestration = contracts / "rpc.ts", contracts / "orchestrationV2.ts"
methods = {}
for path, name in ((rpcfile, "WS_METHODS"), (orchestration, "ORCHESTRATION_V2_WS_METHODS")):
    block = re.search(r"export const " + name + r" = \{(.*?)\} as const;", read(path), re.DOTALL)[1]
    methods.update(
        {name + "." + key: val for key, val in re.findall(r'^  (\w+): "([^"]+)",', block, re.MULTILINE)}
    )
rpc = read(rpcfile)
group = set(
    re.findall(r"^  (\w+Rpc),$", rpc[rpc.index("export const WsRpcGroup = RpcGroup.make(") :], re.MULTILINE)
)
decls = list(re.finditer(r"const (\w+Rpc) = Rpc\.make\(\s*((?:ORCHESTRATION_V2_)?WS_METHODS\.\w+),", rpc))
handlers = set(re.findall(r"\[((?:ORCHESTRATION_V2_)?WS_METHODS\.\w+)\]:", read(server / "ws.ts")))
assert group == {m[1] for m in decls} and {m[2] for m in decls} == handlers, (
    "Reconcile RPC group, contracts, and handlers"
)
go_rpc = (ROOT / "internal/server/rpc.go").read_text()
authorization = read(server / "auth/RpcAuthorization.ts") + "\n" + read(contracts / "clientRpcPermissions.ts")
conditional_methods = set(re.findall(r"method (?:===|!==) ((?:ORCHESTRATION_V2_)?WS_METHODS\.\w+)", authorization))
for i, m in enumerate(decls):
    method = methods[m[2]]
    opts = rpc[m.end() : decls[i + 1].start() if i + 1 < len(decls) else rpc.index("export const WsRpcGroup")]
    scope = re.search(r"\[" + re.escape(m[2]) + r"\]:\s*(\w+)", authorization)
    mode = "Subscription" if re.search(r"\bstream:\s*true", opts) else "Request"
    status = PARTIAL if f'"{method}"' in go_rpc else PENDING
    add(
        "WebSocket RPC",
        method,
        status,
        link(rpcfile, m.start()),
        mode + " · " + (scope[1] if scope and m[2] not in conditional_methods else "Authorization depends on the request"),
    )

# Resolve pinned string constants and route templates across workspace packages.
constants = {}
for path in [
    *production,
    *(
        p.relative_to(up)
        for root in [contracts, Path("packages/shared/src")]
        for p in (up / root).rglob("*.ts")
        if ".test." not in p.name
    ),
]:
    constants.update(re.findall(r'\bconst ([A-Z][A-Z_0-9]*)\s*=\s*(["`][^"`\n]*["`])', read(path)))


def resolve(value):
    if value[:1] not in ('"', "`"):
        return resolve(constants[value.split(".")[-1]])
    return re.sub(r"\$\{([\w.]+)\}", lambda m: resolve(m[1]), value[1:-1])


env_http = contracts / "environmentHttp.ts"
routes = []
for m in matches(env_http, r'HttpApiEndpoint\.(\w+)\(\s*"[^"]+",\s*("[^"]+"|[A-Z_]+)'):
    routes.append((m[1].upper(), resolve(m[2]), env_http, m.start(), "EnvironmentHttpApi"))
assert len(routes) == read(env_http).count("HttpApiEndpoint."), "Missing typed route"
for path in production:
    for m in matches(path, r'(?:HttpRouter|router)\.add\(\s*"([^"]+)",\s*([^,\n]+)'):
        routes.append(
            (
                m[1],
                resolve(m[2]),
                path,
                m.start(),
                "Temporary CLI callback" if path.name == "CliTokenManager.ts" else "Raw route",
            )
        )
path = server / "mcp/McpHttpServer.ts"
routes.append(
    ("POST/GET/DELETE", "/mcp", path, read(path).index("McpServer.layerHttp("), "MCP sessions and streaming HTTP")
)
go_http = (ROOT / "internal/server/server.go").read_text()
for verb, route, path, pos, detail in sorted(routes):
    normalized = route.replace(":use", "{use}").replace(":threadId", "{thread}")
    present = f'"{verb} {normalized}"' in go_http or (
        verb == "GET" and (route == "*" or route in {"/api/orchestration/threads/:threadId/" + view for view in ("transcript", "bounded", "history")})
    )
    if verb == "POST" and route == "/api/attachments/upload/*":
        present = "s.serveUpload(w, r)" in go_http
    if verb == "GET" and route == "/api/assets/*":
        present = "s.serveAsset(w, r)" in go_http
    if route == "/mcp":
        present = "s.mcpHTTP(w, r)" in go_http
    status = PARTIAL if present else PENDING
    if route == "/api/observability/v1/traces":
        status, detail = DESIGN, "Local traces only; remote export is disabled"
    add("HTTP and upgrade routes", verb + " " + route, status, link(path, pos), detail)

mcp_tools = {
    tool["name"]
    for schema in (ROOT / "internal/server").glob("mcp_*_tools.json")
    for tool in json.loads(schema.read_text())
}
for schema in (ROOT / "internal/server").glob("mcp_*_tool.json"):
    mcp_tools.add(json.loads(schema.read_text())["name"])
tool_count = 0
for path in production:
    if server / "mcp/toolkits" not in path.parents:
        continue
    for m in matches(path, r'Tool\.make\(\s*("[^"]+"|[\w.]+),'):
        name = resolve(m[1])
        add("MCP tools", name, PARTIAL if name in mcp_tools else PENDING, link(path, m.start()), path.parent.name)
        tool_count += 1
assert tool_count == sum(
    read(path).count("Tool.make(") for path in production if server / "mcp/toolkits" in path.parents
)

turn_code = "".join(
    (ROOT / "internal/server" / p).read_text()
    for p in ["threads.go", "thread_read_state.go", "thread_sidebar.go", "thread_pull_requests.go", "thread_branch_pull.go", "thread_modes.go", "codex_session.go", "checkpoint_rollback.go", "task_delivery.go", "task_wake.go", "queue_steer.go", "thread_changes.go", "thread_settle.go", "thread_command_store.go", "turn.go", "approval.go", "projects.go"]
)
for name, path, symbol in [
    ("Public thread commands", orchestration, "OrchestrationV2Command"),
    ("Internal thread commands", orchestration, "OrchestrationV2InternalCommand"),
    ("Thread events", orchestration, "OrchestrationV2DomainEvent"),
    ("Project commands", contracts / "project.ts", "ProjectMutation"),
]:
    txt = read(path)
    block = re.search(r"const " + symbol + r" = Schema\.Union\(\[(.*?)^\]\);", txt, re.MULTILINE | re.DOTALL)
    records = list(re.finditer(r"^    type: Schema\.Literals?\((.*?)\),", block[1], re.MULTILINE | re.DOTALL))
    assert len(records) == len(re.findall(r"^  Schema\.Struct\(", block[1], re.MULTILINE)), symbol
    for m in records:
        for key in re.findall(r'"([^"]+)"', m[1]):
            add(
                name,
                key,
                PARTIAL if f'"{key}"' in turn_code else PENDING,
                link(path, block.start(1) + m.start()),
            )
for m in matches(contracts / "applicationEvent.ts", r'type: Schema\.Literal\("(project\.[^"]+)"\)'):
    add("Project events", m[1], PARTIAL, link(contracts / "applicationEvent.ts", m.start()))

pages = cli_help()
cli_root = server / "binCli.ts"
cli_src = [cli_root, *[p for p in production if p.parent == server / "cli"]]


def command_source(command):
    tokens = command.split() or ["t3"]
    candidates = [
        server / "cli" / (tokens[0] + ".ts"),
        server / "cli/up.ts",
        server / "cli/server.ts",
        *cli_src,
    ]
    for p in candidates:
        if not (up / p).exists():
            continue
        all_sites = list(matches(p, r'Command\.make\(\s*"' + re.escape(tokens[-1]) + r'"'))
        if not all_sites:
            continue
        for m in all_sites:
            line = read(p)[read(p).rfind("\n", 0, m.start()) + 1 : m.start()].lower()
            if len(all_sites) == 1 or len(tokens) < 2 or tokens[-2].replace("-", "") in line:
                return link(p, m.start())
    raise ValueError(command)


for name, (usage, flags, _) in sorted(pages.items()):
    present = name in (
        "",
        "help",
        "serve",
        "pair",
        "auth",
        "auth pairing",
        "auth pairing create",
        "auth pairing list",
        "auth pairing revoke",
        "auth connect-device",
        "auth connect-device list",
        "auth connect-device approve",
        "auth connect-device revoke",
        "auth session",
        "auth session issue",
        "auth session list",
        "auth session revoke",
        "project",
        "project add",
        "project rename",
        "project remove",
        "trace",
        "trace summary",
        "thread",
        "thread list",
        "thread show",
        "theme",
        "theme show",
        "policy",
        "policy settings",
        "policy check",
        "policy show",
        "policy templates",
        "doctor",
        "theme set",
        "theme clear",
    )
    add(
        "Released CLI",
        name or "(default startup)",
        PARTIAL if present else PENDING,
        command_source(name),
        "`" + usage.replace("t3 ", "t3go ", 1) + "` " + " ".join(dict.fromkeys(flags)),
    )

hidden = [
    "start",
    "service update",
    "acp-mcp-bridge",
    "acp-mcp-call",
    "__service-launcher",
    "__service-preflight",
    "__claude-history",
    "__speech-worker",
    "__ssh-helper",
]
hidden.extend(
    "__ssh-helper " + m[1] for m in matches(server / "cli/sshHelper.ts", r'Command\.make\("([^"_]+)"')
)
for name in hidden:
    add("Internal CLI", name, PENDING, command_source(name), "Hidden upstream entry point")
# Packaged workers may dispatch before the Effect CLI registry is loaded.
go_main = (ROOT / "main.go").read_text()
for path in (server / "bin.ts", server / "binMain.ts"):
    for m in matches(path, r'(?:process\.argv\[2\]|command) === "([^"]+)"'):
        name = m[1]
        if name in hidden or name in pages:
            continue
        hidden.append(name)
        status = PARTIAL if f'os.Args[1] == "{name}"' in go_main else PENDING
        add("Internal CLI", name, status, link(path, m.start()), "Dispatched by the launcher")

for path in cli_src:
    for m in matches(path, r'Command\.make\(\s*"([^"]+)"'):
        assert any((n or "t3").split()[-1] == m[1] for n in [*pages, *hidden, "help"]), (path, m[1])

driverfile = server / "provider/builtInDrivers.ts"
driverblock = re.search(r"const BUILT_IN_DRIVERS[^=]*= \[(.*?)\];", read(driverfile), re.DOTALL)
for m in re.finditer(r"(\w+Driver),", driverblock[1]):
    add(
        "Agent drivers",
        m[1],
        PARTIAL if m[1] in {"CodexDriver", "ClaudeDriver"} else PENDING,
        link(driverfile, driverblock.start(1) + m.start()),
        "Discovery, authentication, runtime modes, events, cancellation, resumption and usage",
    )
forge = server / "sourceControl/sourceControlDefinitions.ts"
excluded_forge_packages = set()
for m in matches(forge, r'import \* as (\w+) from "@t3tools/source-control-([^/]+)/server/driver"'):
    pr_checkout = m[2] == "github"
    if not pr_checkout:
        excluded_forge_packages.add(f"source-control-{m[2]}")
    add(
        "Source control drivers", m[2], PARTIAL if pr_checkout else "Out of scope", link(forge, m.start()),
        "GitHub sign-in, repository discovery, pull requests, reviews, merge operations and checkouts" if pr_checkout else "Upstream only. The integrated host for this release is GitHub.",
    )
migration = server / "persistence/Migrations.ts"
add(
    "Storage formats", "statev2.sqlite", "Same-version compatibility", link(migration),
    "New databases use the final 0.1.13 schema. Both servers can open the current format.",
)

# Include behavior with no transport registration, and group its upstream regression suites.
tests = [p.relative_to(up) for p in (up / server).rglob("*.test.ts")]
by_domain = defaultdict(list)
for p in production:
    parts = p.relative_to(server).parts
    by_domain[parts[0] if len(parts) > 1 else "(server root)"].append(p)
for domain, files in sorted(by_domain.items()):
    path = server if domain.startswith("(") else server / domain
    suites = [t for t in tests if (t.parent == server if path == server else path in t.parents)]
    detail = ", ".join(p.stem for p in files[:5])
    add(
        "Server runtime modules",
        domain,
        "See feature coverage",
        f"[Source directory]({GITHUB.replace('/blob/', '/tree/')}{path})",
        f"{len(files)} source files, {len(suites)} upstream test files. Examples: {detail}",
    )
settings = contracts / "settings.ts"
block = re.search(
    r"export const ServerSettings = Schema\.Struct\(\{(.*?)^\}\);", read(settings), re.MULTILINE | re.DOTALL
)
for m in re.finditer(r"^  (\w+):", block[1], re.MULTILINE):
    add(
        "Server settings",
        m[1],
        "Partial" if m[1] in {"defaultTheme", "defaultThemeSetAt", "sourceControlHosts"} else "Awaiting verification",
        link(settings, block.start(1) + m.start()),
        "Compared GitHub credentials, secret redaction, legacy files and write rollback" if m[1] == "sourceControlHosts" else "Defaults, write permissions, persistence and observable behavior",
    )
for pkg in sorted((up / "packages").iterdir()):
    if not pkg.is_dir() or not (pkg / "package.json").is_file():
        continue
    if pkg.name.endswith("-testing"):
        continue
    add(
        "Shared packages and integrations",
        pkg.name,
        "Out of scope" if pkg.name in excluded_forge_packages else "See feature coverage",
        f"[Package source]({GITHUB.replace('/blob/', '/tree/')}packages/{pkg.name})",
        "Upstream-only source control driver" if pkg.name in excluded_forge_packages else "Inspect backend consumers and check shared contracts with clients",
    )

relay = contracts / "relay.ts"
relay_calls = list(matches(relay, r'HttpApiEndpoint\.(\w+)\(\s*"([^"]+)",\s*("[^"]+"|[A-Z_]+)'))
assert len(relay_calls) == read(relay).count("HttpApiEndpoint.")
for m in relay_calls:
    add(
        "External relay contracts",
        m[1].upper() + " " + resolve(m[3]),
        "External service",
        link(relay, m.start()),
        m[2] + " · Verify the routes used by the local server",
    )
for path in sorted((up / "docs/user").glob("*.md")):
    if path.stem == "README":
        continue
    title = next(s[2:].strip() for s in path.read_text().splitlines() if s.startswith("# "))
    add("Official user guides", path.stem, "Scenario reference", link(path.relative_to(up)), title)
# Preserve reviewed status and evidence across scans of the fixed upstream release.
out = ROOT / "docs/feature-inventory.md"
out.parent.mkdir(exist_ok=True)
progress = {}
section = ""
workflow = []
if out.exists():
    previous = out.read_text()
    match = re.search(r"^## Core workflow acceptance\n.*?(?=^## |\Z)", previous, re.M | re.S)
    if match:
        workflow = match[0].rstrip().splitlines()
    for line in previous.splitlines():
        if line.startswith("## "):
            section = line[3:]
        elif line.startswith("| `") and line.endswith(" |"):
            cells = line[2:-2].split(" | ")
            if len(cells) == 5 and cells[2] != "—":
                progress[section, cells[0].strip("`")] = (cells[1], cells[2])
            elif len(cells) not in (4, 5):
                raise ValueError(f"Invalid inventory row in {section}: {cells[0]}")

lines = [
    "# T3 Code 0.1.13 backend feature inventory",
    "",
    f"Pinned upstream commit `{PIN}`. Reviewed evidence is retained on refresh. See the [release compatibility matrix](../README.md#compatibility-matrix).",
    "",
    "| Scope | Count |",
    "|---|---:|",
]
lines.extend(f"| {name} | {len(rows)} |" for name, rows in sections.items())
if workflow:
    lines.extend(["", *workflow])
public_sections = {"WebSocket RPC", "HTTP and upgrade routes", "MCP tools", "Public thread commands", "Project commands", "Released CLI"}
counts = Counter()
for section, rows in sections.items():
    lines.extend(
        ["", "## " + section, "", "| Feature or entry point | Status | Acceptance evidence | Details | Upstream source |", "|---|---|---|---|---|"]
    )
    seen = set()
    for key, status, src, note in rows:
        assert key not in seen, (section, key)
        seen.add(key)
        status, observation = progress.pop((section, key), (status, "—"))
        if section in public_sections:
            counts[status] += 1
        lines.append(f"| `{key}` | {status} | {observation} | {note.replace('|', '&#124;') or 'Verify against the upstream contract'} | {src} |")
if progress:
    raise ValueError(f"Upstream scan lost rows with local progress: {list(progress)}")
total = sum(counts.values())
done = counts["Implemented"] + counts[DESIGN]
revision = checked("git", "-C", ROOT, "rev-parse", "--short", "HEAD")
lines[4:4] = [
    f"At `{revision}`, {total} public entries across HTTP, RPC, MCP, thread/project commands and the CLI. "
    f"Implemented: {counts['Implemented']}. Privacy exceptions: {counts[DESIGN]}. "
    f"Partial: {counts[PARTIAL]}. Pending: {counts[PENDING]}. "
    f"Weighted coverage (half credit for partial entries): {(done + counts[PARTIAL] / 2) / total:.1%}. "
    f"Completed entries including privacy exceptions: {done / total:.1%}.",
    "",
]
with tempfile.NamedTemporaryFile("w", dir=out.parent, delete=False) as tmp:
    tmp.write("\n".join(lines) + "\n")
os.replace(tmp.name, out)
print("\n".join(f"{section}: {len(rows)}" for section, rows in sections.items()))
