// Compare planner rejections, validation before replay, and recovery from persisted receipts.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, realpath, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { thread } from "./thread-fixture.mjs";
import { firstFrame, withServer } from "./server-fixture.mjs";
async function exercise(binary, reference) {
  const base = await realpath(
    await mkdtemp(path.join(os.tmpdir(), "t3-receipts-")),
  );
  const at = (name) => path.join(base, name);
  const records = [];
  function check(label, value) {
    const normal = JSON.parse(JSON.stringify(value).replaceAll(base, "$BASE"));
    if (reference)
      assert.deepEqual([label, normal], reference[records.length], label);
    records.push([label, normal]);
  }
  const cmd = (op, commandId, projectId, fields) => ({
    type: "project." + op,
    commandId,
    projectId,
    ...fields,
  });
  const folder = { name: "tracked", path: at("external") };
  const fields = {
    title: "P",
    workspaceRoot: at("workspace"),
    trackedFolders: [folder],
  };
  const create = cmd("create", "created", "p", fields),
    bad = cmd("create", "conflict", "other", fields),
    duplicate = cmd("create", "duplicate", "p", fields);
  const update = cmd("update", "edited", "p", { trackFolders: [folder] });
  const script = (id) => ({
    id,
    name: "Run",
    command: "echo done",
    icon: "play",
    runOnWorktreeCreate: false,
  });
  const badScript = cmd("update", "script", "p", {
    scripts: [script("new.invalid")],
  });
  const erase = cmd("delete", "deleted", "p", { force: true });
  async function visit(db, _, c, afterRestart) {
    async function observe(label, p, tag = "Failure") {
      const ret = await firstFrame(c, "projects.mutate", p);
      assert.equal(ret._tag, tag, label + " " + JSON.stringify(ret));
      check(
        label,
        ret._tag === "Failure"
          ? ret
          : [
              ret.value.title,
              ret.value.trackedFolders,
              ret.value.projectIcon,
              ret.value.deletedAt !== null,
            ],
      );
      const row = db
        .prepare(
          "SELECT aggregate_kind,aggregate_id,command_type,result_sequence,status,error FROM orchestration_command_receipts WHERE command_id=?",
        )
        .get(p.commandId);
      check(label + " receipt", row ?? null);
      check(
        label + " events",
        db
          .prepare(
            "SELECT event_type,stream_version FROM orchestration_events WHERE command_id=? ORDER BY sequence",
          )
          .all(p.commandId),
      );
    }
    if (afterRestart) {
      await observe("replayed delete after restart", erase, "Success");
      await observe("rejection survives release of its workspace", bad);
      await observe(
        "new command may acquire released workspace",
        { ...bad, commandId: "fresh" },
        "Success",
      );
      await observe("original invariant survives restart", duplicate);
      return;
    }
    await observe("create", create, "Success");
    await observe("accepted replay", create, "Success");
    await observe("workspace conflict", bad);
    await observe("duplicate project id", duplicate);
    await observe(
      "missing workspace",
      cmd("create", "missing-root", "missing", {
        ...fields,
        workspaceRoot: at("absent"),
      }),
    );
    await observe(
      "file root with create-if-missing",
      cmd("create", "file-root", "file", {
        ...fields,
        workspaceRoot: at("file"),
        createWorkspaceRootIfMissing: true,
      }),
    );
    await observe(
      "unknown project update",
      cmd("update", "absent", "unknown", {}),
    );
    await observe(
      "unknown project delete",
      cmd("delete", "absent", "unknown", {}),
    );
    await observe(
      "reuse command across operations",
      cmd("update", create.commandId, "p", {}),
    );
    await observe("reuse command across projects", {
      ...create,
      projectId: "different",
    });
    const reserved = "thread-reserved";
    db.prepare(
      "INSERT INTO orchestration_command_receipts(command_id,aggregate_kind,aggregate_id,accepted_at,result_sequence,status,command_type) VALUES(?,'thread','other-thread',?,0,'accepted','thread.create')",
    ).run(reserved, new Date().toISOString());
    await observe("thread receipt during planned rejection", {
      ...create,
      commandId: reserved,
    });
    await observe(
      "thread receipt during planned success",
      cmd("update", reserved, "p", {}),
    );
    await observe("update", update, "Success");
    await observe("changed folder input on accepted replay", {
      ...update,
      trackFolders: [{ ...folder, path: at("missing") }],
    });
    await observe("replay after fixing input", update, "Success");
    await observe("script invariant", badScript);
    await observe("rejected command with now-valid input", {
      ...badScript,
      scripts: [script("valid")],
    });
    for (const [key, text, tag] of [
      ["three", "ABC", "Failure"],
      ["accents", "e\u0301B", "Success"],
      ["indic", "क्षक", "Success"],
    ]) {
      await observe(
        "monogram " + key,
        cmd("update", "icon-" + key, "p", {
          projectIcon: { kind: "monogram", text, color: "blue" },
        }),
        tag,
      );
    }
    await observe(
      "moving conflicts with existing root",
      cmd("create", "made-other", "second", {
        title: "Second",
        workspaceRoot: at("second"),
      }),
      "Success",
    );
    await observe(
      "refuse move",
      cmd("update", "move", "p", { workspaceRoot: at("second") }),
    );
    const http = async (label, body, auth = true) => {
      const r = await fetch(c.base + "/api/projects/mutate", {
        method: "POST",
        headers: {
          "content-type": "application/json",
          ...(auth ? { cookie: c.cookie } : {}),
        },
        body,
      });
      const raw = await r.text();
      let value = raw;
      if (raw) {
        value = JSON.parse(raw);
        assert.match(value.traceId, /^[0-9a-f]{32}$/);
        delete value.traceId;
      }
      check(label, [
        r.status,
        r.headers.get("content-type")?.split(";")[0] ?? null,
        value,
      ]);
    };
    await http("invalid json", "{");
    await http("invalid shape", '{"type":"project.create"}');
    await http("unauthenticated malformed", "{", false);
    await http("HTTP domain error", JSON.stringify(duplicate));
    await http(
      "HTTP normalization error",
      JSON.stringify(
        cmd("create", "http-bad-root", "other", {
          ...fields,
          workspaceRoot: at("absent"),
        }),
      ),
    );
    thread(db, "cascade-child");
    await observe("refuse nonempty project", { ...erase, force: false });
    const childCommand = erase.commandId + ":delete-thread:cascade-child";
    const reserve = db.prepare(`INSERT INTO orchestration_command_receipts
      (command_id,aggregate_kind,aggregate_id,accepted_at,result_sequence,status,command_type,error)
      VALUES(?,'thread','cascade-child',?,0,?,?,?)`);
    const free = () => db.prepare("DELETE FROM orchestration_command_receipts WHERE command_id=?").run(childCommand);
    reserve.run(childCommand, new Date().toISOString(), "accepted", "thread.create", null);
    await observe("child receipt belongs to another command", erase);
    free();
    reserve.run(childCommand, new Date().toISOString(), "rejected", "thread.delete", "fixture refusal");
    await observe("child receipt previously rejected", erase);
    free();
    db.exec(`CREATE TRIGGER refuse_child_event BEFORE INSERT ON orchestration_events
      WHEN NEW.stream_id='cascade-child' AND NEW.event_type='thread.deleted' BEGIN SELECT raise(ABORT,'injected'); END;`);
    await observe("child event failure", erase);
    db.exec("DROP TRIGGER refuse_child_event");
    thread(db, "another-child");
    thread(db, "archived-child");
    db.prepare("UPDATE orchestration_v2_projection_threads SET updated_at=?,payload_json=json_set(payload_json,'$.updatedAt',?) WHERE thread_id='cascade-child'")
      .run("2026-01-01T00:00:00.000Z", "2026-01-01T00:00:00.000Z");
    db.exec("UPDATE orchestration_v2_projection_threads SET archived_at=created_at,payload_json=json_set(payload_json,'$.archivedAt',created_at) WHERE thread_id='archived-child'");
    await observe("first delete", erase, "Success");
    const order = db.prepare("SELECT aggregate_id FROM orchestration_command_receipts WHERE command_type='thread.delete' AND status='accepted' ORDER BY rowid").all();
    assert.deepEqual(order.map((r) => r.aggregate_id), ["cascade-child", "another-child", "archived-child"]);
    await observe("retry delete", erase, "Success");
    await observe("old update after deletion", update);
    await observe("new deletion on deleted project", {
      ...erase,
      commandId: "again",
    });
  }
  try {
    for (const n of ["workspace", "external", "second"]) await mkdir(at(n));
    await writeFile(at("file"), "x");
    await withServer(binary, base, (...args) => visit(...args, false));
    await withServer(binary, base, (...args) => visit(...args, true));
    assert(!reference || records.length === reference.length);
    return records;
  } finally {
    await rm(base, { recursive: true, force: true });
  }
}
const [official, go] = process.argv.slice(2);
const ref = await exercise(official);
await exercise(go, ref);
console.log(
  ref.length + " matching project command, rejection and replay observations",
);
