// Compare the normal PR action and the actual remote refs after a cascade rebase.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import {
  access,
  mkdir,
  mkdtemp,
  readFile,
  rename,
  realpath,
  rm,
  writeFile,
} from "node:fs/promises";
import http from "node:http";
import { existsSync } from "node:fs";
import { join, resolve } from "node:path";
import { actionFixture } from "./github-action-cases.mjs";
import { reviewFixture } from "./github-review-cases.mjs";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

async function exercise(binary) {
  const root = await realpath(await mkdtemp("/tmp/t3-restack-"));
  const repo = join(root, "project"),
    source = join(root, "seed"),
    bare = join(root, "remote.git"),
    base = join(root, "base");
  const env = {
    PATH: root + ":/usr/bin:/bin",
    SHELL: root + "/shell",
    GH_CONFIG_DIR: root,
    GH_TOKEN: "personal",
    GITHUB_TOKEN: "",
    GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_ALLOW_PROTOCOL: "file",
    GIT_AUTHOR_DATE: "2026-06-01T12:00:00Z",
    GIT_COMMITTER_DATE: "2026-06-01T12:01:00Z",
    GIT_AUTHOR_NAME: "Author",
    GIT_AUTHOR_EMAIL: "author@example.test",
    TZ: "UTC",
    T3CODE_FEATURE_FLAGS: "github_app_client_id=mock",
    FIXTURE_ROOT: root,
    TMPDIR: root + "/tmp",
  };
  const git = (dir, ...args) =>
    execFileSync("/usr/bin/git", ["-C", dir, ...args], {
      encoding: "utf8",
      env: {
        ...process.env,
        ...env,
        GIT_COMMITTER_NAME: "Fixture",
        GIT_COMMITTER_EMAIL: "fixture@example.test",
      },
    }).trim();
  const actions = actionFixture(),
    review = reviewFixture();
  let scenario = {},
    calls = [];
  const server = http.createServer(async (req, res) => {
    let body = "";
    for await (const chunk of req) body += chunk;
    const json = body ? JSON.parse(body) : null;
    const op = json?.operationName ?? req.url,
      token = req.headers.authorization?.slice(7);
    calls.push([op, token, json]);
    function reply(data, status = 200) {
      res.writeHead(status, {
        "content-type": json
          ? "application/graphql-response+json"
          : "application/json",
      });
      res.end(JSON.stringify(data));
    }
    if (op === "/user/installations?per_page=100&page=1")
      return reply({ installations: [] });
    if (op === "/user") return reply({ id: 1, login: "fixture" });
    if (op === "PullRequestBranchAccess") {
      if (scenario.onAccess) await scenario.onAccess();
      const data = {};
      for (const [key, num] of Object.entries(json.variables)) {
        if (!key.endsWith("_number")) continue;
        const layer = scenario.access?.[num];
        data[key.replace("number", "repository")] = {
          pullRequest:
            layer === undefined
              ? {
                  maintainerCanModify: false,
                  headRepository: { viewerPermission: "WRITE" },
                }
              : layer,
        };
      }
      if (scenario.graphFail) return reply(scenario.graphFail);
      return reply({ data, ...scenario.partial });
    }
    if (
      review.respond(req, res, json, (repo) => {
        repo.viewerPermission =
          scenario.permission === undefined ? "WRITE" : scenario.permission;
        repo.pullRequest.viewerCanUpdateBranch = false;
      }) ||
      actions.respond(res, json, req.url, req.headers)
    )
      return;
    reply({ message: "unexpected " + op }, 404);
  });
  const seen = {};
  try {
    await Promise.all(
      [base, repo, source, bare, env.TMPDIR].map((p) => mkdir(p)),
    );
    git(repo, "init", "-q");
    git(repo, "remote", "add", "origin", "https://github.com/Org/Repo.git");
    git(source, "init", "-q", "-b", "main");
    git(bare, "init", "-q", "--bare");
    await writeFile(repo + "/pending-edit", "uncommitted content");
    const commit = async (name, file, contents) => {
      await writeFile(join(source, file), contents + "\n");
      git(source, "add", "--", file);
      git(source, "commit", "-qm", name);
      return git(source, "rev-parse", "HEAD");
    };
    const common = await commit("base", "shared", "base");
    git(source, "switch", "-qc", "lower");
    const lower = await commit("lower", "lower-file", "first");
    git(source, "switch", "-qc", "upper");
    const upper = await commit("upper", "shared", "upper");
    git(source, "switch", "-qc", "extra");
    const newer = await commit("remote advance", "new-file", "advance");
    git(source, "switch", "-qc", "middle", lower);
    const middle = await commit("middle", "middle-file", "middle");
    git(source, "switch", "-qc", "tip");
    const tip = await commit("tip", "tip-file", "tip");
    git(source, "switch", "-q", "main");
    const main = await commit("main advanced", "advance", "main");
    git(source, "switch", "-qc", "conflict");
    const conflict = await commit("main conflict", "shared", "conflict");
    git(source, "switch", "-qc", "squashed", main);
    const squash = await commit("lower squashed", "lower-file", "first");
    git(source, "push", "-q", bare, "--all");
    await writeFile(
      root + "/gh",
      '#!/bin/sh\nif [ "$1 $2" = "config get" ]; then echo "$FIXTURE_ROOT/api"; else exit 1; fi\n',
      { mode: 0o755 },
    );
    await writeFile(
      root + "/shell",
      '#!/bin/sh\necho __T3CODE_ENV_PATH_START__; echo "$PATH"; echo __T3CODE_ENV_PATH_END__\n',
      { mode: 0o755 },
    );
    const remote = "https://github.com/Org/Repo.git";
    git(
      source,
      "config",
      "--file",
      root + "/transport",
      "url." + bare + ".insteadOf",
      remote,
    );
    const log = root + "/commands";
    await writeFile(
      root + "/git",
      `#!/bin/sh
case "$PWD" in
  */t3-stack-rebase-*)
    printf '%s\\n' "$PWD" >> "$FIXTURE_ROOT/scratch"
    printf '%s\\n' "$*" >> "$FIXTURE_ROOT/commands"
    [ "$GIT_TERMINAL_PROMPT" = 0 ] && [ "$GIT_CONFIG_KEY_0" = "http.${remote}.extraheader" ] &&
    [ "$GIT_CONFIG_COUNT" = 6 ] || exit 91
    case "$GIT_CONFIG_VALUE_0" in
      "AUTHORIZATION: basic ${Buffer.from("x-access-token:personal").toString("base64")}") echo personal >> "$FIXTURE_ROOT/auth-source";;
      "AUTHORIZATION: basic ${Buffer.from("x-access-token:next").toString("base64")}") echo next >> "$FIXTURE_ROOT/auth-source";;
      *) exit 91;;
    esac
    if [ "$1" = push ] && [ -e "$FIXTURE_ROOT/block-push" ]; then
      case "$3" in *heads/upper:*) touch "$FIXTURE_ROOT/push-entered"; exec sleep 130;; esac
    fi
    if [ "$1" = fetch ] && [ -e "$FIXTURE_ROOT/kill-fetch" ]; then kill -TERM $$; fi
    if [ "$1" = fetch ] && [ -e "$FIXTURE_ROOT/slow-fetch" ]; then exec sleep 130; fi
    if [ "$1" = fetch ] && [ -e "$FIXTURE_ROOT/reject-fetch" ]; then cat "$FIXTURE_ROOT/reject-fetch" >&2; exit 7; fi
    export GIT_CONFIG_GLOBAL="$FIXTURE_ROOT/transport"
    ;;
esac
exec /usr/bin/git "$@"
`,
      { mode: 0o755 },
    );
    server.listen(root + "/api");
    await once(server, "listening");
    const row = (number, ref, sha, fields = {}) => ({
      number,
      head: { ref, sha },
      ...fields,
    });
    const regular = [row(701, "lower", lower), row(702, "upper", upper)];
    const head = (ref) => git(bare, "rev-parse", "refs/heads/" + ref);
    review.setScenario("open");
    await withServer(
      binary,
      base,
      async (db, _get, session) => {
        const c = await connect(session);
        try {
          assert.equal(
            (
              await c.call("projects.mutate", {
                type: "project.create",
                commandId: "create",
                projectId: "p",
                title: "repo",
                workspaceRoot: repo,
              })
            )._tag,
            "Success",
          );
          const run = async (label, options = {}) => {
            scenario = options;
            const layers = options.layers ?? regular;
            for (const [ref, sha] of Object.entries({
              main,
              lower,
              upper,
              middle,
              tip,
              ...options.refs,
            }))
              git(bare, "update-ref", "refs/heads/" + ref, sha);
            await writeFile(log, "");
            await writeFile(root + "/scratch", "");
            await writeFile(root + "/auth-source", "");
            actions.setState({
              stack: true,
              layers,
              permission: options.lightPermission ?? "WRITE",
              update: true,
            });
            calls = [];
            const fields = {
              projectId: "p",
              host: "github.com",
              repository: "Org/Repo",
              number: layers.at(-1).number,
              action: "update-branch",
              updateMethod: "rebase",
              stackNumber: 50,
              replyWithSummary: true,
              expectedStackHeads: layers
                .filter((x) => !x.merged_at)
                .map((x) => ({ number: x.number, headSha: x.head.sha })),
              ...options.input,
            };
            let result;
            if (options.cancelPush) {
              const marker = root + "/block-push";
              await writeFile(marker, "");
              try {
                const stream = c.stream("pullRequests.runAction", fields);
                await until(
                  () => existsSync(root + "/push-entered"),
                  "upper push",
                );
                stream.stop();
                result = await until(() => stream.exit(), "interrupted rebase");
                result = {
                  _tag: result._tag,
                  cause: result.cause.map((c) => c._tag),
                };
              } finally {
                await rm(marker, { force: true });
              }
            } else
              result = await c.call(
                "pullRequests.runAction",
                fields,
                options.slow ? 145000 : 8000,
              );
            const scratch = (await readFile(root + "/scratch", "utf8")).trim();
            for (const dir of new Set(scratch.split("\n").filter(Boolean)))
              await assert.rejects(access(dir), { code: "ENOENT" });
            const pathFree = JSON.parse(
              JSON.stringify(result)
                .replaceAll(root, "<fixture>")
                .replace(
                  /t3-stack-rebase-[a-zA-Z0-9]+/g,
                  "t3-stack-rebase-<random>",
                ),
            );
            const commands = (await readFile(log, "utf8"))
              .split("\n")
              .filter(Boolean);
            const credentials = [
              ...new Set(
                (await readFile(root + "/auth-source", "utf8"))
                  .trim()
                  .split("\n")
                  .filter(Boolean),
              ),
            ];
            seen[label] = {
              result: pathFree,
              calls,
              commands,
              credentials,
              heads: ["main", "lower", "upper", "middle", "tip"].map(head),
            };
            return result;
          };
          await run("cannot write", { permission: "READ" });
          await run("middle target", { input: { number: 701 } });
          await run("stale heads", {
            input: {
              expectedStackHeads: [
                { number: 701, headSha: upper },
                { number: 702, headSha: upper },
              ],
            },
          });
          await run("missing heads", {
            input: { expectedStackHeads: undefined },
          });
          await run("closed layer", {
            layers: [{ ...regular[0], state: "closed" }, regular[1]],
          });
          await run("all merged", {
            layers: regular.map((v) => ({ ...v, merged_at: "2026-01-01" })),
          });
          await run("later permission denied", {
            access: {
              702: {
                maintainerCanModify: false,
                headRepository: { viewerPermission: "READ" },
              },
            },
          });
          await run("deleted fork", {
            access: {
              702: { maintainerCanModify: true, headRepository: null },
            },
          });
          await run("missing permission field", {
            access: { 702: { maintainerCanModify: true, headRepository: {} } },
          });
          await run("access query failed", {
            graphFail: {
              errors: [{ message: "access refused", type: "FORBIDDEN" }],
            },
          });
          for (const [label, type, alias] of [
            ["access partial", "FORBIDDEN", "_1_repository"],
            ["first layer not found", "NOT_FOUND", "_0_repository"],
            ["unrelated alias", "FORBIDDEN", "absent"],
          ])
            await run(label, {
              partial: {
                errors: [
                  { message: "no branch", type, path: [alias, "pullRequest"] },
                ],
              },
            });
          const longStack = Array.from({ length: 14 }, (_, i) =>
            row(800 + i, "level-" + i, upper),
          );
          await run("permission across fourteen layers", {
            layers: longStack,
            access: { 813: null },
          });
          const ok = await run("rebase and update draft", {
            layers: [{ ...regular[0], draft: true }, regular[1]],
            access: {
              702: {
                headRepository: { viewerPermission: "READ" },
                maintainerCanModify: true,
              },
            },
          });
          assert.equal(ok._tag, "Success", JSON.stringify(ok));
          assert.equal(git(bare, "rev-parse", "lower^"), main);
          assert.equal(git(bare, "rev-parse", "upper^"), head("lower"));
          assert.equal(
            git(bare, "show", "-s", "--format=%cn <%ce>", "upper"),
            "T3 Code <noreply@t3.codes>",
          );
          await run("already based", {
            refs: { main: common },
            permission: null,
            access: {
              702: {
                headRepository: { viewerPermission: null },
                maintainerCanModify: false,
              },
            },
          });
          assert.equal(head("upper"), upper);
          assert.equal(head("lower"), lower);
          const conflicts = await run("conflict on second layer", {
            refs: { main: conflict },
          });
          assert.equal(conflicts._tag, "Failure");
          assert.equal(head("upper"), upper);
          assert.notEqual(head("lower"), lower);
          const lease = await run("concurrent push wins", {
            refs: { upper: newer },
          });
          assert.equal(lease._tag, "Failure");
          assert.equal(head("upper"), newer);
          assert.notEqual(head("lower"), lower);
          await run("missing source branch", {
            layers: [regular[0], row(702, "absent", upper)],
          });
          for (const [label, stderr] of [
            ["auth", "authentication failed"],
            ["limit", "api rate limit exceeded"],
            [
              "lock",
              "fatal: Unable to create '/tmp/test/index.lock': File exists.",
            ],
          ]) {
            await writeFile(root + "/reject-fetch", stderr + "\n");
            try {
              await run("fetch " + label);
            } finally {
              await rm(root + "/reject-fetch");
            }
          }
          await writeFile(root + "/kill-fetch", "");
          try {
            await run("fetch killed");
          } finally {
            await rm(root + "/kill-fetch");
          }
          if (process.env.T3GO_SLOW_STACK_REBASE === "1") {
            await writeFile(root + "/slow-fetch", "");
            const start = Date.now();
            try {
              const result = await run("fetch timeout", { slow: true });
              assert.equal(result._tag, "Failure");
              assert.ok(Date.now() - start >= 120000);
            } finally {
              await rm(root + "/slow-fetch");
            }
          }
          await rename(env.TMPDIR, env.TMPDIR + "-backup");
          try {
            await writeFile(env.TMPDIR, "file");
            await run("scratch directory unavailable");
          } finally {
            await rm(env.TMPDIR, { force: true });
            await rename(env.TMPDIR + "-backup", env.TMPDIR);
          }
          await run("rebase interrupted", { cancelPush: true });
          assert.equal(head("upper"), upper);
          assert.notEqual(head("lower"), lower);
          const setToken = async (t) =>
            assert.equal(
              (
                await c.call("server.updateSettings", {
                  patch: {
                    sourceControlHosts: {
                      github: { tokens: { "github.com": t } },
                    },
                  },
                })
              )._tag,
              "Success",
            );
          for (const pinned of [true, false]) {
            await setToken("personal");
            await run("credential changes " + pinned, {
              onAccess: () => setToken("next"),
              input: pinned ? { expectedAccountId: "1" } : {},
            });
          }
          await setToken("personal");
          await run("squashed parent", {
            refs: { main: squash },
            layers: [
              { ...regular[0], merged_at: "2026-01-01" },
              row(703, "middle", middle),
              row(704, "tip", tip),
            ],
          });
          assert.equal(git(bare, "rev-parse", "middle^"), squash);
          assert.equal(git(bare, "rev-parse", "tip^"), head("middle"));
          assert.equal(git(repo, "status", "--porcelain"), "?? pending-edit");
          assert.equal(
            await readFile(repo + "/pending-edit", "utf8"),
            "uncommitted content",
          );
          const scopes = db
            .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
            .get().scopes;
          try {
            db.prepare("UPDATE auth_sessions SET scopes=?").run(
              JSON.stringify(["orchestration:read"]),
            );
            seen["read only session"] = await firstFrame(
              session,
              "pullRequests.runAction",
              {
                projectId: "p",
                host: "github.com",
                repository: "Org/Repo",
                number: 702,
                action: "update-branch",
                updateMethod: "rebase",
                stackNumber: 50,
                expectedStackHeads: [],
              },
            );
            assert.equal(seen["read only session"]._tag, "Failure");
          } finally {
            db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
          }
        } finally {
          c.close();
        }
      },
      env,
    );
    return seen;
  } finally {
    server.closeAllConnections();
    if (server.listening) await new Promise((done) => server.close(done));
    await rm(root, { recursive: true, force: true });
  }
}

const [reference, native] = process.argv.slice(2).map((v) => resolve(v));
const baseline = await exercise(reference),
  actual = await exercise(native);
for (const key of Object.keys(baseline))
  assert.deepEqual(actual[key], baseline[key], key);
console.log(
  Object.keys(baseline).length +
    " GitHub cascade rebases matched RPC, GitHub requests, Git commands and remote commits.",
);
