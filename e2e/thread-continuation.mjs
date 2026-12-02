// Compare the workspace mutation and follow-up through the real RPC, stream and provider.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { thread, runRow, at } from "./thread-fixture.mjs";
import { seedActive, set } from "./queue-fixture.mjs";

const binaries = process.argv.slice(2).map((p) => resolve(p));
const root = await mkdtemp(join(tmpdir(), "t3-continuation-"));
const rpc = "orchestration.dispatchCommand";

async function exercise(first, restart, dir) {
  await mkdir(dir);
  const checkout = join(dir, "checkout");
  await mkdir(checkout);
  const env = await peerProvider(dir);
  const seen = {};
  const cmd = (id, threadId = id, extra = {}) => ({
    type: "thread.metadata.update",
    commandId: id,
    threadId,
    expectedBranch: null,
    branch: "feature",
    worktreePath: checkout,
    continuation: { messageId: "msg/" + id, text: " continue " + id + " " },
    ...extra,
  });
  const normalize = (value) =>
    JSON.parse(
      JSON.stringify(value, (_, v) =>
        typeof v === "string"
          ? v
              .replaceAll(dir, "<root>")
              .replace(/^(?:\d{4}-\d{2}-\d{2}T[0-9:.]+Z)$/, "TIME")
              .replace(/^(event:thread:.*:)[a-f\d-]{36}$/, "$1UUID")
          : v,
      ),
    );
  function events(db, id) {
    return db
      .prepare(
        "SELECT sequence,event_id,event_type,stream_id,metadata_json,payload_json FROM orchestration_events WHERE command_id=? ORDER BY sequence",
      )
      .all(id);
  }
  await withServer(
    first,
    dir,
    async (db, _, auth) => {
      const socket = await connect(auth),
        other = await connect(auth);
      try {
        assert.equal(
          (
            await socket.call("projects.mutate", {
              type: "project.create",
              projectId: "p",
              commandId: "p",
              title: "Project",
              workspaceRoot: dir,
            })
          )._tag,
          "Success",
        );
        for (const id of ["busy", "missing", "race", "fault"]) seedActive(db, id, "running");
        for (const id of ["idle", "held", "archived", "native", "empty", "stale"]) thread(db, id);
        runRow(db, "held", "old", 1, "queued", null, null);
        set(db, "runs", "run_id", "old", { queueHeld: true });
        set(db, "threads", "thread_id", "archived", { archivedAt: at });
        db.prepare(
          "UPDATE orchestration_v2_projection_threads SET archived_at=? WHERE thread_id='archived'",
        ).run(at);
        set(db, "threads", "thread_id", "native", {
          creationSource: "provider",
          lineage: {
            rootThreadId: "parent",
            parentThreadId: "parent",
            relationshipToParent: "subagent",
          },
        });
        const call = async (input, success) => {
          const res = await socket.call(rpc, input);
          assert.equal(res._tag, success ? "Success" : "Failure", JSON.stringify(res));
          const rows = events(db, input.commandId);
          const receipt = db
            .prepare(
              "SELECT status,command_type,error,result_sequence FROM orchestration_command_receipts WHERE command_id=?",
            )
            .get(input.commandId);
          if (success) {
            assert.equal(receipt.result_sequence, res.value.sequence);
            assert.equal(rows.at(-1).sequence, res.value.sequence);
            assert.equal(rows[0].event_type, "thread.metadata-updated");
          } else {
            assert.equal(rows.length, 0);
            seen[input.commandId + " error"] = res;
          }
          seen[input.commandId + " receipt"] = receipt
            ? [receipt.status, receipt.command_type, receipt.error]
            : null;
          seen[input.commandId + " events"] = rows.map((r) => [
            r.event_id,
            r.event_type,
            r.stream_id,
            JSON.parse(r.metadata_json),
            JSON.parse(r.payload_json),
          ]);
          const effects = db
            .prepare(
              "SELECT effect_id,payload_json FROM orchestration_v2_effect_outbox WHERE command_id=? ORDER BY effect_id",
            )
            .all(input.commandId);
          seen[input.commandId + " effects"] = effects.map((r) => [
            r.effect_id,
            JSON.parse(r.payload_json),
          ]);
          return res;
        };
        const stream = other.stream("orchestration.subscribeThread", {
          threadId: "busy",
          requestCompletionMarker: true,
        });
        await until(() => stream.list.some((v) => v.kind === "synchronized"), "busy synchronized");
        const busy = await call(cmd("busy"), true);
        await until(
          () => stream.list.some((v) => v.kind === "event" && v.sequence === busy.value.sequence),
          "queued follow-up visible",
        );
        seen["busy stream"] = stream.list.filter((v) => v.kind === "event").map((v) => v.event);
        stream.stop();
        assert.deepEqual(
          await socket.call(
            rpc,
            cmd("busy", "busy", {
              branch: "wrong",
              continuation: { messageId: "extra", text: "extra" },
            }),
          ),
          busy,
        );
        await call(cmd("missing"), false);
        await call(cmd("absent"), false);
        await call(cmd("native"), false);
        await call(cmd("stale", "stale", { expectedBranch: "old" }), false);
        const parallel = await Promise.all([
          socket.call(rpc, cmd("race")),
          other.call(rpc, cmd("race")),
        ]);
        assert.deepEqual(parallel[0], parallel[1]);
        assert.equal(
          events(db, "race").filter((v) => v.event_type === "message.updated").length,
          1,
        );
        db.exec(
          "CREATE TRIGGER reject_followup BEFORE INSERT ON orchestration_v2_projection_messages WHEN NEW.message_id='msg/fault' BEGIN SELECT RAISE(ABORT,'follow-up rejected'); END",
        );
        await call(cmd("fault"), false);
        assert.equal(
          db
            .prepare(
              "SELECT json_extract(payload_json,'$.branch') branch FROM orchestration_v2_projection_threads WHERE thread_id='fault'",
            )
            .get().branch,
          null,
        );
        db.exec("DROP TRIGGER reject_followup");
        await call(cmd("fault"), true);
        for (const id of ["idle", "held", "archived", "empty"]) {
          const input = cmd(id);
          if (id === "empty") input.continuation.text = "";
          await call(input, true);
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_effect_outbox WHERE command_id=? AND status='succeeded'",
                )
                .get(id),
            "provider acknowledged " + id,
          );
        }
        const frames = readFileSync(env.T3GO_FIXTURE_LOG, "utf8")
          .trim()
          .split("\n")
          .map(JSON.parse);
        const target = frames.find(
          ([method, p]) =>
            method === "turn/start" && p.input.some((v) => v.text?.includes("continue idle")),
        );
        assert.ok(target, "continue idle reached provider");
        assert.equal(target[1].cwd, checkout);
        await writeFile(env.T3GO_FIXTURE_GATE, "done");
        await until(
          () =>
            db
              .prepare(
                "SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id='idle' AND status='completed'",
              )
              .get(),
          "idle run completed",
        );
      } finally {
        socket.close();
        other.close();
      }
    },
    env,
  );
  await withServer(
    restart,
    dir,
    async (db, _, auth) => {
      for (const id of ["busy", "idle", "fault", "missing"]) {
        const before = events(db, id);
        const receipt = db
          .prepare(
            "SELECT status,result_sequence FROM orchestration_command_receipts WHERE command_id=?",
          )
          .get(id);
        const result = await firstFrame(auth, rpc, cmd(id));
        if (receipt.status === "accepted")
          assert.deepEqual(result, {
            _tag: "Success",
            value: { sequence: receipt.result_sequence },
          });
        else seen[id + " restart rejection"] = result;
        assert.deepEqual(events(db, id), before);
      }
    },
    env,
  );
  return normalize(seen);
}

try {
  assert.equal(binaries.length, 2);
  let ref;
  for (const [i, first] of binaries.entries())
    for (const [j, restart] of binaries.entries()) {
      const actual = await exercise(first, restart, join(root, i + "-" + j));
      if (!ref) ref = actual;
      else for (const key of Object.keys(ref)) assert.deepEqual(actual[key], ref[key], key);
    }
  console.log(
    Object.keys(ref).length +
      " workspace continuation comparisons across four restart combinations",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
