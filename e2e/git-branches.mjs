// Compare the paired RPC responses and the repository that Git actually wrote.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  mkdtemp,
  mkdir,
  readFile,
  realpath,
  rm,
  symlink,
  writeFile,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { at, thread, runRow } from "./thread-fixture.mjs";

// Both macOS servers and the fixture use the same system Git.
if (process.platform === "darwin")
  process.env.PATH = "/usr/bin:/bin:" + process.env.PATH;

async function exercise(binary) {
  const dir = await realpath(
    await mkdtemp(path.join(os.tmpdir(), "t3go-refs-")),
  );
  const cwd = path.join(dir, "repo"),
    base = path.join(dir, "server");
  const secondary = path.join(dir, "linked"),
    alias = path.join(dir, "alias");
  const git = (...args) =>
    execFileSync("git", ["-C", cwd, ...args], {
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
    }).trimEnd();
  const results = [];
  const capture = (label, value) =>
    results.push([
      label,
      JSON.parse(JSON.stringify(value).replaceAll(dir, "<fixture>")),
    ]);
  Object.assign(process.env, {
    GIT_CONFIG_GLOBAL: path.join(dir, "gitconfig"),
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_AUTHOR_DATE: "2002-03-04T12:00:00Z",
    GIT_COMMITTER_DATE: "2002-03-04T12:00:00Z",
    GIT_ALLOW_PROTOCOL: "file",
  });
  try {
    await mkdir(base);
    await mkdir(cwd);
    await mkdir(path.join(cwd, "nested"));
    await symlink(cwd, alias, "dir");
    await writeFile(
      process.env.GIT_CONFIG_GLOBAL,
      "[init]\n defaultBranch = main\n[user]\n name = Sample\n email = sample@localhost\n",
    );
    await withServer(binary, base, async (db, _, conn) => {
      const call = (method, p = {}) =>
        firstFrame(conn, "vcs." + method, { cwd, ...p });
      const check = async (method, p = {}, expected = "Success") => {
        const out = await call(method, p);
        assert.equal(out._tag, expected, JSON.stringify({ method, p, out }));
        capture(
          method + " " + JSON.stringify(p).replaceAll(dir, "<fixture>"),
          out,
        );
        return out.value;
      };
      capture(
        "branch before init",
        await firstFrame(conn, "subscribeVcsBranch", { cwd }),
      );
      await check("refreshBranch");
      await check("listRefs");
      await check("createRef", { refName: "topic" }, "Failure");
      await check("init", { kind: "jj" }, "Failure");
      await check("init", { kind: "unknown" }, "Failure");
      await check("init", { kind: "svn" }, "Failure");
      await check("init", { cwd: path.join(cwd, "missing") }, "Failure");
      await check("init");
      await check("init", { kind: "git" });
      capture("initial HEAD", git("symbolic-ref", "HEAD"));
      capture(
        "unborn subscribe",
        await firstFrame(conn, "subscribeVcsBranch", { cwd }),
      );
      await check("listRefs");
      await check("createRef", { refName: "unborn" }, "Failure");
      await writeFile(path.join(cwd, "note"), "initial\n");
      git("add", "note");
      git("commit", "-qm", "initial");
      git("remote", "add", "origin", path.join(dir, "no-server"));
      git("update-ref", "refs/remotes/origin/main", "HEAD");
      git("update-ref", "refs/remotes/origin/feature/remote", "HEAD");
      git(
        "symbolic-ref",
        "refs/remotes/origin/HEAD",
        "refs/remotes/origin/main",
      );
      git("branch", "--set-upstream-to=origin/main", "main");
      await check("createRef", { refName: "new" });
      await check("createRef", { refName: "new" }, "Failure");
      await check("createRef", { refName: "invalid..ref" }, "Failure");
      await check("createRef", { refName: " \tα/\u5de5\u5177\u00a0 " });
      git("worktree", "add", "-qb", "linked", secondary);
      for (const p of [
        {},
        { cwd: alias },
        { cwd: path.join(cwd, "nested") },
        { cwd: secondary },
        { limit: 2 },
        { limit: 2, cursor: 2 },
        { cursor: 100 },
        { refKind: "local" },
        { refKind: "remote" },
        { includeMatchingRemoteRefs: true },
        { query: "Ew" },
        { query: "absent" },
      ])
        await check("listRefs", p);
      for (const p of [
        { limit: -1 },
        { cursor: -1 },
        { refKind: "branch" },
        { includeMatchingRemoteRefs: "always" },
        { query: 45 },
      ])
        await check("listRefs", p, "Failure");
      await check("switchRef", { refName: "linked" }, "Failure");
      await check("switchRef", { refName: "unknown" }, "Failure");
      await check("switchRef", { refName: "origin/feature/remote" });
      capture(
        "created tracking branch",
        git("branch", "--show-current") +
          " " +
          git(
            "for-each-ref",
            "--format=%(upstream)",
            "refs/heads/feature/remote",
          ),
      );
      await check("switchRef", { refName: "main" });
      await check("switchRef", { refName: "origin/feature/remote" });
      await check("switchRef", { refName: "HEAD~0" });
      await check("listRefs", { refresh: true });
      await check("switchRef", { refName: "main" });
      await check("createRef", { refName: "changes", switchRef: true });
      await writeFile(path.join(cwd, "note"), "branch\n");
      git("add", "note");
      git("commit", "-qm", "change");
      await check("switchRef", { refName: "main" });
      await writeFile(path.join(cwd, "note"), "work\n");
      await check("switchRef", { refName: "changes" }, "Failure");
      capture("dirty checkout preserves file", [
        git("branch", "--show-current"),
        await readFile(path.join(cwd, "note"), "utf8"),
      ]);
      git("restore", "note");
      await check("switchRef", { refName: "changes" });
      await check("switchRef", { refName: "-" });
      const pair = await Promise.all([
        call("createRef", { refName: "race" }),
        call("createRef", { refName: "race" }),
      ]);
      assert.deepEqual(pair.map((v) => v._tag).sort(), ["Failure", "Success"]);
      capture(
        "competing create",
        pair.sort((a, b) => a._tag.localeCompare(b._tag)),
      );
      const parallel = await Promise.all(
        Array.from({ length: 4 }, () => call("listRefs")),
      );
      assert(parallel.every((v) => v._tag === "Success"));
      for (const v of parallel) assert.deepEqual(v, parallel[0]);
      capture("parallel list", parallel[0]);
      const ws = await connect(conn);
      try {
        const sub = ws.stream("subscribeVcsBranch", { cwd }, false);
        const mirror = ws.stream("subscribeVcsBranch", { cwd: alias });
        const item = async (stream, index, name) => {
          const state = await until(() => stream.list[index], name);
          capture(name, state);
          return state;
        };
        await item(sub, 0, "first snapshot");
        await item(mirror, 0, "alias snapshot");
        git("switch", "new");
        await item(mirror, 1, "external checkout");
        await check("switchRef", { refName: "main" });
        await item(mirror, 2, "server checkout");
        assert.equal(sub.list.length, 1);
        sub.ack();
        await item(sub, 1, "pending external checkout");
        sub.ack();
        await item(sub, 2, "pending server checkout");
        sub.ack();
        await check("refreshBranch");
        await check("refreshBranch");
        git("checkout", "--detach", "HEAD");
        await item(sub, 3, "detached update");
        sub.ack();
        await item(mirror, 3, "detached alias update");
        git("switch", "main");
        await item(sub, 4, "reattached");
        sub.ack();
        await item(mirror, 4, "alias reattached");
        sub.stop();
        const exit = await until(sub.exit, "interrupted subscription");
        capture(
          "subscription interrupted",
          exit.cause.map((c) => c._tag),
        );
      } finally {
        ws.close();
      }
      const orig = db.prepare("SELECT scopes FROM auth_sessions").get().scopes;
      db.prepare("UPDATE auth_sessions SET scopes=?").run(
        '["orchestration:read"]',
      );
      await check("listRefs");
      await check("init", {}, "Failure");
      await check("switchRef", { refName: "changes" }, "Failure");
      await check("createRef", { refName: "denied" }, "Failure");
      await check("createRef", { refName: "" }, "Failure");
      assert(!git("branch", "--list", "denied"));
      db.prepare("UPDATE auth_sessions SET scopes=?").run('["terminal:read"]');
      await check("listRefs", {}, "Failure");
      await check("refreshBranch", {}, "Failure");
      capture(
        "subscribe denied",
        await firstFrame(conn, "subscribeVcsBranch", { cwd }),
      );
      db.prepare("UPDATE auth_sessions SET scopes=?").run(orig);
      const project = await firstFrame(conn, "projects.mutate", {
        type: "project.create",
        commandId: "add-repo",
        projectId: "p",
        title: "Repo",
        workspaceRoot: path.join(cwd, "nested"),
      });
      assert.equal(project._tag, "Success", JSON.stringify(project));
      thread(db, "busy");
      runRow(db, "busy", "run", 1, "running", at, null);
      await check(
        "switchRef",
        { refName: "changes", cwd: path.join(cwd, "nested") },
        "Failure",
      );
      await check(
        "createRef",
        { refName: "blocked", switchRef: true },
        "Failure",
      );
      assert(!git("branch", "--list", "blocked"));
      await check("createRef", { refName: "allowed" });
      db.prepare(
        "UPDATE orchestration_v2_projection_runs SET status='completed',completed_at=?,payload_json=json_set(payload_json,'$.status','completed','$.completedAt',?)",
      ).run(at, at);
      await check("switchRef", { refName: "changes" });
    });
    await withServer(
      binary,
      base,
      async (_, __, conn) => {
        const out = await firstFrame(conn, "vcs.listRefs", {
          cwd,
          includeMatchingRemoteRefs: true,
        });
        assert.equal(out._tag, "Success");
        assert(out.value.refs.some((r) => r.name === "changes" && r.current));
        const bare = path.join(dir, "bare.git");
        git("init", "--bare", "-q", bare);
        for (const method of [
          "subscribeVcsBranch",
          "vcs.listRefs",
          "vcs.switchRef",
        ]) {
          const frame = await firstFrame(conn, method, {
            cwd: bare,
            refName: "main",
          });
          capture("bare " + method, frame);
        }
        capture("after server restart", out);
        capture(
          "worktree content",
          await readFile(path.join(cwd, "note"), "utf8"),
        );
      },
      {
        GIT_DIR: path.join(dir, "inherited.git"),
        GIT_INDEX_FILE: path.join(dir, "unused-index"),
      },
    );
    return results;
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const [released, native] = process.argv.slice(2);
assert(released && native, "pass the official and Go server executables");
const expected = await exercise(path.resolve(released)),
  actual = await exercise(path.resolve(native));
assert.equal(actual.length, expected.length);
assert.deepEqual(actual, expected);
console.log(
  `${actual.length} Git branch RPC and repository observations matched`,
);
