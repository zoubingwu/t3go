// Compare complete RPC frames and Git disk state in the same reproducible paths.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  mkdtemp,
  mkdir,
  readFile,
  readdir,
  realpath,
  rm,
  writeFile,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

const bins = process.argv.slice(2).map((p) => path.resolve(p));
assert.equal(bins.length, 2, "supply the official and Go executables");
const root = await realpath(
  await mkdtemp(path.join(os.tmpdir(), "t3go-status-e2e-")),
);
const base = path.join(root, "data"),
  repo = path.join(root, "repo");
const origin = path.join(root, "upstream"),
  peer = path.join(root, "peer");
const streamRepo = path.join(root, "stream"),
  linked = path.join(root, "linked");
if (process.platform === "darwin")
  process.env.PATH = "/usr/bin:/bin:" + process.env.PATH;
Object.assign(process.env, {
  GIT_CONFIG_GLOBAL: path.join(root, "gitconfig"),
  GIT_CONFIG_NOSYSTEM: "1",
  GIT_AUTHOR_DATE: "2007-02-01T07:00:00Z",
  GIT_COMMITTER_DATE: "2007-02-01T07:00:00Z",
  GIT_ALLOW_PROTOCOL: "file",
});
const git = (cwd, ...args) =>
  execFileSync("git", ["-C", cwd, ...args], {
    encoding: "utf8",
    stdio: ["pipe", "pipe", "pipe"],
  }).trimEnd();

