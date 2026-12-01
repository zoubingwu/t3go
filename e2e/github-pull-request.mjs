// Compare authenticated RPC exits and what the releases send to a GitHub API on a local socket.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import {
  mkdtemp,
  mkdir,
  readFile,
  rename,
  realpath,
  rm,
  writeFile,
} from "node:fs/promises";
import http from "node:http";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

const pr = {
  number: 8,
  title: " Title ",
  url: "https://github.com/Test/Repo/pull/8",
  baseRefName: " main ",
  headRefName: " topic ",
  headRefOid: "abcd",
  state: "OPEN",
  isDraft: false,
  mergedAt: null,
  closedAt: null,
  updatedAt: "2024-07-01T10:00:00Z",
  isCrossRepository: false,
  headRepository: null,
  headRepositoryOwner: null,
};
const rest = {
  number: 8,
  title: pr.title,
  html_url: pr.url,
  base: { ref: "main", repo: { full_name: "Test/Repo" } },
  head: {
    ref: "topic",
    sha: "abcd",
    repo: {
      name: "Repo",
      full_name: "Test/Repo",
      owner: { login: "Test", type: "User" },
    },
  },
  state: "open",
  merged_at: null,
  closed_at: null,
  updated_at: pr.updatedAt,
};

async function exercise(binary) {
  const d = await realpath(await mkdtemp("/tmp/t3gh-")),
    base = d + "/server",
    cwd = d + "/repo",
    log = d + "/cli";
  await mkdir(base);
  await mkdir(cwd);
  const env = {
    PATH: d + ":/usr/bin:/bin",
    FIX: d,
    GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_ALLOW_PROTOCOL: "file",
    GH_TOKEN: "public-test",
    GITHUB_TOKEN: "",
    GH_HOST: "github.enterprise.invalid",
    GH_ENTERPRISE_TOKEN: "enterprise-test",
    GITHUB_ENTERPRISE_TOKEN: "",
    GH_REPO: "",
    GH_CONFIG_DIR: d + "/gh-home",
    XDG_CONFIG_HOME: d,
  };
  const git = (...args) =>
    execFileSync("git", ["-C", cwd, ...args], {
      env: { ...process.env, ...env },
      stdio: "pipe",
      encoding: "utf8",
    });
  git("init", "-q");
  git("remote", "add", "origin", "git@github.com:Example/Repo.git");
  await writeFile(log, "");
  await writeFile(
    d + "/gh",
    `#!/bin/sh
case "$1 $2" in
  'config get') echo "$FIX/socket";;
  'auth token') printf '%s|%s|%s|%s\\n' "$*" "$GH_ENTERPRISE_TOKEN" "$GITHUB_ENTERPRISE_TOKEN" "$GH_DEBUG" >> "$FIX/cli"
    case "$4:$6" in github.slow.invalid:*) if [ -e "$FIX/retry" ]; then echo retry-fixture; else exec sleep 30; fi;; github.cli.invalid:wrong) exit 1;; github.cli.invalid:*) echo cli-fixture;; *) exit 1;; esac;;
  *) exit 1;;
esac
`,
    { mode: 0o755 },
  );
  const exchanges = [],
    observations = [];
  let mode = "ok",
    gate,
    peak = 0,
    active = 0;
  const api = http.createServer(async (req, res) => {
    res.setHeader("Content-Type", "application/json");
    let raw = "";
    for await (const chunk of req) raw += chunk;
    const body = raw ? JSON.parse(raw) : null;
    exchanges.push({
      host: req.headers.host,
      path: req.url,
      auth: req.headers.authorization,
      agent: req.headers["user-agent"],
      version: req.headers["x-github-api-version"],
      accept: req.headers.accept,
      method: req.method,
      body,
    });
    const send = (v) => res.end(JSON.stringify(v));
    if (mode === "held") {
      active++;
      peak = Math.max(peak, active);
      await gate.promise;
      active--;
    }
    if (mode === "redirect" && req.url !== "/after") {
      res.writeHead(302, { location: "https://api.different.invalid/after" });
      res.end();
      return;
    }
    if (mode === "rest-invalid") {
      send({ unexpected: true });
      return;
    }
    if (mode === "rest-error") {
      res.writeHead(422);
      send({
        message: "Validation failed",
        errors: [
          "missing",
          { field: "head", code: "invalid" },
          { message: "try again" },
        ],
      });
      return;
    }
    if (mode === "invalidjson") {
      res.end("x");
      return;
    }
    if (mode === "wrong-mime") {
      res.setHeader("Content-Type", "text/html");
      send({ data: {} });
      return;
    }
    if (mode.startsWith("http")) {
      res.writeHead(Number(mode.slice(4)));
      send({ message: "failed" });
      return;
    }
    if (mode === "quota") {
      send({ errors: [{ type: "RATE_LIMITED", message: "quota exceeded" }] });
      return;
    }
    if (mode === "error" || mode === "deep") {
      send({
        errors: [
          {
            type: "NOT_FOUND",
            message: "Gone",
            path:
              mode === "deep"
                ? ["repository", "pullRequest", "title"]
                : ["repository", "pullRequest"],
          },
        ],
      });
      return;
    }
    if (req.method === "GET") {
      const all = req.url.includes("state=all");
      send(
        mode === "no-head" || (mode === "closed" && !all)
          ? []
          : [
              {},
              {
                ...rest,
                ...(mode === "closed"
                  ? { state: "closed", merged_at: "2024-02-03" }
                  : {}),
              },
            ],
      );
      return;
    }
    if (body.operationName === "PullRequestsByHead") {
      const data = {},
        errors = [];
      for (const [k, branch] of Object.entries(body.variables)) {
        if (!k.endsWith("_head")) continue;
        const prefix = k.slice(0, -4),
          open = body.variables[prefix + "states"].length === 1;
        if (mode === "partial" && branch === "invisible") {
          data[prefix + "repository"] = null;
          errors.push({
            type: "NOT_FOUND",
            message: "Not visible",
            path: [prefix + "repository"],
          });
          continue;
        }
        data[prefix + "repository"] =
          mode === "no-repo"
            ? null
            : {
                pullRequests: {
                  nodes:
                    mode === "null-nodes"
                      ? null
                      : mode === "no-head" || (mode === "closed" && open)
                        ? []
                        : [
                            {},
                            null,
                            {
                              ...pr,
                              headRefName: branch,
                              ...(mode === "closed" ? { state: "CLOSED" } : {}),
                            },
                          ],
                },
              };
      }
      send(errors.length ? { data, errors } : { data });
      return;
    }
    const node =
      mode === "empty"
        ? null
        : mode === "malformed"
          ? {}
          : mode === "bad-date"
            ? { ...pr, updatedAt: "yesterday?" }
            : mode === "blank"
              ? { ...pr, title: " " }
              : mode === "merged"
                ? { ...pr, state: "CLOSED", mergedAt: "2024-04-01T00:00:00Z" }
                : pr;
    send({
      data: { repository: mode === "no-repo" ? null : { pullRequest: node } },
    });
  });
  const record = (label, out) =>
    observations.push([
      label,
      JSON.parse(JSON.stringify(out).replaceAll(d, "<fixture>")),
    ]);
  try {
    api.listen(d + "/socket");
    await once(api, "listening");
    const invoke = async (db, _http, auth) => {
      const check = async (
        label,
        ref = "8",
        scenario = "ok",
        expected = "Success",
      ) => {
        mode = scenario;
        const n = exchanges.length;
        const out = await firstFrame(auth, "git.resolvePullRequest", {
          cwd,
          reference: ref,
        });
        assert.equal(out._tag, expected, JSON.stringify([label, out]));
        record(label, out);
        record(label + " network", exchanges.slice(n));
        return out.value?.pullRequest;
      };
      await check("number", "#8");
      for (const ref of ["2147483648", "9".repeat(400)])
        await check("number outside Int32 " + ref.length, ref, "ok", "Failure");
      await check("maximum positive Int32", "2147483647");
      await check(
        "explicit URL",
        "https://github.com/Other/Selected/pull/42/files?tab=1",
      );
      git("remote", "add", "upstream", "https://github.com/Base/Up.git");
      await check("upstream wins");
      git("config", "remote.origin.gh-resolved", "base");
      await check("marked default");
      git("config", "remote.origin.gh-resolved", "Marked/Repo");
      await check("named base");
      await check(
        "enterprise credential",
        "https://github.enterprise.invalid/ORG/repo/pull/8",
      );
      await check(
        "GHE cloud credential",
        "https://box.ghe.com/org/repo/pull/8",
      );
      await check(
        "unrelated host",
        "https://other.invalid/org/repo/pull/8",
        "ok",
        "Failure",
      );
      await check(
        "no CLI login cached",
        "https://other.invalid/org/repo/pull/9",
        "ok",
        "Failure",
      );
      await check(
        "CLI host credential",
        "https://github.cli.invalid/org/repo/pull/8",
      );
      await check(
        "CLI success cached",
        "https://github.cli.invalid/org/repo/pull/9",
      );
      await check(
        "CLI credential refused",
        "https://github.cli.invalid/org/repo/pull/9",
        "http401",
        "Failure",
      );
      await check(
        "CLI credential reloaded",
        "https://github.cli.invalid/org/repo/pull/9",
      );
      for (const scenario of [
        "empty",
        "no-repo",
        "malformed",
        "bad-date",
        "blank",
        "error",
        "deep",
        "http401",
        "http403",
        "http404",
        "http503",
        "invalidjson",
        "wrong-mime",
        "http429",
        "quota",
      ]) {
        await check("number " + scenario, "8", scenario, "Failure");
      }
      assert.equal((await check("merged", "8", "merged")).state, "merged");
      for (const ref of ["feature/one", "Owner:topic"]) {
        await check("open " + ref, ref);
        await check("closed " + ref, ref, "closed");
        await check("absent " + ref, ref, "no-head", "Failure");
      }
      await check("head without repository", "topic", "no-repo", "Failure");
      await check("null node list", "topic", "null-nodes", "Failure");
      await check("fork branch special characters", "Owner:q+?~*");
      await check("redirect fork lookup", "Owner:main", "redirect");
      assert.equal(exchanges.at(-1).host, "api.different.invalid");
      assert.equal(exchanges.at(-1).auth, undefined);
      await check("redirect numbered lookup", "8", "redirect", "Failure");
      for (const scenario of [
        "rest-error",
        "rest-invalid",
        "invalidjson",
        "http403",
        "http404",
      ]) {
        await check("REST " + scenario, "Owner:main", scenario, "Failure");
      }
      mode = "ok";
      const ws = await connect(auth);
      try {
        const before = exchanges.length;
        const responses = await Promise.all(
          ["alpha", "beta", "gamma"].map((reference) =>
            ws.call("git.resolvePullRequest", { cwd, reference }),
          ),
        );
        assert(responses.every((r) => r._tag === "Success"));
        record("concurrent results", responses);
        const calls = exchanges.slice(before);
        assert.equal(calls.length, 1, "expected one batched document");
        const query = calls[0].body;
        const heads = Object.entries(query.variables)
          .filter(([k]) => k.endsWith("_head"))
          .map(([, v]) => v)
          .sort();
        record("batch document", { query: query.query, heads });
        mode = "partial";
        const mixed = await Promise.all(
          ["present", "invisible"].map((reference) =>
            ws.call("git.resolvePullRequest", { cwd, reference }),
          ),
        );
        assert.equal(mixed[0]._tag, "Success");
        assert.equal(mixed[1]._tag, "Failure");
        record("batch with inaccessible repository", mixed);
        gate = Promise.withResolvers();
        mode = "held";
        const numbered = Array.from({ length: 12 }, (_, i) =>
          ws.call("git.resolvePullRequest", { cwd, reference: String(21 + i) }),
        );
        try {
          await until(() => active >= 8, "eight API reads");
          await new Promise((r) => setTimeout(r, 100));
        } finally {
          gate.resolve();
        }
        const done = await Promise.all(numbered);
        assert.equal(peak, 8);
        assert(done.every((x) => x._tag === "Success"));
        record("numbered concurrency", { peak, completed: done.length });
      } finally {
        ws.close();
      }
      db.prepare("UPDATE auth_sessions SET scopes=?").run(
        '["filesystem:read"]',
      );
      await check("denied", "8", "ok", "Failure");
    };
    await withServer(binary, base, invoke, env);
    await writeFile(
      path.join(base, "userdata", "settings.json"),
      JSON.stringify({
        sourceControlHosts: {
          github: {
            hosts: {
              "github.com": { enabled: false },
              "github.cli.invalid": { enabled: true, account: "wrong" },
            },
            tokens: { "github.enterprise.invalid": "settings-fixture" },
          },
        },
      }),
    );
    await withServer(
      binary,
      base,
      async (db, _http, auth) => {
        for (const [label, ref, expected] of [
          ["disabled", "8", "Failure"],
          ["saved", "https://github.enterprise.invalid/x/y/pull/9", "Success"],
          [
            "fallback account",
            "https://github.cli.invalid/r/p/pull/2",
            "Success",
          ],
        ]) {
          const start = exchanges.length;
          const out = await firstFrame(auth, "git.resolvePullRequest", {
            cwd,
            reference: ref,
          });
          assert.equal(out._tag, expected, JSON.stringify([label, out]));
          record(label, out);
          record(label + " network", exchanges.slice(start));
        }
      },
      env,
    );
    await withServer(
      binary,
      base,
      async (db, http, auth) => {
        const n = exchanges.length;
        const out = await firstFrame(auth, "git.resolvePullRequest", {
          cwd,
          reference: "#11",
        });
        assert.equal(out._tag, "Success", JSON.stringify(out));
        record("GH_REPO override", out);
        record("override network", exchanges.slice(n));
      },
      {
        ...env,
        GH_REPO: "https://github.enterprise.invalid/Env/Selected.git?hello=1",
      },
    );
    await withServer(
      binary,
      base,
      async (db, http, auth) => {
        const ws = await connect(auth);
        try {
          const payload = {
            cwd,
            reference: "https://github.slow.invalid/x/y/pull/8",
          };
          const pending = ws.stream("git.resolvePullRequest", payload);
          const exit = await until(pending.exit, "gh credential deadline");
          assert.equal(exit._tag, "Failure");
          record("credential timeout", exit);
          await writeFile(d + "/retry", "yes");
          const recovery = await ws.call("git.resolvePullRequest", payload);
          assert.equal(recovery._tag, "Success");
          record("timeout retry", recovery);
          await rename(d + "/gh", d + "/disabled");
          const missing = await ws.call("git.resolvePullRequest", {
            cwd,
            reference: "https://github.missing.invalid/x/y/pull/3",
          });
          assert.equal(missing._tag, "Failure");
          record("CLI missing", missing);
        } finally {
          ws.close();
        }
      },
      env,
    );
    const cli = (await readFile(log, "utf8"))
      .trim()
      .split("\n")
      .filter((x) => x.includes("token --hostname"));
    assert(cli.every((x) => x.endsWith("|||")));
    record("credential CLI calls", cli);
    assert(exchanges.some((x) => x.auth === "Bearer settings-fixture"));
    assert(
      exchanges.some(
        (x) => x.auth === "Bearer enterprise-test" && x.path === "/api/graphql",
      ),
    );
    assert(
      exchanges.every(
        (x) =>
          x.auth !== "Bearer enterprise-test" ||
          x.host === "github.enterprise.invalid",
      ),
    );
    return observations;
  } finally {
    api.closeAllConnections();
    await new Promise((r) => api.close(r));
    await rm(d, { recursive: true, force: true });
  }
}

const [off, go] = process.argv.slice(2).map((p) => path.resolve(p));
const expected = await exercise(off),
  actual = await exercise(go);
assert.equal(actual.length, expected.length);
for (let i = 0; i < expected.length; i++)
  assert.deepEqual(actual[i], expected[i], expected[i][0]);
console.log(expected.length + " GitHub RPC and API observations matched");
