import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { createServer } from "node:http";
import { existsSync } from "node:fs";
import { mkdir, mkdtemp, readFile, rm, symlink, utimes, writeFile, realpath } from "node:fs/promises";
import { join } from "node:path";
import { binaryRelease, connect, until, withServer } from "./server-fixture.mjs";
import { thread } from "./thread-fixture.mjs";
import { set } from "./queue-fixture.mjs";
import { bindSession } from "./provider-session-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";

for (const binary of process.argv.slice(2)) {
  const dir = await realpath(await mkdtemp("/tmp/t3-retention-"));
  const native = binaryRelease(binary).banner.startsWith("t3go ");
  const heads = new Map(), requests = [];
  let waitingForFork = false;
  const forkCommitted = Promise.withResolvers();
  const api = createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const { variables = {}, operationName } = chunks.length ? JSON.parse(Buffer.concat(chunks)) : {};
    requests.push([req.url, operationName, variables]);
    const url = new URL(req.url, "http://fixture");
    res.setHeader("Content-Type", "application/json");
    if (url.pathname.endsWith("/pulls")) {
      const key = url.searchParams.get("head")?.replace(/^.*:/, "");
      const pr = heads.get(key);
      res.end(JSON.stringify(pr && url.searchParams.get("state") !== "open" ? [{
        number: pr.number, title: pr.title, html_url: pr.url, state: "closed", draft: false,
        updated_at: pr.updatedAt, closed_at: pr.closedAt, merged_at: pr.mergedAt,
        base: { ref: pr.baseRefName, repo: { full_name: "example/project" } },
        head: { ref: pr.headRefName, sha: pr.headRefOid, repo: { name: "project", full_name: "example/project", owner: { type: "User", login: "example" } } },
      }] : []));
      return;
    }
    if (!operationName) {
      res.end(JSON.stringify({ full_name: "example/project", default_branch: "main", html_url: "https://github.com/example/project", ssh_url: "git@github.com:example/project.git" }));
      return;
    }
    const data = {};
    for (const [key, branch] of Object.entries(variables)) {
      if (!/^_\d+_head$/.test(key)) continue;
      if (native && branch === "advanced" && variables[key.replace(/head$/, "first")] === 10) {
        waitingForFork = true;
        await forkCommitted.promise;
      }
      const fixture = heads.get(branch);
      const states = variables[key.replace(/head$/, "states")];
      const nodes = fixture && states.includes("MERGED") ? [fixture] : [];
      data[key.replace(/head$/, "repository")] = { pullRequests: { nodes } };
    }
    res.end(JSON.stringify({ data }));
  });
  try {
    const logs = join(dir, "userdata", "logs");
    await mkdir(logs, { recursive: true });
    const active = join(logs, "active.log");
    const rotate = join(logs, "active.log.2");
    const target = join(dir, "untouched");
    const old = new Date(Date.now() - 10 * 86400000);
    for (const p of [active, rotate, target]) {
      await writeFile(p, "fixture\n");
      await utimes(p, old, old);
    }
    await symlink(target, join(logs, "outside.log.1"));
    const repo = join(dir, "repo"), clean = join(dir, "worktrees", "clean"), dirty = join(dir, "worktrees", "dirty");
    await mkdir(repo);
    const git = (...args) => execFileSync("git", args, { cwd: repo, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }).trim();
    const commit = (cwd, name) => git("-C", cwd, "-c", "user.name=Fixture", "-c", "user.email=fixture@localhost", "commit", "--allow-empty", "-m", name);
    git("init", "-b", "main");
    await writeFile(join(repo, "tracked"), "original\n");
    git("add", "tracked");
    commit(repo, "Initial");
    git("worktree", "add", "-b", "clean", clean);
    git("worktree", "add", "-b", "dirty", dirty);
    git("-C", dirty, "update-index", "--assume-unchanged", "tracked");
    const remote = join(dir, "origin.git");
    git("clone", "--bare", repo, remote);
    git("remote", "add", "origin", "git@github.com:example/project.git");
    git("update-ref", "refs/remotes/origin/main", "HEAD");
    git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main");
    await writeFile(join(dirty, "local-change"), "keep this");
    const gh = join(dir, "gh"), ssh = join(dir, "git-ssh");
    await writeFile(gh, '#!/bin/sh\ncase "$1 $2" in "config get") echo "$T3_RETENTION_SOCKET";; *) exit 1;; esac\n', { mode: 0o755 });
    await writeFile(ssh, '#!/bin/sh\nexec git upload-pack "$T3_RETENTION_REMOTE"\n', { mode: 0o755 });
    const socket = join(dir, "github.sock");
    api.listen(socket);
    await once(api, "listening");
    const provider = native ? await peerProvider(dir) : {};
    const env = {
      ...provider,
      PATH: join(dir, "bin") + ":" + dir + ":/usr/bin:/bin", GH_TOKEN: "fixture", GITHUB_TOKEN: "", GH_REPO: "", GH_HOST: "",
      GIT_CONFIG_NOSYSTEM: "1", GIT_CONFIG_GLOBAL: "/dev/null", GIT_ALLOW_PROTOCOL: "ssh:file",
      GIT_SSH_COMMAND: ssh, GIT_SSH_VARIANT: "ssh", T3_RETENTION_SOCKET: socket, T3_RETENTION_REMOTE: remote,
      T3GO_FIXTURE_INTERRUPT_GATE: join(dir, "interrupt-release"),
    };
    await withServer(binary, dir, async (db, _get, auth) => {
      const ws = await connect(auth);
      try {
        const request = async (method, payload) => {
          const reply = await ws.call(method, payload);
          assert.equal(reply._tag, "Success", JSON.stringify(reply));
          return reply.value;
        };
        await request("projects.mutate", {
          type: "project.create", projectId: "p", commandId: "create", title: "Project", workspaceRoot: repo,
        });
        for (const [id, path] of [["clean", clean], ["dirty", dirty]]) {
          thread(db, id);
          set(db, "threads", "thread_id", id, {
            worktreePath: path, updatedAt: old.toISOString(), createdAt: old.toISOString(), branch: id,
          });
        }
        const edited = [
          ["tracked-change", null],
          ["assumed-change", "--assume-unchanged"],
          ["skipped-change", "--skip-worktree"],
        ];
        const edit = "keep this change\n";
        for (const [id, flag] of edited) {
          const path = join(dir, "worktrees", id);
          git("worktree", "add", "-b", id, path);
          if (flag) git("-C", path, "update-index", flag, "tracked");
          await writeFile(join(path, "tracked"), edit);
          if (flag) assert.equal(git("-C", path, "status", "--porcelain"), "");
          thread(db, id);
          set(db, "threads", "thread_id", id, {
            worktreePath: path, updatedAt: old.toISOString(), createdAt: old.toISOString(), branch: id,
          });
        }
        const assertTrackedEdits = async (mode) => {
          for (const [id] of edited) {
            const path = join(dir, "worktrees", id, "tracked");
            assert.ok(existsSync(path), mode + " removed " + id);
            assert.equal(await readFile(path, "utf8"), edit);
          }
        };
        const reports = ws.stream("server.getStorageCleanupReport", {});
        await request("server.updateSettings", { patch: { storageCleanup: { logsAfterDays: 1, worktreeAfterDays: 1 } } });
        const report = await request("server.runStorageCleanup", {});
        assert.equal(report.trigger, "manual");
        await until(() => reports.list.some((v) => v?.trigger === "manual"), "cleanup report");
        assert.ok(!existsSync(rotate));
        assert.ok(existsSync(active));
        assert.ok(existsSync(target));
        assert.ok(!existsSync(clean), JSON.stringify(report));
        assert.ok(existsSync(join(dirty, "local-change")));
        await assertTrackedEdits("uncommitted-changes");
        await request("server.updateSettings", { patch: { storageCleanup: { worktreeKeepWhen: "any-local-files" } } });
        await request("server.runStorageCleanup", {});
        await assertTrackedEdits("any-local-files");
        await request("server.updateSettings", { patch: { storageCleanup: { worktreeKeepWhen: "tracked-changes" } } });
        const trackedReport = await request("server.runStorageCleanup", {});
        assert.ok(!existsSync(dirty), JSON.stringify(trackedReport));
        await assertTrackedEdits("tracked-changes");
        const current = new Date().toISOString();
        for (const id of native ? ["merged", "advanced", "shared"] : ["merged", "advanced"]) {
          const path = join(dir, "worktrees", id);
          git("worktree", "add", "-b", id, path);
          commit(path, "PR head");
          const head = git("-C", path, "rev-parse", "HEAD");
          assert.notEqual(git("-C", path, "merge-base", "HEAD", "refs/remotes/origin/main"), head);
          git("--git-dir", remote, "update-ref", "refs/heads/" + id, git("rev-parse", "main"));
          git("update-ref", "refs/remotes/origin/" + id, head);
          git("branch", "--set-upstream-to=origin/" + id, id);
          if (id === "advanced") commit(path, "Local commit after the merge");
          const number = heads.size + 1;
          heads.set(id, {
            number, title: "Fixture", url: "https://github.com/example/project/pull/" + number,
            state: "MERGED", mergedAt: current, closedAt: current, updatedAt: current, isDraft: false,
            headRefName: id, baseRefName: "main", headRefOid: head, isCrossRepository: false,
            headRepository: { name: "project", nameWithOwner: "example/project" },
            headRepositoryOwner: { __typename: "User", login: "example" },
          });
          thread(db, id);
          set(db, "threads", "thread_id", id, { worktreePath: path, branch: id, updatedAt: current, createdAt: current });
        }
        bindSession(db, "merged", "retained", "ready", false);
        set(db, "provider_sessions", "provider_session_id", "retained", { cwd: join(dir, "worktrees", "merged") });
        db.prepare("DELETE FROM orchestration_v2_projection_provider_session_bindings WHERE provider_session_id='retained'").run();
        await request("server.updateSettings", { patch: { storageCleanup: { worktreeAfterDays: null, worktreeOnMerge: true } } });
        if (native) {
          try {
            await until(() => waitingForFork, "cleanup reached PR lookup");
            await request("orchestration.dispatchCommand", {
              type: "thread.fork", commandId: "fork-during-sweep", sourceThreadId: "shared",
              targetThreadId: "forked", sourcePoint: { type: "latest_stable" }, sideChat: true,
            });
          } finally {
            forkCommitted.resolve();
          }
        }
        const mergedReport = await request("server.runStorageCleanup", {});
        assert.ok(!existsSync(join(dir, "worktrees", "merged")), JSON.stringify({ mergedReport, requests }));
        assert.ok(existsSync(join(dir, "worktrees", "advanced")));
        if (native) assert.ok(existsSync(join(dir, "worktrees", "shared")), JSON.stringify({ mergedReport, requests }));
        if (native) {
          await request("server.updateSettings", { patch: { storageCleanup: { worktreeOnMerge: false, worktreeOnDelete: true } } });
          await checkDeletionWaitsForProvider(db, request, git, dir, env);
        }
      } finally {
        ws.close();
      }
    }, env);
    console.log(binary + " matched log, tracked-change and squash-merge retention");
  } finally {
    api.close();
    await rm(dir, { recursive: true, force: true });
  }
}

