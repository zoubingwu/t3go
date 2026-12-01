// Compare task folder RPCs with their persisted metadata and the real Git checkouts.
// For T3GO_POLICY_LAYOUT_FIXTURE=1, mount a read-only machine policy in an isolated Linux container:
// {"schemaVersion":1,"organization":"Local Diagnostics","limits":{"worktreeLayoutCommands":false}}
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  mkdtemp,
  mkdir,
  readFile,
  writeFile,
  lstat,
  realpath,
  rm,
} from "node:fs/promises";
import { thread } from "./thread-fixture.mjs";
import os from "node:os";
import path from "node:path";
import { withServer, firstFrame } from "./server-fixture.mjs";
const [official, go] = process.argv.slice(2);
const temp = await realpath(await mkdtemp(path.join(os.tmpdir(), "t3-task-")));
const base = path.join(temp, "case"),
  project = path.join(base, "project"),
  outside = path.join(base, "outside"),
  inner = path.join(project, "group/inner");
const env = {
  HOME: base,
  GIT_CONFIG_GLOBAL: path.join(base, "no-config"),
  GIT_CONFIG_NOSYSTEM: "1",
  GIT_AUTHOR_DATE: "2025-01-01T00:00:00Z",
  GIT_COMMITTER_DATE: "2025-01-01T00:00:00Z",
};
const git = (cwd, ...args) =>
  execFileSync("git", ["-C", cwd, ...args], {
    encoding: "utf8",
    env: { ...process.env, ...env },
    stdio: ["ignore", "pipe", "pipe"],
  }).trimEnd();
