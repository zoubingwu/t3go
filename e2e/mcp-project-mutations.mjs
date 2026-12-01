// Compare project writes, their on-disk effects and the state visible after restart.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, readFile, realpath, rm, writeFile } from "node:fs/promises";
import { existsSync } from "node:fs";
import { join } from "node:path";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { withServer, firstFrame, until } from "./server-fixture.mjs";
import { message } from "./queue-fixture.mjs";
import { at, thread, runRow } from "./thread-fixture.mjs";

async function exercise(binary) {
  const home = await realpath(await mkdtemp("/tmp/t3go-mcp-projects-"));
  const root = join(home, "workspace");
  const observations = [];
  let projectId, managedId;
  try {
    await withServer(binary, home, async (db, _get, auth) => {
      const token = await mcpClient(auth, "full-access");
      const reader = await mcpClient(auth, "read-only");
      async function call(op, args, credential = token, headers) {
        const result = await outsideCall(auth.base, credential, "t3_project_" + op, args, headers);
        const text = result.content[0].text;
        if (!result.isError) assert.deepEqual(JSON.parse(text), result.structuredContent);
        observations.push([
          op,
          result.isError,
          text
            .replaceAll(home, "<home>")
            .replace(/[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}/g, "<id>")
            .replace(/\d{4}-\d\d-\d\dT[\d:.]+Z/g, "<time>"),
        ]);
        return result.structuredContent;
      }
      for (const [op, args] of [
        ["create", { title: "denied" }],
        ["update", { projectId: "missing" }],
        ["delete", { projectId: "missing" }],
      ]) {
        await call(op, args, reader);
        await call(op, args, token, { "T3-Mode-Limit": "auto/default" });
      }
      await call("create", { title: "x", defaultModelSelection: null });
      await call("create", {
        title: "x",
        workspaceRoot: root,
        defaultModelSelection: { provider: "codex", model: "foo" },
      });
      const managed = await call("create", { title: "Managed", scripts: null });
      managedId = managed.id;
      assert.equal(managed.workspaceRoot, join(home, "projects", "managed"));
      const create = {
        title: " Workspace ",
        workspaceRoot: root,
        createWorkspaceRootIfMissing: true,
      };
      const project = await call("create", create);
      projectId = project.id;
      assert.match(projectId, /^mcp:/);
      await writeFile(join(root, "original"), "preserved");
      await call("create", create);
      const changes = {
        projectId,
        title: "Renamed",
        pinned: true,
        archived: true,
        autoPull: true,
        projectIcon: { kind: "emoji", emoji: "🥬" },
        defaultThreadEnvMode: "worktree",
        defaultModelSelection: {
          provider: "codex",
          model: "test",
          options: { z: true, a: " value " },
        },
      };
      await call("update", changes);
      await call("update", {
        projectId,
        title: null,
        projectIcon: null,
        defaultModelSelection: null,
      });
      await call("update", { projectId, trackedFolders: [{ path: ".", name: "Invalid" }] });
      const tracked = join(home, "tracked");
      await mkdir(tracked);
      await call("update", { projectId, trackedFolders: [{ path: tracked, name: "Tracked" }] });
      const scratch = await firstFrame(auth, "projects.ensureScratch", {});
      assert.equal(scratch._tag, "Success");
      await call("delete", { projectId: scratch.value.projectId, force: true });
      for (const [id, created, archived] of [
        ["older", "2026-01-01", null],
        ["newer", "2026-01-02", at],
      ]) {
        thread(db, id);
        const date = created + "T00:00:00.000Z";
        db.prepare(
          `UPDATE orchestration_v2_projection_threads SET project_id=?,created_at=?,archived_at=?,
          payload_json=json_set(payload_json,'$.projectId',?,'$.createdAt',?,'$.archivedAt',?) WHERE thread_id=?`,
        ).run(projectId, date, archived, projectId, date, archived, id);
      }
      runRow(db, "newer", "queued", 1, "queued", null, null);
      // A fork in a different project still shows the first run of the deleted source.
      const forkProject = await call("create", {
        title: "Fork",
        workspaceRoot: join(home, "fork"),
        createWorkspaceRootIfMissing: true,
      });
      const forkPoint = { type: "run", threadId: "newer", runId: "queued" };
      thread(db, "fork-thread", forkPoint, false, ["queued"]);
      db.prepare(
        "UPDATE orchestration_v2_projection_threads SET project_id=?,payload_json=json_set(payload_json,'$.projectId',?) WHERE thread_id='fork-thread'",
      ).run(forkProject.id, forkProject.id);
      db.prepare(
        `INSERT INTO orchestration_v2_projection_context_transfers
        (context_transfer_id,source_thread_id,target_thread_id,type,status,updated_at,payload_json)
        VALUES('fork-transfer','newer','fork-thread','fork','consumed',?,?)`,
      ).run(
        at,
        JSON.stringify({
          id: "fork-transfer",
          type: "fork",
          sourceThreadId: "newer",
          targetThreadId: "fork-thread",
          sourcePoint: forkPoint,
          basePoint: null,
          sourceProviderInstanceId: "codex",
          targetProviderInstanceId: "codex",
          targetRunId: null,
          status: "consumed",
          resolution: null,
          createdBy: "system",
          error: null,
          createdAt: at,
          updatedAt: at,
          consumedAt: at,
        }),
      );
      const files = join(home, "userdata", "attachments");
      await mkdir(files, { recursive: true });
      const saved = "newer-00000000-0000-4000-8000-000000000001";
      const disposable = "newer-00000000-0000-4000-8000-000000000002";
      for (const id of [saved, disposable]) await writeFile(join(files, id + ".png"), id);
      const image = (id) => ({
        type: "image",
        id,
        name: "image.png",
        mimeType: "image/png",
        sizeBytes: 10,
      });
      runRow(db, "newer", "later", 2, "completed", at, at);
      message(db, "newer", "queued", { attachments: [image(saved)] });
      message(db, "newer", "later", { attachments: [image(saved), image(disposable)] });
      const terminalDir = join(home, "userdata", "logs", "terminals");
      await mkdir(terminalDir, { recursive: true });
      const terminalLog = join(
        terminalDir,
        "terminal_" + Buffer.from("newer").toString("base64url") + ".log",
      );
      await writeFile(terminalLog, "history");
      db.prepare(
        `INSERT INTO scheduled_tasks(task_id,title,prompt,enabled,schedule_json,project_id,thread_id,workspace_strategy_json,model_selection_json,runtime_mode,interaction_mode,created_by,creation_source,created_at,updated_at,last_run_status,run_count)
        VALUES('automation','Title','Prompt',0,'{"type":"manual"}',?,'newer','{"type":"root"}','{"instanceId":"codex","model":"fixture"}','auto','default','user','web',?,?,'idle',0)`,
      ).run(projectId, at, at);
      db.exec(
        "INSERT INTO scheduled_task_webhook_replay_keys VALUES('automation','key','delivery',0)",
      );
      const remaining = () =>
        db
          .prepare(
            "SELECT thread_id FROM orchestration_v2_projection_threads WHERE project_id=? AND deleted_at IS NULL ORDER BY thread_id",
          )
          .all(projectId)
          .map((r) => r.thread_id);
      await call("delete", { projectId });
      assert.deepEqual(remaining(), ["newer", "older"]);
      db.exec(`CREATE TRIGGER refuse_older BEFORE INSERT ON orchestration_events
        WHEN NEW.stream_id='older' AND NEW.event_type='thread.deleted' BEGIN SELECT raise(ABORT,'injected'); END;`);
      const partial = await call("delete", { projectId, force: true });
      assert.equal(partial, undefined);
      assert.deepEqual(remaining(), ["older"]);
      db.exec("DROP TRIGGER refuse_older");
      const removed = await call("delete", { projectId, force: true });
      assert.ok(removed.deletedAt);
      assert.deepEqual(remaining(), []);
      const receipts = db
        .prepare(
          "SELECT aggregate_id FROM orchestration_command_receipts WHERE command_type='thread.delete' AND status='accepted' ORDER BY rowid",
        )
        .all();
      assert.deepEqual(
        receipts.map((r) => r.aggregate_id),
        ["newer", "older"],
      );
      await until(
        () => !existsSync(join(files, disposable + ".png")),
        "unshared attachment removed",
      );
      assert.equal(await readFile(join(files, saved + ".png"), "utf8"), saved);
      assert.equal(existsSync(terminalLog), false);
      for (const table of ["scheduled_tasks", "scheduled_task_webhook_replay_keys"]) {
        assert.equal(
          db.prepare("SELECT count(*) AS n FROM " + table + " WHERE task_id='automation'").get().n,
          0,
        );
      }
      assert.equal(
        db
          .prepare("SELECT status FROM orchestration_v2_projection_runs WHERE run_id='queued'")
          .get().status,
        "cancelled",
      );
      const deletion = {
        type: "project.delete",
        projectId: forkProject.id,
        commandId: "delete-fork",
        force: true,
      };
      const http = await fetch(auth.base + "/api/projects/mutate", {
        method: "POST",
        headers: { cookie: auth.cookie, "content-type": "application/json" },
        body: JSON.stringify(deletion),
      });
      assert.equal(http.status, 200);
      const forkTombstone = await http.json();
      assert.ok(forkTombstone.deletedAt);
      const replay = await firstFrame(auth, "projects.mutate", deletion);
      assert.equal(replay._tag, "Success");
      assert.deepEqual(replay.value, forkTombstone);
      await call("delete", { projectId: forkProject.id, force: true });
      await until(
        () => !existsSync(join(files, saved + ".png")),
        "attachment released by last fork",
      );
      await until(
        () =>
          db
            .prepare(
              "SELECT count(*) AS n FROM orchestration_v2_projection_threads WHERE project_id=? AND title='Deleted thread'",
            )
            .get(projectId).n === 2,
        "both deleted transcripts purged",
      );
      assert.equal(await readFile(join(root, "original"), "utf8"), "preserved");
      await call("update", { projectId, title: "Gone" });
    });
    await withServer(binary, home, async (_db, _get, auth) => {
      const token = await mcpClient(auth, "full-access");
      for (const [id, deleted] of [
        [projectId, true],
        [managedId, false],
      ]) {
        const result = await outsideCall(auth.base, token, "t3_project_read", { projectId: id });
        assert.equal(result.isError, deleted);
      }
    });
    return observations;
  } finally {
    await rm(home, { recursive: true, force: true, maxRetries: 5 });
  }
}
const [reference, candidate] = process.argv.slice(2);
const expected = await exercise(reference);
assert.deepEqual(await exercise(candidate), expected);
console.log(
  expected.length +
    " MCP project mutations matched, including workspace retention and restart reads.",
);
