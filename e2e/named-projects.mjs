// Exercise project creation through both release RPC servers in one disposable directory.
import assert from "node:assert/strict";
import { existsSync } from "node:fs";
import { execFileSync } from "node:child_process";
import {
  chmod,
  mkdir,
  mkdtemp,
  readFile,
  readdir,
  realpath,
  rename,
  rm,
  writeFile,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { withServer, firstFrame, connect, until } from "./server-fixture.mjs";

const [official, go] = process.argv.slice(2);
const base = await realpath(await mkdtemp(path.join(os.tmpdir(), "t3-named-")));
const projects = path.join(base, "projects");
const gitConfig = path.join(base, "test.gitconfig");
const env = {
  GIT_CONFIG_GLOBAL: gitConfig,
  GIT_CONFIG_NOSYSTEM: "1",
  GIT_AUTHOR_DATE: "2025-01-02T03:04:05Z",
  GIT_COMMITTER_DATE: "2025-01-02T03:04:05Z",
  LC_ALL: "C",
};
const normal =
  "[user]\n name = Example\n email = local@example.invalid\n[init]\n defaultBranch = trunk\n[core]\n safecrlf = true\n excludesFile = " +
  path.join(base, "ignore") +
  "\n";
const runGit = (dir, ...args) =>
  execFileSync("git", ["-C", dir, ...args], {
    env: { ...process.env, ...env },
    encoding: "utf8",
    stdio: ["ignore", "pipe", "pipe"],
  }).trim();
const mk = (c, name) => firstFrame(c, "projects.createNew", { name });
const uuid = /[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/gi;
async function exercise(binary, reference) {
  const observations = [];
  const check = (label, data) => {
    const canonical = JSON.parse(
      JSON.stringify(data, (_, v) =>
        typeof v === "string"
          ? v.replace(uuid, "UUID").replace(/\d{4}-\d\d-\d\dT[\d:.]+Z/g, "TIME")
          : v,
      ),
    );
    const next = [label, canonical];
    if (reference)
      assert.deepEqual(next, reference[observations.length], label);
    observations.push(next);
  };
  if (process.argv.includes("--no-git")) {
    await withServer(binary, base, async (db, _, c) => {
      const reply = await mk(c, "Missing Git");
      assert.match(reply.cause[0].error.message, /Git isn't installed/);
      check("missing Git", reply);
      check("missing Git cleanup", await readdir(projects));
    });
    return observations;
  }
  await writeFile(gitConfig, normal);
  await writeFile(path.join(base, "ignore"), "README.md\nassets/\n");
  let original;
  await withServer(
    binary,
    base,
    async (db, _, c) => {
      const grants = db
        .prepare("select scopes from auth_sessions limit 1")
        .get().scopes;
      db.prepare("update auth_sessions set scopes=?").run(
        '["orchestration:read"]',
      );
      for (const [i, name] of [
        undefined,
        null,
        "  ",
        "x".repeat(201),
        "😀".repeat(101),
        "valid",
      ].entries())
        check("restricted " + i, await mk(c, name));
      assert(!(await readdir(base)).includes("projects"));
      db.prepare("update auth_sessions set scopes=?").run(grants);
      for (const [i, name] of [
        "  Café Æther   ",
        "ß Ŋ & Foo",
        "\u4e2d\u6587 \u9879\u76ee",
        "🦦",
        "<",
        "CON",
        "Lpt⁹",
        "///foo/../../bar",
        "a".repeat(62) + " # 🦊 extra",
        "😀".repeat(100),
        "hello\nworld",
      ].entries()) {
        const r = await mk(c, name);
        assert.equal(r._tag, "Success", JSON.stringify(r));
        const { workspaceRoot: dir, projectId: id } = r.value;
        if (!original) original = { dir, id };
        check("return " + i, r);
        check("files " + i, [
          await readFile(path.join(dir, "README.md"), "utf8"),
          await readFile(path.join(dir, "assets/icon.svg"), "utf8"),
        ]);
        const tree = runGit(dir, "ls-tree", "-r", "HEAD");
        assert.match(tree, /README.md/);
        assert.match(tree, /assets\/icon.svg/);
        check("git " + i, [
          tree,
          runGit(dir, "rev-parse", "HEAD"),
          runGit(dir, "branch", "--show-current"),
          runGit(dir, "status", "--porcelain"),
        ]);
        check(
          "project row " + i,
          db
            .prepare(
              "select title,workspace_root,has_custom_title,deleted_at from projection_projects where project_id=?",
            )
            .get(id),
        );
        const events = db
          .prepare(
            "select event_type,payload_json,command_id from orchestration_events where stream_id=? and aggregate_kind='project' order by sequence",
          )
          .all(id);
        check(
          "events " + i,
          events.map(({ payload_json, ...e }) => ({
            ...e,
            payload: JSON.parse(payload_json),
          })),
        );
      }
      const names = await Promise.all(
        Array.from({ length: 5 }, () => mk(c, "Team Project")),
      );
      assert.equal(new Set(names.map((r) => r.value.projectId)).size, 5);
      check(
        "concurrent",
        names.map((r) => path.basename(r.value.workspaceRoot)).sort(),
      );
      await writeFile(gitConfig, "[user]\n useConfigOnly = true\n");
      const noIdentity = await mk(c, "Unset identity");
      assert.equal(noIdentity._tag, "Success", JSON.stringify(noIdentity));
      assert.match(noIdentity.value.commitError, /no name or email/i);
      check("no identity", noIdentity);
      check(
        "files staged",
        runGit(noIdentity.value.workspaceRoot, "status", "--porcelain"),
      );
      check(
        "default branch",
        runGit(noIdentity.value.workspaceRoot, "branch", "--show-current"),
      );
      const hooks = path.join(base, "hooks");
      await mkdir(hooks);
      const hook = path.join(hooks, "pre-commit");
      await writeFile(
        hook,
        "#!/bin/sh\necho first >&2\necho '  hook refused  ' >&2\nexit 1\n",
      );
      await chmod(hook, 0o755);
      await writeFile(
        gitConfig,
        normal + "[core]\n hooksPath = " + hooks + "\n",
      );
      check("hook refuses commit", await mk(c, "Hooked"));
      await writeFile(hook, "#!/bin/sh\ntouch running-hook\nexec sleep 8\n");
      const socket = await connect(c);
      try {
        const cancelled = socket.stream("projects.createNew", {
          name: "Cancelled",
        });
        const dir = path.join(projects, "cancelled");
        await until(
          () => existsSync(path.join(dir, "running-hook")),
          "git hook start",
        );
        cancelled.stop();
        const exit = await until(() => cancelled.exit(), "RPC interruption");
        check(
          "cancelled while committing",
          exit.cause.map((v) => v._tag),
        );
        await until(() => !existsSync(dir), "interrupted scaffold cleanup");
        check(
          "cancelled project count",
          db
            .prepare(
              "select count(*) as n from projection_projects where workspace_root=?",
            )
            .get(dir).n,
        );
      } finally {
        socket.close();
      }
      await writeFile(gitConfig, normal + "[init]\n defaultBranch = :bad\n");
      check("git init refuses", await mk(c, "Bad branch"));
      check(
        "failed init cleanup",
        (await readdir(projects)).includes("bad-branch"),
      );
      await writeFile(gitConfig, normal);
      db.exec(
        "CREATE TRIGGER reject_project BEFORE INSERT ON projection_projects BEGIN SELECT RAISE(ABORT,'cannot create project'); END",
      );
      check("storage failure", await mk(c, "Storage"));
      check("storage cleanup", (await readdir(projects)).includes("storage"));
      db.exec("DROP TRIGGER reject_project");
      for (const table of [
        "orchestration_events",
        "orchestration_command_receipts",
      ]) {
        db.exec(
          "CREATE TRIGGER fail_command BEFORE INSERT ON " +
            table +
            " BEGIN SELECT RAISE(ABORT,'write rejected'); END",
        );
        check("write rejected at " + table, await mk(c, "Storage"));
        check(
          "rollback at " + table,
          db
            .prepare(
              "select count(*) as n from projection_projects where workspace_root=?",
            )
            .get(path.join(projects, "storage")).n,
        );
        db.exec("DROP TRIGGER fail_command");
      }
      check("retry after repair", await mk(c, "Storage"));
      await mkdir(path.join(projects, "owned"));
      const owner = await firstFrame(c, "projects.mutate", {
        type: "project.create",
        projectId: "owner",
        commandId: "owner",
        workspaceRoot: path.join(projects, "owned"),
        title: "Taken",
      });
      assert.equal(owner._tag, "Success");
      await rename(path.join(projects, "owned"), path.join(base, "moved"));
      check("path already registered", await mk(c, "Owned"));
      check(
        "ownership preserves files",
        await readFile(path.join(projects, "owned", "README.md"), "utf8"),
      );
      for (let i = 1; i <= 100; i++)
        await writeFile(
          path.join(projects, i === 1 ? "full" : "full-" + i),
          "keep",
        );
      check("folder range exhausted", await mk(c, "Full"));
      await rm(path.join(projects, "full-78"));
      check("first available suffix", await mk(c, "Full"));
      await rename(projects, path.join(base, "saved"));
      await writeFile(projects, "occupied");
      check("projects path occupied", await mk(c, "Anything"));
      await rm(projects);
      await rename(path.join(base, "saved"), projects);
    },
    env,
  );
  await withServer(
    binary,
    base,
    async (db, _, c) => {
      check(
        "restart",
        db
          .prepare(
            "select workspace_root,title from projection_projects where project_id=?",
          )
          .get(original.id),
      );
      check("name reuse after restart", await mk(c, "Café Æther"));
    },
    env,
  );
  if (reference) assert.equal(observations.length, reference.length);
  return observations;
}
try {
  const baseline = await exercise(official);
  await rm(base, { recursive: true, force: true });
  await mkdir(base);
  await exercise(go, baseline);
  console.log(baseline.length + " matching named project observations");
} finally {
  await rm(base, { recursive: true, force: true });
}
