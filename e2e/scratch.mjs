// Compare the released No project workflow with a Go server in the same disposable home.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  mkdtemp,
  mkdir,
  rm,
  readdir,
  realpath,
  writeFile,
  symlink,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { firstFrame, withServer } from "./server-fixture.mjs";

const [official, go] = process.argv.slice(2);
const home = await realpath(
  await mkdtemp(path.join(os.tmpdir(), "t3-scratch-")),
);
const scratch = path.join(home, "scratch");
async function exercise(binary, reference) {
  const seen = [];
  function check(label, v) {
    if (reference) assert.deepEqual([label, v], reference[seen.length], label);
    seen.push([label, v]);
  }
  const ensure = (c) => firstFrame(c, "projects.ensureScratch", {});
  const cfg = async (c) =>
    (await firstFrame(c, "server.getConfig", {})).value.scratchWorkspaceRoot;
  async function reset() {
    await rm(home, { recursive: true, force: true });
    await mkdir(home);
  }
  function readProject(db, id) {
    const { project_icon_json, ...project } = db
      .prepare(
        "select title,workspace_root,has_custom_title,project_icon_json from projection_projects where project_id=?",
      )
      .get(id);
    return { ...project, icon: JSON.parse(project_icon_json) };
  }
  let id, taken;
  await withServer(binary, home, async (db, _, c) => {
    check("config before ensure", await cfg(c));
    const grants = db
      .prepare("select scopes from auth_sessions limit 1")
      .get().scopes;
    db.prepare("update auth_sessions set scopes=?").run(
      '["orchestration:read"]',
    );
    check("read only", await ensure(c));
    db.prepare("update auth_sessions set scopes=?").run(grants);
    const concurrent = await Promise.all(
      Array.from({ length: 5 }, () => ensure(c)),
    );
    assert(concurrent.every((r) => r._tag === "Success"));
    id = concurrent[0].value.projectId;
    check(
      "concurrent creation",
      concurrent.every((r) => r.value.projectId === id),
    );
    check("project", readProject(db, id));
    const change = await firstFrame(c, "projects.mutate", {
      type: "project.update",
      projectId: id,
      commandId: "custom",
      projectIcon: { kind: "lucide", name: "star", color: "blue" },
    });
    assert.equal(change._tag, "Success", JSON.stringify(change));
    check(
      "same project after icon edit",
      (await ensure(c)).value.projectId === id,
    );
    check(
      "custom icon",
      JSON.parse(
        db
          .prepare(
            "select project_icon_json from projection_projects where project_id=?",
          )
          .get(id).project_icon_json,
      ),
    );
    const template = {
      projectId: id,
      title: "Łódź déjà ① Æther 🐈 fünftes extra",
      runtimeMode: "auto",
      interactionMode: "default",
      modelSelection: { instanceId: "codex", model: "example" },
    };
    async function launch(threadId, strategy) {
      const r = await firstFrame(c, "orchestration.launchThread", {
        ...template,
        commandId: threadId,
        threadId,
        workspaceStrategy: strategy,
      });
      assert.equal(r._tag, "Success", JSON.stringify(r));
      const t = r.value.projection.thread;
      const leaf = path.basename(t.worktreePath);
      assert.equal(path.dirname(t.worktreePath), scratch);
      check("launch " + threadId, [
        t.branch,
        leaf.replace(/-[a-f0-9]{8}$/, (m) =>
          threadId === "55555555" ? "-$RANDOM" : m,
        ),
        r.value.resumed,
      ]);
      return t.worktreePath;
    }
    taken = await launch("long:55555555", { type: "root" });
    assert.match(taken, /lodz-deja-1-aether-funftes-55555555$/);
    await launch("other:55555555", {
      type: "worktree",
      baseRef: "does-not-exist",
    });
    await launch("55555555", { type: "root" });
    assert.equal(taken, await launch("long:55555555", { type: "root" }));
    check("three folders", (await readdir(scratch)).length);
  });
  await withServer(binary, home, async (db, _, c) => {
    check(
      "restart recovered project",
      (await ensure(c)).value.projectId === id,
    );
    check(
      "restart recovered worktree",
      db
        .prepare(
          "select json_extract(payload_json,'$.worktreePath') as worktree_path from orchestration_v2_projection_threads where thread_id='long:55555555'",
        )
        .get().worktree_path === taken,
    );
  });
  await reset();
  await writeFile(scratch, "occupied");
  await withServer(binary, home, async (db, _, c) => {
    check("scratch file", await ensure(c));
    await rm(scratch);
    check("repair", (await ensure(c))._tag);
  });
  for (const registered of [true, false]) {
    await reset();
    const target = path.join(home, "target");
    await mkdir(target);
    await symlink(target, scratch, "dir");
    await withServer(binary, home, async (db, _, c) => {
      if (registered)
        assert.equal(
          (
            await firstFrame(c, "projects.mutate", {
              type: "project.create",
              projectId: "symlink",
              commandId: "register",
              workspaceRoot: target,
              title: "Existing project",
            })
          )._tag,
          "Success",
        );
      check("symlink config " + registered, await cfg(c));
      const r = await ensure(c);
      assert.equal(r._tag, "Success", JSON.stringify(r));
      check("symlink owner " + registered, [
        r.value.projectId === "symlink",
        readProject(db, r.value.projectId),
      ]);
    });
  }
  await reset();
  execFileSync("git", ["-C", home, "init", "-q", "-b", "main"]);
  await withServer(binary, home, async (db, _, c) => {
    check("git home config", await cfg(c));
    check("git home unavailable", await ensure(c));
  });
  await reset();
  return seen;
}
try {
  const reference = await exercise(official);
  const results = await exercise(go, reference);
  assert.equal(results.length, reference.length);
  console.log(results.length + " matching scratch observations");
} finally {
  await rm(home, { recursive: true, force: true });
}