async function exercise(binary, reference) {
  const results = [];
  const check = (name, value) => {
    if (reference)
      assert.deepEqual([name, value], reference[results.length], name);
    results.push([name, value]);
    return value;
  };
  const file = (p) => readFile(p, "utf8");
  const get = (c, m, p) => firstFrame(c, m, p);
  const ok = async (r) => {
    const v = await r;
    assert.equal(v._tag, "Success", JSON.stringify(v));
    return v.value;
  };
  const create = (c, branch) =>
    get(c, "vcs.createWorktree", {
      cwd: project,
      path: null,
      refName: "main",
      newRefName: branch,
    });
  const remove = (c, target, force = false) =>
    get(c, "vcs.removeWorktree", { cwd: project, path: target, force });
  async function readTask(c, p) {
    const { taskFolder: t } = await ok(
      get(c, "workspace.taskFolder", { worktreePath: p }),
    );
    if (t)
      t.repositories.sort((a, b) =>
        a.repositoryPath.localeCompare(b.repositoryPath),
      );
    return t;
  }
  const rows = (db) =>
    db.prepare("SELECT count(*) AS n FROM task_folders").get().n;
  let task;
  try {
    for (const repo of [inner, outside]) {
      await mkdir(repo, { recursive: true });
      git(repo, "init", "-b", "main");
      await writeFile(path.join(repo, "readme"), "original");
      git(repo, "add", ".");
      git(
        repo,
        "-c",
        "user.name=Fixture",
        "-c",
        "user.email=test@local",
        "commit",
        "-m",
        "init",
      );
    }
    await writeFile(path.join(project, "plain"), "shared");
    git(outside, "branch", "feature");
    await withServer(
      binary,
      base,
      async (db, _, c) => {
        await ok(
          get(c, "projects.mutate", {
            type: "project.create",
            commandId: "open",
            projectId: "p",
            title: "Project",
            workspaceRoot: project,
            trackedFolders: [{ name: "External", path: outside }],
          }),
        );
        const { worktree: w } = await ok(create(c, "feature"));
        check("free name in both repositories", w);
        assert.equal(w.refName, "feature-2");
        task = check("saved metadata", await readTask(c, w.path));
        assert.equal(task.repositories.length, 2);
        check(
          "nested lookup",
          await readTask(c, path.join(w.path, "group/inner/file")),
        );
        check("project links", [
          (await lstat(path.join(w.path, "plain"))).isSymbolicLink(),
          await file(path.join(w.path, "plain")),
        ]);
        for (const r of task.repositories) {
          check("repo " + r.name, [
            git(r.worktreePath, "branch", "--show-current"),
            git(r.worktreePath, "rev-parse", "HEAD"),
            git(r.repositoryPath, "worktree", "list", "--porcelain"),
          ]);
        }
        await writeFile(path.join(w.path, "plain"), "updated");
        check(
          "linked file modifies source",
          await file(path.join(project, "plain")),
        );
        const dirty = task.repositories.find((r) => r.repositoryPath === inner);
        await writeFile(path.join(dirty.worktreePath, "draft"), "keep");
        check("before restart", rows(db));
      },
      env,
    );
    await withServer(
      binary,
      base,
      async (db, _, c) => {
        check("restart metadata", await readTask(c, task.root));
        const fail = await remove(c, task.projectPath);
        assert.equal(fail._tag, "Failure");
        check("dirty partial removal", fail);
        const partial = check(
          "remaining repositories",
          await readTask(c, task.root),
        );
        assert.deepEqual(
          partial.repositories.map((r) => r.repositoryPath),
          [inner],
        );
        check(
          "dirty file",
          await file(path.join(partial.repositories[0].worktreePath, "draft")),
        );
        check("force retry", await ok(remove(c, task.root, true)));
        check("forgotten task", await readTask(c, task.root));
        check("source survived", await file(path.join(project, "plain")));
        for (const repo of [outside, inner])
          check("branches retained " + repo, git(repo, "branch", "--list"));
        const shell =
          'mkdir -p "$T3_WORKTREE_PROJECT_PATH" && printenv T3_WORKTREE_BRANCH T3_WORKTREE_BASE T3_PROJECT_ROOT T3_WORKTREE_ROOT T3_WORKTREE_PROJECT_PATH T3_WORKTREE_REPOSITORIES > "$T3_WORKTREE_PROJECT_PATH/receipt"';
        const clean = 'echo removed > "$T3_PROJECT_ROOT/layout-ran"';
        const manifest = (cmd) =>
          writeFile(
            path.join(project, "t3.json"),
            JSON.stringify({ worktreeLayout: { create: cmd, remove: clean } }),
          );
        const approve = async (cmd) =>
          ok(
            get(c, "workspace.approveLayoutCommands", {
              projectId: "p",
              approvals: [
                { kind: "create", command: cmd },
                { kind: "remove", command: clean },
              ],
            }),
          );
        const denied = async (label) => {
          const f = await create(c, "layout");
          assert.equal(f._tag, "Failure");
          check(label, f);
          check(label + " row count", rows(db));
        };
        const managed = process.env.T3GO_POLICY_LAYOUT_FIXTURE === "1";
        const plain = managed
          ? (await ok(create(c, "managed-cleanup"))).worktree
          : undefined;
        await manifest(shell);
        await denied("unapproved");
        await approve(shell);
        const scopes = db
          .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
          .get().scopes;
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["source-control:write"]',
        );
        await denied("scope denies approved command");
        db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
        if (managed) {
          const f = await create(c, "layout");
          assert.equal(f._tag, "Failure");
          assert.match(
            JSON.stringify(f),
            /Local Diagnostics.s policy does not allow project worktree layout commands/,
          );
          check("organization refuses approved create", f);
          check("only original task remains", rows(db));
          assert.equal(rows(db), 1);
          check(
            "ordinary removal skips approved hook",
            await ok(remove(c, plain.path, true)),
          );
          await assert.rejects(file(path.join(project, "layout-ran")), {
            code: "ENOENT",
          });
          await assert.rejects(lstat(plain.path), { code: "ENOENT" });
          check("managed cleanup left no tasks", rows(db));
          assert.equal(rows(db), 0);
          return;
        }
        const { worktree: w } = await ok(create(c, "layout"));
        check("custom return", w);
        const t = check("custom record", await readTask(c, w.path));
        const lines = (await file(path.join(w.path, "receipt")))
          .trimEnd()
          .split("\n");
        check("layout environment", [
          ...lines.slice(0, 5),
          ...lines.slice(5).sort(),
        ]);
        const preserved = await remove(c, t.root);
        assert.equal(preserved._tag, "Failure");
        check("preserve custom files", preserved);
        check(
          "approved removal ran",
          await file(path.join(project, "layout-ran")),
        );
        check("custom force", await ok(remove(c, t.root, true)));
        await manifest("exit 19");
        await denied("changed command");
        await approve("exit 19");
        await denied("command failure");
        const partialLayout =
          'git -C "$T3_PROJECT_ROOT/group/inner" branch "$T3_WORKTREE_BRANCH" HEAD && exit 42';
        await manifest(partialLayout);
        await approve(partialLayout);
        await denied("failed command created branch only");
        check(
          "failed custom branch removed",
          git(inner, "branch", "--list", "layout"),
        );
        const adopt =
          'mkdir -p "$T3_WORKTREE_PROJECT_PATH/group" && git -C "$T3_PROJECT_ROOT/group/inner" worktree add -b "$T3_WORKTREE_BRANCH" "$T3_WORKTREE_PROJECT_PATH/group/inner" HEAD';
        await manifest(adopt);
        await approve(adopt);
        const adopted = (await ok(create(c, "adopt"))).worktree;
        const a = check(
          "adopt linked checkout",
          await readTask(c, adopted.path),
        );
        assert.deepEqual(
          a.repositories.map((r) => r.repositoryPath),
          [inner],
        );
        check("adopt removal", await ok(remove(c, a.root)));
        await rm(path.join(project, "t3.json"));
        const extra = path.join(project, "late/repo");
        await mkdir(path.dirname(extra), { recursive: true });
        await writeFile(path.join(project, "late/sibling"), "keep");
        const active = (await ok(create(c, "running"))).worktree;
        const t2 = await readTask(c, active.path);
        assert((await lstat(path.join(active.path, "late"))).isSymbolicLink());
        thread(db, "active");
        const point = (p, b) =>
          db
            .prepare(
              "UPDATE orchestration_v2_projection_threads SET payload_json=json_set(payload_json,'$.worktreePath',?,'$.branch',?) WHERE thread_id='active'",
            )
            .run(p, b);
        const add = (p) => get(c, "workspace.addTaskFolderRepository", p);
        const input = { threadId: "active", repositoryPath: extra };
        const failure = async (label, p) => {
          const f = await add(p);
          assert.equal(f._tag, "Failure", label);
          check(label, f);
        };
        for (const [i, p] of [
          {},
          { threadId: " " },
          { threadId: "active", repositoryPath: 8 },
          { ...input, threadId: "unknown" },
          input,
        ].entries())
          await failure("add malformed or local " + i, p);
        point(project, "stale");
        await failure("unregistered path", input);
        point(active.path, "old-thread-branch");
        await failure("untracked source", input);
        const rowScopes = db
          .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
          .get().scopes;
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["filesystem:read"]',
        );
        await failure("add permission", input);
        db.prepare("UPDATE auth_sessions SET scopes=?").run(rowScopes);
        // The repository appeared under a directory linked when the worktree was created.
        await mkdir(extra);
        git(extra, "init", "-b", "main");
        await writeFile(path.join(extra, "readme"), "late");
        git(extra, "add", ".");
        git(
          extra,
          "-c",
          "user.name=Fixture",
          "-c",
          "user.email=test@local",
          "commit",
          "-m",
          "late",
        );
        await ok(
          get(c, "projects.mutate", {
            type: "project.update",
            projectId: "p",
            commandId: "late",
            trackFolders: [{ name: "Late", path: extra }],
          }),
        );
        const failStore =
          "CREATE TRIGGER block_repo BEFORE INSERT ON task_folders BEGIN SELECT RAISE(ABORT,'blocked'); END";
        db.exec(failStore);
        await failure("SQL failure rolls back added worktree", input);
        check("failed add branches", git(extra, "branch", "--list"));
        check(
          "failed add links sibling",
          await file(path.join(active.path, "late/sibling")),
        );
        db.exec("DROP TRIGGER block_repo");
        const concurrent = await Promise.all([add(input), add(input)]);
        assert.deepEqual(concurrent.map((x) => x._tag).sort(), [
          "Failure",
          "Success",
        ]);
        check(
          "concurrent add denial",
          concurrent.find((x) => x._tag === "Failure"),
        );
        const updated = concurrent.find((x) => x._tag === "Success").value;
        updated.repositories.sort((a, b) =>
          a.repositoryPath.localeCompare(b.repositoryPath),
        );
        check("concurrent add result", updated);
        check(
          "new checkout branch follows Git",
          git(path.join(active.path, "late/repo"), "branch", "--show-current"),
        );
        assert.equal(
          git(path.join(active.path, "late/repo"), "branch", "--show-current"),
          "running",
        );
        await failure("add repeated after success", input);
        check("remove expanded task", await ok(remove(c, t2.root, true)));
        check(
          "source sibling retained",
          await file(path.join(project, "late/sibling")),
        );
        for (let i = 0; i < 7; i++) {
          const dir = path.join(project, "empty-" + i);
          await mkdir(dir);
          git(dir, "init", "-b", "main");
        }
        const large = (await ok(create(c, "many"))).worktree;
        const many = check(
          "over eight repositories",
          await readTask(c, large.path),
        );
        assert.equal(many.repositories.length, 0);
        check(
          "large project omits checkouts",
          await lstat(path.join(large.path, "group/inner")).then(
            () => true,
            (e) => {
              if (e.code === "ENOENT") return false;
              throw e;
            },
          ),
        );
        check("remove empty task", await ok(remove(c, many.root)));
        check("final row count", rows(db));
      },
      env,
    );
    if (reference) assert.equal(results.length, reference.length);
    return results;
  } finally {
    await rm(base, { recursive: true, force: true });
  }
}
try {
  const ref = await exercise(official);
  await exercise(go, ref);
  console.log(
    ref.length + " matching multi-repository task worktree observations",
  );
} finally {
  await rm(temp, { recursive: true, force: true });
}
