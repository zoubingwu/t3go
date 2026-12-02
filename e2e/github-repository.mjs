// Compare public RPC responses and all API reads through an isolated GitHub socket.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import http from "node:http";
import { mkdir, mkdtemp, realpath, rm, writeFile } from "node:fs/promises";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

async function exercise(binary) {
  const root = await realpath(await mkdtemp("/tmp/t3-repo-"));
  const base = root + "/data",
    cwd = root + "/repo",
    log = root + "/cli";
  const env = {
    PATH: root + ":/usr/bin:/bin",
    FIX: root,
    GH_TOKEN: "public-fixture",
    GITHUB_TOKEN: "",
    GH_ENTERPRISE_TOKEN: "enterprise-fixture",
    GITHUB_ENTERPRISE_TOKEN: "",
    GH_HOST: "github.enterprise.invalid",
    GH_REPO: "",
    GH_CONFIG_DIR: root + "/gh",
    GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_ALLOW_PROTOCOL: "file",
  };
  const calls = [],
    records = [];
  const repo = {
    full_name: "Canonical/Repo",
    html_url: "https://github.com/Canonical/Repo",
    ssh_url: "git@github.com:Canonical/Repo.git",
  };
  const created = [];
  let data = repo,
    viewer = { login: "Who" },
    status = 200,
    vstatus = 200,
    gate;
  const api = http.createServer(async (req, res) => {
    if (req.method === "POST" && req.url.endsWith("/repos")) {
      const chunks = [];
      for await (const chunk of req) chunks.push(chunk);
      created.push([req.url, JSON.parse(Buffer.concat(chunks))]);
    }
    const isViewer = req.url.endsWith("/user");
    calls.push([
      req.method,
      req.headers.host,
      req.url,
      req.headers.authorization,
    ]);
    if (req.url.endsWith("/Slow")) await gate.promise;
    res.statusCode = isViewer ? vstatus : status;
    res.setHeader("Content-Type", "application/json");
    const reply = isViewer ? viewer : data;
    res.end(typeof reply === "string" ? reply : JSON.stringify(reply));
  });
  const git = (...args) =>
    execFileSync("git", ["-C", cwd, ...args], {
      env: { ...process.env, ...env },
      stdio: "pipe",
      encoding: "utf8",
    });
  try {
    for (const p of [base, cwd]) await mkdir(p);
    git("init", "-q");
    git("remote", "add", "origin", "git@github.com:team/repo.git");
    await writeFile(log, "");
    await writeFile(
      root + "/gh",
      '#!/bin/sh\ncase "$1 $2" in "config get") echo "$FIX/socket";; "auth token") echo "$*" >> "$FIX/cli"; exit 1;; *) exit 1;; esac\n',
      { mode: 0o755 },
    );
    api.listen(root + "/socket");
    await once(api, "listening");
    const method = "sourceControl.lookupRepository";
    const run = async (auth, label, payload) => {
      const start = calls.length;
      const out = await firstFrame(auth, method, payload);
      records.push([
        label,
        JSON.parse(
          JSON.stringify([out, calls.slice(start)]).replaceAll(
            root,
            "<fixture>",
          ),
        ),
      ]);
      return out;
    };
    const lookup = (auth, label, repository, extra = {}) =>
      run(auth, label, { provider: "github", repository, cwd, ...extra });
    await withServer(
      binary,
      base,
      async (db, url, auth) => {
        for (const [label, p] of Object.entries({
          empty: {},
          noName: { provider: "github" },
          blank: { provider: "github", repository: " " },
          nullCwd: { provider: "github", repository: "Org/Repo", cwd: null },
          unknown: { provider: "unknown", repository: "Repo" },
        }))
          await run(auth, label, p);
        for (const ref of [
          "Org/Repo",
          "Org/Repo.GIT",
          "  A/Project  ",
          "Repo.git",
          "https://github.com/Org/New.git?query",
          "github.enterprise.invalid/Org/Two",
          "wrong/path/has/four",
          "space repo",
          "A/one two",
          "/",
        ])
          await lookup(auth, "selector " + ref, ref);
        await run(auth, "default cwd", {
          provider: "github",
          repository: "Repo",
        });
        git(
          "remote",
          "set-url",
          "origin",
          "git@github.enterprise.invalid:org/repo.git",
        );
        await lookup(auth, "enterprise checkout", "Own");
        git("remote", "set-url", "origin", "git@github.com-home:org/repo.git");
        await lookup(auth, "SSH alias checkout", "Own");
        for (const [label, code, json] of [
          ["missing", 404, {}],
          ["denied", 403, { message: "denied" }],
          ["auth", 401, {}],
          ["rate limited", 429, {}],
          ["server error", 503, {}],
          ["bad response", 200, "bad json"],
          ["missing field", 200, {}],
          ["invalid URL type", 200, { ...repo, html_url: 123 }],
          ["blank field", 200, { ...repo, full_name: " " }],
        ]) {
          status = code;
          data = json;
          await lookup(auth, label, "Org/Repo");
        }
        status = 200;
        data = repo;
        for (const [label, code, json] of [
          ["viewer hidden", 404, {}],
          ["bad viewer", 200, {}],
          ["viewer invalid JSON", 200, "bad"],
          ["viewer blank login", 200, { login: " " }],
        ]) {
          vstatus = code;
          viewer = json;
          await lookup(auth, label, "Repo");
        }
        vstatus = 200;
        viewer = { login: "Who" };
        const original = db
          .prepare("SELECT scopes FROM auth_sessions")
          .get().scopes;
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["orchestration:read"]',
        );
        await lookup(auth, "read-only credentials", "Org/Repo");
        const denied = await firstFrame(
          auth,
          "sourceControl.publishRepository",
          {
            provider: "github",
            repository: "Repo",
            visibility: "private",
            cwd,
          },
        );
        assert.equal(denied._tag, "Failure");
        assert.equal(created.length, 0);
        records.push(["publish requires source control write access", denied]);
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["source-control:write"]',
        );
        await lookup(auth, "missing read scope", "Org/Repo");
        db.prepare("UPDATE auth_sessions SET scopes=?").run(original);
        const ws = await connect(auth);
        gate = Promise.withResolvers();
        try {
          const slow = ws.stream(method, {
            provider: "github",
            repository: "Org/Slow",
            cwd,
          });
          await until(
            () => calls.some((x) => x[2].endsWith("/Slow")),
            "slow repository lookup",
          );
          const concurrent = await ws.call(method, {
            provider: "github",
            repository: "Org/Fast",
            cwd,
          });
          assert.equal(concurrent._tag, "Success");
          records.push(["same socket second lookup", concurrent]);
          await lookup(auth, "other client while first is blocked", "Org/Fast");
          slow.stop();
          await until(slow.exit, "cancelled repository lookup");
        } finally {
          gate.resolve();
          ws.close();
        }
      },
      env,
    );
    await withServer(
      binary,
      base,
      async (db, url, auth) => {
        await lookup(auth, "restart and GH_REPO selects enterprise", "Repo");
        const publish = (repository, visibility, fields) =>
          firstFrame(auth, "sourceControl.publishRepository", {
            cwd,
            provider: "github",
            repository,
            visibility,
            ...fields,
          });
        const bare = root + "/published.git";
        git("init", "--bare", "-q", bare);
        git("symbolic-ref", "HEAD", "refs/heads/topic");
        const empty = await publish("Repo", "private", {});
        assert.equal(empty._tag, "Success", JSON.stringify(empty));
        assert.equal(empty.value.status, "remote_added");
        assert.equal(empty.value.branch, "topic");
        assert.equal(empty.value.remoteName, "origin-1");
        assert.equal(git("config", "remote.origin-1.url").trim(), repo.ssh_url);
        assert.ok(created.at(-1)[0].endsWith("/user/repos"));
        assert.deepEqual(created.at(-1)[1], { name: "Repo", private: true });
        records.push(["publish empty repository", empty]);
        git("remote", "remove", "origin-1");
        git(
          "-c",
          "user.name=Fixture",
          "-c",
          "user.email=git@example.invalid",
          "commit",
          "--allow-empty",
          "-qm",
          "First commit",
        );
        git("config", "url.file://" + bare + ".pushInsteadOf", repo.html_url);
        const pushed = await publish("Canonical/Repo", "public", {
          remoteName: "published",
          protocol: "https",
        });
        assert.equal(pushed._tag, "Success", JSON.stringify(pushed));
        assert.equal(pushed.value.status, "pushed");
        assert.equal(pushed.value.remoteUrl, repo.html_url);
        assert.equal(
          git("--git-dir=" + bare, "rev-parse", "refs/heads/topic").trim(),
          git("rev-parse", "HEAD").trim(),
        );
        assert.equal(git("config", "branch.topic.remote").trim(), "published");
        assert.equal(
          git("config", "branch.topic.merge").trim(),
          "refs/heads/topic",
        );
        assert.ok(created.at(-1)[0].endsWith("/orgs/Canonical/repos"));
        assert.deepEqual(created.at(-1)[1], { name: "Repo", private: false });
        records.push(["publish committed repository", pushed, created]);
      },
      { ...env, GH_REPO: "github.enterprise.invalid/Other/Base" },
    );
    await writeFile(
      base + "/userdata/settings.json",
      JSON.stringify({
        sourceControlHosts: {
          github: {
            hosts: { "github.com": { enabled: false } },
            tokens: { "github.enterprise.invalid": "saved-fixture" },
          },
        },
      }),
    );
    await withServer(
      binary,
      base,
      async (db, url, auth) => {
        await lookup(auth, "disabled host", "https://github.com/Example/Repo");
        await lookup(
          auth,
          "saved host credential",
          "https://github.enterprise.invalid/Org/Repo",
        );
        await lookup(
          auth,
          "signed out on a different host",
          "https://github.other.invalid/One/Repo",
        );
      },
      { ...env, GH_TOKEN: "", GH_ENTERPRISE_TOKEN: "" },
    );
    return records;
  } finally {
    gate?.resolve();
    if (api.listening) {
      api.close();
      await once(api, "close");
    }
    await rm(root, { recursive: true, force: true });
  }
}
const [a, b] = process.argv.slice(2).map((x) => path.resolve(x));
const expected = await exercise(a);
const actual = await exercise(b);
assert.equal(actual.length, expected.length);
for (let i = 0; i < actual.length; i++)
  assert.deepEqual(actual[i], expected[i], expected[i][0]);
console.log(
  expected.length +
    " GitHub repository lookup and publication scenarios matched",
);
