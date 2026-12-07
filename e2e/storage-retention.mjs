import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync } from "node:fs";
import { mkdir, mkdtemp, rm, symlink, utimes, writeFile, realpath } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { binaryRelease, connect, until, withServer } from "./server-fixture.mjs";
import { thread } from "./thread-fixture.mjs";
import { set } from "./queue-fixture.mjs";

for (const binary of process.argv.slice(2)) {
  const dir = await realpath(await mkdtemp(join(tmpdir(), "t3-storage-retention-")));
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
    const git = (...args) => execFileSync("git", args, { cwd: repo, stdio: "ignore" });
    git("init", "-b", "main");
    git("-c", "user.name=Fixture", "-c", "user.email=fixture@localhost", "commit", "--allow-empty", "-m", "Initial");
    git("worktree", "add", "-b", "clean", clean);
    git("worktree", "add", "-b", "dirty", dirty);
    git("update-ref", "refs/remotes/origin/main", "HEAD");
    git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main");
    await writeFile(join(dirty, "local-change"), "keep this");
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
        if (binaryRelease(binary).banner.startsWith("t3go ")) {
          await request("server.updateSettings", { patch: { storageCleanup: { worktreeAfterDays: null, worktreeOnMerge: true } } });
          const current = new Date().toISOString();
          for (const [id, source] of [["merged", "manual"], ["dismissed", "stack-dismissed"]]) {
            const path = join(dir, "worktrees", id);
            git("worktree", "add", "-b", id, path);
            thread(db, id);
            set(db, "threads", "thread_id", id, {
              worktreePath: path, branch: id, updatedAt: current, createdAt: current,
              pullRequests: [{
                host: "github.com", repository: "example/project", number: 1,
                url: "https://github.com/example/project/pull/1", source, linkedAt: current, stack: null,
                snapshot: {
                  state: "merged", title: "Fixture", headBranch: id, baseBranch: "main", isDraft: false,
                  updatedAt: current, syncedAt: current, mergedAt: current, closedAt: null,
                },
              }],
            });
          }
          const mergedReport = await request("server.runStorageCleanup", {});
          assert.ok(!existsSync(join(dir, "worktrees", "merged")), JSON.stringify(mergedReport));
          assert.ok(existsSync(join(dir, "worktrees", "dismissed")));
        }
      } finally {
        ws.close();
      }
    });
    console.log(binary + " removes expired logs and retains an edited checkout");
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
