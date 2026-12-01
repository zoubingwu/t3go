import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync } from "node:fs";
import { mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { until } from "./server-fixture.mjs";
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

export async function checkWorktreeSetup(db, call, base, dispatch, frames) {
  git(base, "init", "-b", "main");
  git(base, "commit", "--allow-empty", "-m", "base");
  const records = {};
  for (const kind of ["occupied", "sync-fail", "sync-send", "async-send"]) {
    const target = join(base, "worktrees", "project", kind);
    const branch = kind === "occupied" ? "main" : kind;
    const asynchronous = kind === "async-send";
    const script = {
      id: "setup", name: "Setup", icon: "play", async: asynchronous, runOnWorktreeCreate: true,
      command: 'printf x >> setup-started; while [ ! -f proceed ]; do sleep 0.1; done; exit ' + (kind === "sync-fail" ? 7 : 0),
    };
    await dispatch("server.updateSettings", { patch: { projectSettingsOverrides: { p: { defaultProjectScripts: [script] } } } });
    thread(db, kind);
    set(db, "threads", "thread_id", kind, { branch, worktreePath: target });
    const sends = kind.endsWith("-send");
    if (sends) {
      const result = await call(kind, { threadId: kind, clientRequestId: kind, message: kind }, "t3_thread_send");
      assert.equal(result.isError, false, result.content[0].text);
    } else {
      await dispatch("orchestration.dispatchCommand", {
        type: "message.dispatch", threadId: kind, commandId: kind, messageId: kind,
        text: kind, createdBy: "user", creationSource: "web", attachments: [], dispatchMode: { type: "start_immediately" },
      });
    }
    const provider = () => frames().some(([m, p]) => m === "turn/start" && (p.cwd === target || p.input.some((v) => v.text?.includes(kind))));
    if (kind !== "occupied") {
      try {
        await until(() => existsSync(join(target, "setup-started")), "setup terminal for " + kind);
        if (asynchronous) await until(provider, "async provider start");
        else assert.equal(provider(), false);
      } finally {
        if (existsSync(target)) await writeFile(join(target, "proceed"), "");
      }
      assert.equal(await readFile(join(target, "setup-started"), "utf8"), "x");
    }
    if (sends) {
      await until(provider, "provider after setup");
      records[kind] = "started";
    } else {
      const item = await until(() => db.prepare("SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='error'").get(kind), "failure on " + kind);
      const p = JSON.parse(item.payload_json);
      assert.equal(provider(), false);
      assert.equal(p.status, "failed");
      assert.equal(p.failure.class, "provider_error");
      assert(p.failure.message.includes(target));
      const changes = db.prepare(`SELECT event_type FROM orchestration_events WHERE stream_id=? AND sequence >=
        (SELECT sequence FROM orchestration_events WHERE stream_id=? AND event_type='turn-item.updated' AND json_extract(payload_json,'$.id')=? LIMIT 1)
        ORDER BY sequence LIMIT 4`).all(kind, kind, p.id).map((e) => e.event_type);
      assert.deepEqual(changes, ["turn-item.updated", "run.updated", "run-attempt.updated", "node.updated"]);
      records[kind] = [p.title, p.failure.message.replace(target, "<checkout>"), p.id.split(":signal:").at(-1), p.failure.code, p.failure.retryable];
    }
  }
  return records;
}