async function exercise(bin, baseline) {
  const records = [];
  function record(label, value) {
    if (baseline)
      assert.deepEqual([label, value], baseline[records.length], label);
    records.push([label, value]);
    return value;
  }
  await Promise.all([base, repo, streamRepo].map((p) => mkdir(p)));
  await writeFile(
    process.env.GIT_CONFIG_GLOBAL,
    "[init]\n defaultBranch = main\n[user]\n name = Sample\n email = sample@localhost\n",
  );
  await withServer(bin, base, async (db, _, conn) => {
    const rpc = async (label, method, payload = {}, tag = "Success") => {
      const r = await firstFrame(conn, method, { cwd: repo, ...payload });
      assert.equal(r._tag, tag, JSON.stringify({ label, r }));
      record(label, r);
      return r.value;
    };
    const status = (label, payload = {}) =>
      rpc(label, "vcs.refreshStatus", payload);
    const local = (label, payload) =>
      status(label, { localOnly: true, ...payload });
    const pull = (label, tag) => rpc(label, "vcs.pull", {}, tag);
    await status("outside");
    await pull("outside pull", "Failure");
    git(repo, "init", "-q", "-b", "main");
    await rpc(
      "cache after git init",
      "subscribeVcsStatus",
      { includeRemote: false },
      "snapshot",
    );
    await status("empty repository");
    await pull("no upstream", "Failure");
    await mkdir(path.join(repo, "sub"));
    await writeFile(path.join(repo, "sub", "a b"), "one\ntwo\n");
    await writeFile(path.join(repo, "file"), "first\nsecond\n");
    await local("grouped untracked");
    git(repo, "config", "status.showUntrackedFiles", "no");
    await local("hidden untracked");
    git(repo, "add", ".");
    await local("staged initial files");
    git(repo, "commit", "-qm", "base");
    const main = await local("first commit");
    assert.match(main.refsDigest, /^[0-9a-f]{32}$/);
    git(repo, "tag", "sample");
    assert.notEqual((await local("tag added")).refsDigest, main.refsDigest);
    git(repo, "switch", "-qc", "topic");
    git(repo, "mv", "file", "moved");
    await writeFile(path.join(repo, "sub", "a b"), "three\n");
    await writeFile(path.join(repo, "binary"), Buffer.from([0, 255]));
    const index = path.join(repo, ".git/index");
    const before = await readFile(index);
    await local("edits rename and binary");
    assert.deepEqual(await readFile(index), before);
    await local("from subdirectory", { cwd: path.join(repo, "sub") });
    git(repo, "add", "-A");
    git(repo, "commit", "-qm", "topic");
    await status("ahead of main");
    git(repo, "worktree", "add", "-q", linked, "main");
    await local("linked worktree");
    await local("secondary worktree cwd", { cwd: linked });
    git(repo, "switch", "-q", "--detach");
    await status("detached");
    await pull("detached pull", "Failure");
    git(repo, "worktree", "remove", linked);
    git(repo, "switch", "-q", "main");
    await writeFile(index + ".lock", "");
    await rpc(
      "locked index",
      "vcs.refreshStatus",
      { localOnly: true },
      "Failure",
    );
    await rm(index + ".lock");
    await local("lock released");
    for (const [method, payload] of [
      ["vcs.refreshStatus", { localOnly: 1 }],
      ["subscribeVcsStatus", { includeRemote: "yes" }],
      ["vcs.pull", { cwd: false }],
    ])
      await rpc("invalid " + method, method, payload, "Failure");
    const orig = db.prepare("SELECT scopes FROM auth_sessions").get().scopes;
    db.prepare("UPDATE auth_sessions SET scopes=?").run('["terminal:read"]');
    await rpc("status denied", "vcs.refreshStatus", {}, "Failure");
    await rpc("subscription denied", "subscribeVcsStatus", {}, "Failure");
    db.prepare("UPDATE auth_sessions SET scopes=?").run(
      '["orchestration:read"]',
    );
    await pull("pull denied", "Failure");
    db.prepare("UPDATE auth_sessions SET scopes=?").run(orig);
    git(repo, "remote", "add", "origin", origin);
    for (const host of [
      "git@github.com:team/repo.git",
      "https://gitlab.com/team/repo.git",
      "ssh://git@bitbucket.org/team/repo",
      "http://forgejo.example:3000/team/repo",
      "https://dev.azure.com/org/team/_git/repo",
      "https://git.cafe/a/b",
      "https://origin.cursor.com/a/b",
      "https://source.tanstack.com/a/b",
      "ssh://git@example.org/a/b",
    ]) {
      git(repo, "remote", "set-url", "origin", host);
      await local("provider " + host);
    }
    git(repo, "remote", "set-url", "origin", origin);
    git(root, "init", "--bare", "-q", origin);
    git(repo, "push", "-qu", "origin", "main");
    git(root, "clone", "-q", origin, peer);
    await writeFile(path.join(peer, "remote"), "upstream\n");
    git(peer, "add", "remote");
    git(peer, "commit", "-qm", "upstream");
    git(peer, "push", "-q");
    const newHead = git(peer, "rev-parse", "HEAD");
    const fetchHead = path.join(repo, ".git/FETCH_HEAD");
    await writeFile(fetchHead, "preserve this marker\n");
    const list = (refresh = false) =>
      firstFrame(conn, "vcs.listRefs", {
        cwd: repo,
        refresh,
        refKind: "remote",
        includeMatchingRemoteRefs: true,
      });
    record("cached remote refs", await list());
    git(peer, "push", "-q", "origin", "HEAD:refs/heads/also-new");
    await local("before fetch");
    const remote = await status("after background fetch");
    assert.equal(remote.behindCount, 1);
    record("cached ref list after status fetch", await list());
    const updatedRefs = record(
      "ref refresh after status fetch",
      await list(true),
    );
    assert(
      updatedRefs.value.refs.some(
        (r) => r.name === "origin/also-new" || r.refName === "origin/also-new",
      ),
    );
    assert.equal(git(repo, "rev-parse", "origin/main"), newHead);
    assert.equal(await readFile(fetchHead, "utf8"), "preserve this marker\n");
    assert.deepEqual(
      (await readdir(path.join(repo, ".git/objects"))).filter((n) =>
        n.startsWith("tmp_objdir"),
      ),
      [],
    );
    assert.equal((await pull("pull fast-forward")).status, "pulled");
    assert.equal(git(repo, "rev-parse", "HEAD"), newHead);
    assert.equal((await pull("pull again")).status, "skipped_up_to_date");
    await status("synchronized");
    git(repo, "remote", "set-url", "origin", origin + ".missing");
    await pull("remote unavailable", "Failure");
    git(repo, "remote", "set-url", "origin", origin);
    git(streamRepo, "init", "-q", "-b", "main");
    git(streamRepo, "commit", "--allow-empty", "-qm", "root");
    const sock = await connect(conn);
    try {
      const passive = sock.stream(
        "subscribeVcsStatus",
        { cwd: streamRepo, includeRemote: false },
        false,
      );
      const snap = await until(
        () => passive.list[0],
        "initial passive snapshot",
      );
      record("passive subscription", snap);
      assert.equal(snap.local.branchChanges, undefined);
      const active = sock.stream("subscribeVcsStatus", { cwd: streamRepo });
      record(
        "active subscription",
        await until(() => active.list[0], "detailed subscription"),
      );
      record(
        "initial upstream event",
        await until(
          () => active.list.find((v) => v._tag === "remoteUpdated"),
          "upstream",
        ),
      );
      assert.equal(passive.list.length, 1);
      passive.ack();
      record(
        "passive receives upstream",
        await until(
          () => passive.list.find((v) => v._tag === "remoteUpdated"),
          "passive upstream",
        ),
      );
      git(streamRepo, "switch", "-qc", "next");
      record(
        "external branch change",
        await until(
          () =>
            active.list.find(
              (v) => v._tag === "localUpdated" && v.local.refName === "next",
            ),
          "external checkout",
        ),
      );
      active.stop();
      passive.stop();
      await until(() => active.exit() && passive.exit(), "cancel streams");
    } finally {
      sock.close();
    }
  });
  await withServer(bin, base, async (_db, _, conn) => {
    record(
      "restart",
      await firstFrame(conn, "vcs.refreshStatus", {
        cwd: repo,
        localOnly: true,
      }),
    );
  });
  const clones = [
    "unregistered",
    "enabled",
    "disabled",
    "dirty",
    "archived",
    "deleted",
    "different-branch",
    "diverged",
  ];
  for (const name of clones)
    git(root, "clone", "-q", origin, path.join(root, name));
  const sha = git(peer, "rev-parse", "HEAD");
  await writeFile(path.join(peer, "remote"), "second upstream change\n");
  git(peer, "commit", "-qam", "second");
  git(peer, "push", "-q");
  const target = git(peer, "rev-parse", "HEAD");
  await writeFile(path.join(root, "dirty", "unsaved"), "keep");
  git(
    path.join(root, "different-branch"),
    "switch",
    "-qc",
    "feature",
    "--track",
    "origin/main",
  );
  git(
    path.join(root, "diverged"),
    "commit",
    "--allow-empty",
    "-qm",
    "diverged",
  );
  await withServer(bin, base, async (db) => {
    const date = "2025-01-01T00:00:00.000Z";
    const project = db.prepare(
      "INSERT INTO projection_projects(project_id,title,workspace_root,scripts_json,created_at,updated_at,archived_at,deleted_at) VALUES(?,?,?,'[]',?,?,?,?)",
    );
    for (const name of clones) {
      const cwd = path.join(root, name);
      if (name !== "unregistered")
        project.run(
          name,
          name,
          cwd,
          date,
          date,
          name === "archived" ? date : null,
          name === "deleted" ? date : null,
        );
    }
  });
  await writeFile(
    path.join(base, "userdata", "settings.json"),
    JSON.stringify({
      defaultAutoPull: true,
      projectSettingsOverrides: { disabled: { defaultAutoPull: false } },
    }),
  );
  await withServer(bin, base, async (db, _, conn) => {
    for (const name of ["enabled", "archived"]) {
      await until(
        () => git(path.join(root, name), "rev-parse", "HEAD") === target,
        "startup fast-forward " + name,
      );
    }
    for (const name of clones) {
      const cwd = path.join(root, name);
      const before = git(cwd, "rev-parse", "HEAD");
      const r = record(
        "automatic pull " + name,
        await firstFrame(conn, "vcs.refreshStatus", { cwd }),
      );
      assert.equal(r._tag, "Success");
      const expected = ["enabled", "archived"].includes(name) ? target : before;
      assert.equal(git(cwd, "rev-parse", "HEAD"), expected, name);
      assert.equal(git(cwd, "rev-parse", "origin/main"), target);
    }
    const enabled = path.join(root, "enabled");
    git(enabled, "reset", "--hard", "-q", sha);
    const pulled = record(
      "viewed project auto pull",
      await firstFrame(conn, "vcs.refreshStatus", { cwd: enabled }),
    );
    assert.equal(git(enabled, "rev-parse", "HEAD"), target);
    assert.equal(pulled.value.refsDigest, undefined);
    const cwd = path.join(root, "diverged");
    record(
      "divergent fast-forward rejected",
      await firstFrame(conn, "vcs.pull", { cwd }),
    );
    const all = await Promise.all(
      Array.from({ length: 6 }, () =>
        firstFrame(conn, "vcs.refreshStatus", { cwd: repo }),
      ),
    );
    record("simultaneous refreshes", all);
    assert(all.every((r) => r._tag === "Success"));
    const unborn = path.join(root, "unborn");
    await mkdir(unborn);
    git(unborn, "init", "-q", "-b", "main");
    git(unborn, "remote", "add", "origin", origin);
    git(unborn, "config", "branch.main.remote", "origin");
    git(unborn, "config", "branch.main.merge", "refs/heads/main");
    record(
      "unborn tracking status",
      await firstFrame(conn, "vcs.refreshStatus", { cwd: unborn }),
    );
    const initial = record(
      "unborn pull",
      await firstFrame(conn, "vcs.pull", { cwd: unborn }),
    );
    assert.equal(initial.value.status, "pulled");
    assert.equal(git(unborn, "rev-parse", "HEAD"), target);
    // A lock on a different tracking ref must not prevent pulling the current branch.
    const retry = path.join(root, "retry");
    git(root, "clone", "-q", origin, retry);
    await writeFile(path.join(peer, "retry-file"), "third upstream change\n");
    git(peer, "add", "retry-file");
    git(peer, "commit", "-qm", "retry case");
    git(
      peer,
      "push",
      "-q",
      "origin",
      "HEAD:refs/heads/main",
      "HEAD:refs/heads/also-new",
    );
    const lockPath = path.join(retry, ".git/refs/remotes/origin/also-new.lock");
    await writeFile(lockPath, "held by fixture");
    const advanced = git(peer, "rev-parse", "HEAD");
    const retryResult = record(
      "pull retries with upstream only",
      await firstFrame(conn, "vcs.pull", { cwd: retry }),
    );
    assert.equal(retryResult.value.status, "pulled");
    assert.equal(git(retry, "rev-parse", "HEAD"), advanced);
    assert.notEqual(git(retry, "rev-parse", "origin/also-new"), advanced);
    assert.equal(await readFile(lockPath, "utf8"), "held by fixture");
    await rm(lockPath);
    git(origin, "update-ref", "refs/heads/main", target, advanced);
    const blocked = path.join(root, "dirty");
    await writeFile(path.join(blocked, "remote"), "local edit\n");
    const current = git(blocked, "rev-parse", "HEAD");
    const refused = record(
      "dirty checkout rejects pull",
      await firstFrame(conn, "vcs.pull", { cwd: blocked }),
    );
    assert.equal(refused._tag, "Failure");
    assert.equal(git(blocked, "rev-parse", "HEAD"), current);
    assert.equal(
      await readFile(path.join(blocked, "remote"), "utf8"),
      "local edit\n",
    );
    assert.notEqual(target, sha);
  });
  await writeFile(
    path.join(base, "userdata", "settings.json"),
    JSON.stringify({
      defaultAutoPull: true,
      automaticGitFetchInterval: 0,
      backgroundActivityProfile: "battery-saver",
      providerHealthRefreshInterval: 900000,
      backgroundActivity: {
        schemaVersion: 1,
        profile: "battery-saver",
        overrides: {},
      },
    }),
  );
  const cwd = path.join(root, "disabled");
  git(cwd, "reset", "--hard", "-q", sha);
  await withServer(bin, base, async (_db, _, conn) => {
    await until(
      () => git(cwd, "rev-parse", "HEAD") === target,
      "startup with cached behind count and polling disabled",
    );
    git(cwd, "reset", "--hard", "-q", sha);
    record(
      "automatic fetch disabled",
      await firstFrame(conn, "vcs.refreshStatus", { cwd }),
    );
    assert.equal(git(cwd, "rev-parse", "HEAD"), sha);
  });
  if (baseline) assert.equal(records.length, baseline.length);
  return records;
}
try {
  const official = await exercise(bins[0]);
  for (const entry of await readdir(root))
    await rm(path.join(root, entry), { recursive: true, force: true });
  const native = await exercise(bins[1], official);
  console.log(
    native.length + " matching Git status, subscription and pull observations",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
