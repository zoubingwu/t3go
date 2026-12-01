// Promote shared Scratch folders in place, interrupt a sibling move, and resume after restart.
import assert from "node:assert/strict";
import {
  mkdtemp,
  mkdir,
  realpath,
  rm,
  readFile,
  writeFile,
  symlink,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { withServer, firstFrame } from "./server-fixture.mjs";
import { runRow, at } from "./thread-fixture.mjs";

const [official, go] = process.argv.slice(2);
const home = await realpath(
  await mkdtemp(path.join(os.tmpdir(), "t3-promote-")),
);
async function exercise(binary, reference) {
  const seen = [],
    allocated = new Map();
  const check = (label, data) => {
    const canon = JSON.parse(
      JSON.stringify(data, (_, x) =>
        typeof x === "string"
          ? (allocated.get(x) ??
            x
              .replace(/[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}/gi, "UUID")
              .replace(/\d{4}-\d\d-\d\dT[\d:.]+Z/g, "TIME"))
          : x,
      ),
    );
    if (reference)
      assert.deepEqual([label, canon], reference[seen.length], label);
    seen.push([label, canon]);
  };
  const call = (c, threadId) =>
    firstFrame(c, "projects.createFromThread", { threadId });
  const ok = (r) => {
    assert.equal(r._tag, "Success", JSON.stringify(r));
    return r.value;
  };
  const launch = async (c, projectId, threadId, folder) =>
    ok(
      await firstFrame(c, "orchestration.launchThread", {
        commandId: "init-" + threadId,
        projectId,
        threadId,
        title: "Titled " + threadId,
        modelSelection: { instanceId: "codex", model: "fixture" },
        workspaceStrategy: folder
          ? { type: "existing_worktree", worktreePath: folder }
          : { type: "root" },
        interactionMode: "default",
        runtimeMode: "auto",
      }),
    ).projection.thread;
  const task = (db, id, project, thread) =>
    db
      .prepare(
        `INSERT INTO scheduled_tasks(task_id,title,prompt,enabled,schedule_json,project_id,thread_id,workspace_strategy_json,model_selection_json,runtime_mode,interaction_mode,created_by,creation_source,created_at,updated_at,last_run_status,run_count)
 VALUES(?,?,?,0,'{"type":"manual"}',?,?,'{"type":"root"}','{"model":"fixture","instanceId":"codex"}','auto','default','user','web',?,?,'idle',0)`,
      )
      .run(id, id, id, project, thread, at, at);
  const state = (db, label) => {
    check(
      label + " threads",
      db
        .prepare(
          "select thread_id,project_id,json_extract(payload_json,'$.projectId') as wire, json_extract(payload_json,'$.worktreePath') as folder,archived_at from orchestration_v2_projection_threads order by thread_id",
        )
        .all(),
    );
    check(
      label + " tasks",
      db
        .prepare(
          "select task_id,project_id,thread_id,updated_at from scheduled_tasks order by task_id",
        )
        .all(),
    );
    check(
      label + " adoptions",
      db
        .prepare(
          "select stream_id,actor_kind,event_type,command_id,metadata_json,payload_json from orchestration_events where command_id like 'scratch-promotion:%' order by sequence",
        )
        .all()
        .map(({ metadata_json, payload_json, ...r }) => ({
          ...r,
          meta: JSON.parse(metadata_json),
          payload: JSON.parse(payload_json),
        })),
    );
  };
  let scratch, folder, promoted;
  await withServer(binary, home, async (db, _, c) => {
    scratch = ok(await firstFrame(c, "projects.ensureScratch", {})).projectId;
    allocated.set(scratch, "$scratch");
    const scopes = db
      .prepare("select scopes from auth_sessions limit 1")
      .get().scopes;
    db.prepare("update auth_sessions set scopes=?").run(
      '["orchestration:read"]',
    );
    for (const [i, id] of [undefined, " ", "unknown"].entries())
      check("restricted " + i, await call(c, id));
    db.prepare("update auth_sessions set scopes=?").run(scopes);
    check("missing", await call(c, "unknown"));
    const ordinary = path.join(home, "regular");
    await mkdir(ordinary);
    ok(
      await firstFrame(c, "projects.mutate", {
        type: "project.create",
        commandId: "outside",
        projectId: "outside",
        workspaceRoot: ordinary,
        title: "Project",
      }),
    );
    await launch(c, "outside", "regular");
    check("not scratch", await call(c, "regular"));
    await launch(c, scratch, "external", ordinary);
    check("external folder", await call(c, "external"));
    await launch(
      c,
      scratch,
      "missing-dir",
      path.join(home, "scratch", "missing-dir"),
    );
    check("missing thread directory", await call(c, "missing-dir"));
    const main = await launch(c, scratch, "main");
    folder = main.worktreePath;
    await writeFile(path.join(folder, "retained.txt"), "retain");
    await launch(c, scratch, "sibling", folder);
    await launch(c, scratch, "archived", folder);
    ok(
      await firstFrame(c, "orchestration.dispatchCommand", {
        type: "thread.archive",
        threadId: "archived",
        commandId: "archive",
      }),
    );
    await launch(c, scratch, "other-folder");
    for (const id of ["main", "sibling", "archived", "other-folder"])
      task(db, "task-" + id, scratch, id);
    task(db, "unbound", scratch, null);
    runRow(db, "archived", "in-flight", 1, "running", at, null);
    check("busy archived sibling", await call(c, "main"));
    check(
      "busy does not create",
      db
        .prepare(
          "select count(*) as n from projection_projects where workspace_root=?",
        )
        .get(folder).n,
    );
    db.prepare(
      "delete from orchestration_v2_projection_runs where run_id=?",
    ).run("in-flight");
    const pending = {
      id: "gate",
      nodeId: "node",
      providerTurnId: null,
      nativeRequestRef: null,
      kind: "user_input",
      status: "pending",
      responseCapability: { type: "message" },
      createdAt: at,
      resolvedAt: null,
    };
    db.prepare(
      "insert into orchestration_v2_projection_runtime_requests(runtime_request_id,thread_id,node_id,kind,status,created_at,payload_json) values('gate','sibling','node','user_input','pending',?,?)",
    ).run(at, JSON.stringify(pending));
    check("pending input blocks promotion", await call(c, "main"));
    db.prepare(
      "delete from orchestration_v2_projection_runtime_requests where runtime_request_id='gate'",
    ).run();
    db.exec(
      "CREATE TRIGGER stop_project BEFORE INSERT ON projection_projects BEGIN SELECT RAISE(ABORT,'project failure'); END",
    );
    check("create failure", await call(c, "main"));
    db.exec("DROP TRIGGER stop_project");
    db.exec(
      "CREATE TRIGGER stop_task_move BEFORE UPDATE OF project_id ON scheduled_tasks BEGIN SELECT RAISE(ABORT,'task failure'); END",
    );
    check("task write rejects", await call(c, "main"));
    promoted = db
      .prepare(
        "select project_id from projection_projects where workspace_root=?",
      )
      .get(folder).project_id;
    allocated.set(promoted, "$promoted");
    state(db, "failed task move");
    db.exec("DROP TRIGGER stop_task_move");
    db.exec(
      "CREATE TRIGGER stop_adopt BEFORE UPDATE ON orchestration_v2_projection_threads WHEN OLD.thread_id='sibling' AND NEW.project_id != OLD.project_id BEGIN SELECT RAISE(ABORT,'sibling failure'); END",
    );
    const partial = await call(c, "main");
    assert.equal(partial._tag, "Failure", JSON.stringify(partial));
    check("partial sibling failure", partial);
    state(db, "partial");
  });
  await withServer(binary, home, async (db, _, c) => {
    db.exec("DROP TRIGGER stop_adopt");
    assert.equal(ok(await call(c, "main")).projectId, promoted);
    state(db, "resumed");
    let r = await call(c, "archived");
    check("replay archived", r);
    assert.equal(ok(r).projectId, promoted);
    check(
      "no replay events",
      db
        .prepare(
          "select count(*) as n from orchestration_events where command_id like 'scratch-promotion:%'",
        )
        .get().n,
    );
    check(
      "original file untouched",
      await readFile(path.join(folder, "retained.txt"), "utf8"),
    );
    const src = await launch(c, scratch, "parallel");
    const many = await Promise.all([call(c, "parallel"), call(c, "parallel")]);
    check(
      "concurrent owner",
      many.map(ok).every((x) => x.projectId === many[0].value.projectId),
    );
    check(
      "concurrent folder",
      db
        .prepare(
          "select count(*) as n from projection_projects where workspace_root=?",
        )
        .get(src.worktreePath).n,
    );
    const link = path.join(home, "scratch-alias");
    await symlink(path.join(home, "scratch"), link, "dir");
    await mkdir(path.join(link, "new"));
    await launch(c, scratch, "alias", path.join(link, "new"));
    const alias = ok(await call(c, "alias"));
    check(
      "symlink parent accepted",
      db
        .prepare(
          "select workspace_root from projection_projects where project_id=?",
        )
        .get(alias.projectId),
    );
  });
  if (reference) assert.equal(seen.length, reference.length);
  return seen;
}
try {
  const expected = await exercise(official);
  await rm(home, { recursive: true, force: true });
  await mkdir(home);
  await exercise(go, expected);
  console.log(expected.length + " matching Scratch promotion observations");
} finally {
  await rm(home, { recursive: true, force: true });
}
