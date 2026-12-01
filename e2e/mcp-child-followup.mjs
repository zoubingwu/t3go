import { until } from "./server-fixture.mjs";
import assert from "node:assert/strict";
import { thread } from "./thread-fixture.mjs";
import { set } from "./queue-fixture.mjs";
import { childTask } from "./native-stop-fixture.mjs";

export async function checkChildFollowup(db, call, releaseChild) {
  const parent = "agent", child = "review", original = "previous-review";
  const owner = JSON.parse(db.prepare("SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=?").get(parent).payload_json);
  thread(db, child);
  set(db, "threads", "thread_id", child, {
    forkedFrom: { type: "node", threadId: parent, nodeId: original },
    lineage: { rootThreadId: parent, parentThreadId: parent, relationshipToParent: "subagent" },
  });
  childTask(db, parent, owner.id, original, child, "completed", false);
  const records = {}, sent = [];
  for (const mode of ["auto", "queue"]) {
    const args = { threadId: child, clientRequestId: "review-" + mode, message: "review again " + mode, mode };
    const send = async () => {
      const response = await call("follow up", args, "t3_thread_send");
      assert.equal(response.isError, false, response.content[0].text);
      return response.structuredContent;
    };
    const { taskId, runId, delivery } = await send();
    sent.push({ mode, taskId, runId });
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
  await releaseChild();
  for (const { mode, taskId, runId } of sent) {
    const current = () => JSON.parse(db.prepare("SELECT payload_json FROM orchestration_v2_projection_subagents WHERE subagent_id=?").get(taskId).payload_json);
    await until(() => current().completionDelivery.state === "delivered", "deliver " + mode + " result to active parent");
    const task = current();
    const result = mode === "auto" ? "Child task completed without an assistant result." : "Review complete.";
    assert.equal(task.result, result);
    assert.equal(task.status, "completed");
    const card = JSON.parse(db.prepare("SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND node_id=? AND type='subagent'").get(parent, taskId).payload_json);
    assert.equal(card.result, result);
    assert.equal(card.completedAt, task.completedAt);
    assert.equal(db.prepare("SELECT status FROM orchestration_v2_projection_nodes WHERE node_id=?").get(taskId).status, "completed");
    const transfers = db.prepare("SELECT payload_json FROM orchestration_v2_projection_context_transfers WHERE type='subagent_result' AND source_thread_id=? AND json_extract(payload_json,'$.sourcePoint.runId')=?").all(child, runId);
    assert.equal(transfers.length, 1);
    const t = JSON.parse(transfers[0].payload_json);
    const batch = db.prepare(`SELECT event_type FROM orchestration_events WHERE stream_id=? AND occurred_at=? AND command_id IS NULL ORDER BY sequence`).all(parent, t.createdAt).map(row => row.event_type);
    const resultEvents = batch.filter(kind => ["subagent.updated", "node.updated", "turn-item.updated", "context-transfer.created"].includes(kind));
    const end = resultEvents.indexOf("context-transfer.created");
    assert.deepEqual(resultEvents.slice(end - 3, end + 1), ["subagent.updated", "node.updated", "turn-item.updated", "context-transfer.created"]);
    assert.equal(t.targetRunId, owner.id);
    assert.equal(t.targetThreadId, parent);
    assert.equal(t.status, "consumed");
    assert.ok(t.sourcePoint.providerTurnRef.nativeId);
    assert.ok(t.sourcePoint.providerThreadRef.nativeId);
    assert.equal(Boolean(t.sourcePoint.turnItemId), mode === "queue");
    const messages = db.prepare(`SELECT m.payload_json FROM orchestration_v2_projection_messages m, json_each(m.payload_json,'$.delegatedCompletion.taskIds') task
      WHERE m.thread_id=? AND task.value=?`).all(parent, taskId);
    assert.equal(messages.length, 1);
    assert.ok(JSON.parse(messages[0].payload_json).text.includes(result));
    records[mode + " result"] = { status: task.status, result, delivery: task.completionDelivery, source: Object.keys(t.sourcePoint).sort() };
  }
  return records;
}
