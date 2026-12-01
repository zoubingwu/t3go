// Reopen persisted children with terminal runs before their results reached the parent.
import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { DatabaseSync } from "node:sqlite";
import { withServer, until } from "./server-fixture.mjs";
import { at, item, runRow, thread } from "./thread-fixture.mjs";
import { message, set } from "./queue-fixture.mjs";
import { childTask } from "./native-stop-fixture.mjs";

const [official, native] = process.argv.slice(2).map(p => resolve(p));
async function check(binary, reader) {
  const dir = await mkdtemp(join(tmpdir(), "t3go-recover-results-"));
  const parent = "owner", owner = "owner-run";
  try {
    await withServer(binary, dir, () => {});
    const db = new DatabaseSync(join(dir, "userdata/statev2.sqlite"));
    try {
      thread(db, parent);
      runRow(db, parent, owner, 1, "completed", at, at);
      set(db, "threads", "thread_id", parent, { archivedAt: at });
      db.prepare("UPDATE orchestration_v2_projection_threads SET archived_at=? WHERE thread_id=?").run(at, parent);
      for (const [child, status] of [["silent", "completed"], ["failed", "failed"], ["stopped", "interrupted"], ["continuation", "completed"], ["known", "completed"]]) {
        const task = "task-" + child, run = "run-" + child;
        thread(db, child, { type: "node", nodeId: task, threadId: parent });
        set(db, "threads", "thread_id", child, { lineage: { rootThreadId: parent, parentThreadId: parent, relationshipToParent: "subagent" } });
        childTask(db, parent, owner, task, child, child === "known" ? "completed" : "running", false);
        runRow(db, child, run, 2, status, at, at);
        if (child !== "known") set(db, "runs", "run_id", run, { delegatedTaskId: task });
        if (child === "failed" || child === "continuation") {
          const source = child === "failed" ? run : "earlier";
          if (child === "continuation") {
            runRow(db, child, source, 1, "completed", at, at);
            set(db, "runs", "run_id", source, { delegatedTaskId: task });
          }
          const id = "report-" + child;
          message(db, child, source, { id, role: "assistant", text: "Partial report", createdBy: "agent", creationSource: "provider" });
          item(db, child, "item-" + child, 1, "assistant_message", { messageId: id, text: "Partial report", streaming: false }, source);
        }
        if (child === "failed") item(db, child, "child-error", 2, "error", { failure: { class: "unknown", message: "Provider unavailable", code: null, retryable: null } }, run);
        if (child === "stopped") item(db, child, "turn-item:run:" + run + ":signal:provider-stop-reason", 1, "system_notice", { level: "warning", message: "Run stopped." }, run);
      }
    } finally { db.close(); }
    const read = async db => {
      const transfers = () => db.prepare("SELECT payload_json FROM orchestration_v2_projection_context_transfers WHERE type='subagent_result' ORDER BY source_thread_id").all();
      await until(() => transfers().length >= 5, "restore five unpublished child results");
      assert.equal(transfers().length, 5);
      return transfers().map(({ payload_json }) => {
        const transfer = JSON.parse(payload_json), child = transfer.sourceThreadId;
        const task = JSON.parse(db.prepare("SELECT payload_json FROM orchestration_v2_projection_subagents WHERE child_thread_id=?").get(child).payload_json);
        assert.equal(task.completionDelivery.state, "disposed");
        return [child, task.status, task.result, transfer.sourcePoint, transfer.targetRunId];
      });
    };
    const first = await withServer(binary, dir, read);
    assert.deepEqual(await withServer(reader, dir, read), first);
    return first;
  } finally { await rm(dir, { recursive: true, force: true }); }
}
const expected = await check(official, native);
assert.deepEqual(await check(native, official), expected);
console.log(expected.length + " recovered child results matched across both server restart orders.");
