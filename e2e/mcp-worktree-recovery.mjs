import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync } from "node:fs";
import { mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { thread } from "./thread-fixture.mjs";
import { set } from "./queue-fixture.mjs";

function git(cwd, ...args) {
  return execFileSync("git", ["-c", "user.name=fixture", "-c", "user.email=test@example.invalid", "-C", cwd, ...args], {
    encoding: "utf8", stdio: ["ignore", "pipe", "pipe"],
  }).trim();
}

export async function checkWorktreeRecovery(db, call, base, dispatch) {
  git(base, "init", "-b", "main");
  git(base, "commit", "--allow-empty", "-m", "previous");
  const previous = git(base, "rev-parse", "HEAD");
  git(base, "commit", "--allow-empty", "-m", "current");
  const current = git(base, "rev-parse", "HEAD");
  git(base, "remote", "add", "origin", join(base, "offline.git"));
  const records = {};
  for (const kind of ["local", "pruned", "remote", "fallback", "leftovers", "user-files", "unmanaged", "busy-branch"]) {
    const branch = kind === "busy-branch" ? "main" : "topic-" + kind;
    const target = join(base, kind === "unmanaged" ? "elsewhere" : "worktrees", "project", kind);
    if (kind === "local" || kind === "pruned") git(base, "branch", branch, previous);
    if (kind === "pruned") {
      git(base, "worktree", "add", target, branch);
      await rm(target, { recursive: true });
    }
    if (kind === "remote") git(base, "update-ref", "refs/remotes/origin/" + branch, previous);
    if (kind === "leftovers") {
      for (const dir of ["node_modules", ".next"]) {
        await mkdir(join(target, dir), { recursive: true });
        await writeFile(join(target, dir, "stale"), "stale");
      }
    }
    if (kind === "user-files") {
      await mkdir(target, { recursive: true });
      await writeFile(join(target, "keep"), "user data");
    }
    thread(db, kind);
    set(db, "threads", "thread_id", kind, { branch, worktreePath: target });
    const result = await call(kind, { threadId: kind, clientRequestId: kind, message: "test" }, "t3_thread_send");
    if (kind === "busy-branch") {
      const { code, message } = JSON.parse(result.content[0].text);
      assert.equal(code, "thread_not_sendable");
      assert(message.includes(target), message);
      const count = db.prepare("SELECT COUNT(*) AS n FROM orchestration_v2_projection_messages WHERE thread_id=?").get(kind).n;
      assert.equal(count, 0);
      records[kind] = [code, message.replace(target, "<checkout>")];
      continue;
    }
    assert.equal(result.isError, false, result.content[0].text);
    const checkedOut = existsSync(join(target, ".git"));
    assert.equal(checkedOut, kind !== "user-files" && kind !== "unmanaged");
    if (checkedOut) {
      assert.equal(git(target, "symbolic-ref", "--short", "HEAD"), branch);
      assert.equal(git(target, "rev-parse", "HEAD"), ["local", "pruned", "remote"].includes(kind) ? previous : current);
      assert.equal(existsSync(join(target, "node_modules")), false);
      assert.equal(existsSync(join(target, ".next")), false);
    }
    if (kind === "user-files") assert.equal(await readFile(join(target, "keep"), "utf8"), "user data");
    if (kind === "unmanaged") assert.equal(existsSync(target), false);
    records[kind] = [result.structuredContent.delivery, checkedOut];
  }
  const component = join(base, "component");
  await mkdir(component);
  git(component, "init", "-b", "main");
  git(component, "commit", "--allow-empty", "-m", "component");
  const layout = 'printf x >> "$T3_PROJECT_ROOT/layout-ran"; exit 1';
  for (const kind of ["partial", "wrong-clone", "dependency-clone", "unapproved-layout", "approved-layout"]) {
    const root = join(base, "worktrees", "project", kind);
    const branch = "task-" + kind;
    git(base, "worktree", "add", "-b", branch, root, "HEAD");
    const checkout = join(root, "component");
    const repositories = [{ name: "Component", repositoryPath: component, worktreePath: checkout }];
    db.prepare(`INSERT INTO task_folders(root,real_root,project_id,project_root,anchor,project_path,project_is_worktree,repositories_json,created_at)
      VALUES(?,?,'p',?,?,?,1,?,?)`).run(root, root, base, base, root, JSON.stringify(repositories), new Date().toISOString());
    const cloned = kind.endsWith("-clone");
    if (cloned) {
      await mkdir(checkout);
      git(checkout, "init", "-b", "local-copy");
    }
    const config = {};
    if (kind === "dependency-clone") config.ignoreRepositories = ["component"];
    if (kind.endsWith("-layout")) config.worktreeLayout = { create: layout };
    await writeFile(join(base, "t3.json"), JSON.stringify(config));
    if (kind === "approved-layout") await dispatch("workspace.approveLayoutCommands", { projectId: "p", approvals: [{ kind: "create", command: layout }] });
    thread(db, kind);
    set(db, "threads", "thread_id", kind, { branch, worktreePath: root });
    const result = await call(kind, { threadId: kind, clientRequestId: kind, message: "task" }, "t3_thread_send");
    if (kind === "wrong-clone") {
      const failure = JSON.parse(result.content[0].text);
      assert.equal(failure.code, "thread_not_sendable");
      assert(failure.message.includes(root));
      records[kind] = failure.message.replace(root, "<checkout>");
    } else {
      assert.equal(result.isError, false, result.content[0].text);
      records[kind] = result.structuredContent.delivery;
    }
    assert.equal(git(checkout, "symbolic-ref", "--short", "HEAD"), cloned ? "local-copy" : branch);
    const saved = db.prepare("SELECT repositories_json FROM task_folders WHERE root=?").get(root);
    assert.deepEqual(JSON.parse(saved.repositories_json), kind === "dependency-clone" ? [] : repositories);
    assert.equal(existsSync(join(base, "layout-ran")), kind === "approved-layout");
  }
  return records;
}
