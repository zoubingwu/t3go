import assert from "node:assert/strict";
import { thread } from "./thread-fixture.mjs";
import { set } from "./queue-fixture.mjs";
import { childTask } from "./native-stop-fixture.mjs";

export async function checkChildFollowup(db, call) {
  const parent = "agent", child = "review", original = "previous-review";
  const owner = JSON.parse(db.prepare("SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=?").get(parent).payload_json);
  thread(db, child);
  set(db, "threads", "thread_id", child, {
    forkedFrom: { type: "node", threadId: parent, nodeId: original },
    lineage: { rootThreadId: parent, parentThreadId: parent, relationshipToParent: "subagent" },
  });
  childTask(db, parent, owner.id, original, child, "completed", false);
  const records = {};
  for (const mode of ["auto", "queue"]) {
    const args = { threadId: child, clientRequestId: "review-" + mode, message: "review again " + mode, mode };
    const send = async () => {
      const response = await call("follow up", args, "t3_thread_send");
      assert.equal(response.isError, false, response.content[0].text);
      return response.structuredContent;
    };
    const { taskId, runId, delivery } = await send();
    assert.equal(delivery, mode === "auto" ? "started" : "queued");
    assert.equal((await send()).taskId, taskId);
    const task = JSON.parse(db.prepare("SELECT payload_json FROM orchestration_v2_projection_subagents WHERE subagent_id=?").get(taskId).payload_json);
    assert.equal(task.runId, owner.id);
    assert.equal(task.parentNodeId, owner.rootNodeId);
    assert.equal(task.childThreadId, child);
    assert.equal(task.prompt, args.message);
    assert.equal(task.completionWake, "always");
    assert.deepEqual(task.completionDelivery, { state: "pending", observedByRunId: null });
    assert.equal(db.prepare("SELECT json_extract(payload_json,'$.delegatedTaskId') AS task FROM orchestration_v2_projection_runs WHERE run_id=?").get(runId).task, taskId);
    const events = db.prepare("SELECT stream_id,event_type FROM orchestration_events WHERE command_id LIKE ? ORDER BY sequence").all("%:thread-send:" + args.clientRequestId);
    assert.deepEqual(events.slice(-4).map(e => [e.stream_id, e.event_type]), [
      [child, "run.updated"], [parent, "node.updated"], [parent, "subagent.updated"], [parent, "turn-item.updated"],
    ]);
    records[mode] = { delivery, events, state: task.status, model: task.modelSelection };
  }
  assert.equal(db.prepare("SELECT count(*) AS n FROM orchestration_v2_projection_subagents WHERE child_thread_id=?").get(child).n, 3);
  return records;
}