async function checkDeletionWaitsForProvider(db, request, git, dir, env) {
  const id = "deleting", path = join(dir, "worktrees", id);
  git("worktree", "add", "-b", id, path);
  thread(db, id);
  set(db, "threads", "thread_id", id, { worktreePath: path, branch: id });
  await request("orchestration.dispatchCommand", {
    type: "message.dispatch", threadId: id, commandId: "start-delete-fixture", messageId: "active",
    text: "Wait for shutdown", attachments: [], createdBy: "user", creationSource: "web",
    dispatchMode: { type: "start_immediately" },
  });
  const running = db.prepare("SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND status='running'");
  await until(() => running.get(id), "active provider turn");
  await request("orchestration.dispatchCommand", { type: "thread.delete", threadId: id, commandId: "delete-active" });
  const pending = db.prepare("SELECT 1 FROM orchestration_v2_effect_outbox WHERE thread_id=? AND status NOT IN ('succeeded','cancelled')");
  assert.ok(pending.get(id), "shutdown still pending");
  await request("server.runStorageCleanup", {});
  assert.ok(existsSync(path), "shutdown effects prevent removal");
  await writeFile(env.T3GO_FIXTURE_INTERRUPT_GATE, "");
  await until(() => !pending.get(id), "delete effects finished");
  await request("server.runStorageCleanup", {});
  assert.ok(existsSync(path), "live provider prevents removal after detach acknowledgement");
  await writeFile(env.T3GO_FIXTURE_GATE, "");
  await until(() => !existsSync(path), "automatic cleanup after provider exit");
}
