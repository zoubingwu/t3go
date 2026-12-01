import assert from "node:assert/strict";
import { at, item, runRow, thread } from "./thread-fixture.mjs";
import { message, set } from "./queue-fixture.mjs";
import { until } from "./server-fixture.mjs";
import { childTask } from "./native-stop-fixture.mjs";

export async function checkChildReads(db, call, dispatch, releaseProvider) {
  const parent = "agent",
    child = "review";
  const get = (table, key, id) =>
    JSON.parse(
      db
        .prepare(
          "SELECT payload_json FROM orchestration_v2_projection_" + table + " WHERE " + key + "=?",
        )
        .get(id).payload_json,
    );
  let parentRun = db
    .prepare("SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id=?")
    .get(parent).run_id;
  const providerThreadId = get("runs", "run_id", parentRun).providerThreadId;
  const wake = "wake";
  const read = async (args = {}) => {
    const result = await call("read child", { threadId: child, ...args }, "t3_thread_read");
    assert.equal(result.isError, false, result.content[0].text);
    return result.structuredContent;
  };
  const events = () =>
    db
      .prepare(
        "SELECT event_type FROM orchestration_events WHERE command_id LIKE '%:thread-read-acknowledge:%' ORDER BY sequence",
      )
      .all()
      .map((e) => e.event_type);
  thread(db, child);
  const lineage = {
    rootThreadId: parent,
    parentThreadId: parent,
    relationshipToParent: "subagent",
  };
  const addReport = (task, ordinal) => {
    const run = "run:" + task;
    runRow(db, child, run, ordinal, "completed", at, at);
    set(db, "runs", "run_id", run, { delegatedTaskId: task });
    childTask(db, parent, parentRun, task, child, "completed", false);
    item(
      db,
      child,
      task + "-answer",
      ordinal * 100,
      "assistant_message",
      {
        messageId: "message-" + task,
        streaming: false,
        text: "Report from " + task,
      },
      run,
    );
    return {
      id: "transfer-" + task,
      type: "subagent_result",
      sourceThreadId: child,
      targetThreadId: parent,
      sourcePoint: { threadId: child, runId: run },
      basePoint: null,
      sourceProviderInstanceId: "codex",
      targetProviderInstanceId: "codex",
      targetRunId: null,
      status: "pending",
      resolution: null,
      createdBy: "system",
      error: null,
      createdAt: at,
      updatedAt: at,
      consumedAt: null,
    };
  };
  const publish = (transfer) =>
    db
      .prepare(`INSERT INTO orchestration_v2_projection_context_transfers
    (context_transfer_id,source_thread_id,target_thread_id,type,status,updated_at,payload_json)
    VALUES (?,?,?,'subagent_result','pending',?,?)`)
      .run(transfer.id, child, parent, at, JSON.stringify(transfer));
  // Accepting one delivery can release its sibling into an already running provider turn.
  childTask(db, parent, parentRun, "interruptible", child, "completed", false);
  set(db, "subagents", "subagent_id", "interruptible", {
    completionWake: "always",
    completionDelivery: { state: "pending", observedByRunId: null },
  });
  db.prepare(
    "UPDATE orchestration_v2_projection_subagents SET completion_delivery_state='pending' WHERE subagent_id='interruptible'",
  ).run();
  const seed = { parentRunId: parentRun, generation: 1, taskIds: ["seed"] };
  set(db, "runs", "run_id", parentRun, {
    delegatedCompletion: {
      disposition: "open",
      nextGeneration: 2,
      delivery: { messageId: "seed", generation: 1, taskIds: seed.taskIds },
    },
  });
  message(db, parent, parentRun, { id: "seed", delegatedCompletion: seed });
  await dispatch("orchestration.dispatchCommand", {
    type: "notification.delivery.accept",
    threadId: parent,
    commandId: "accept-seed",
    messageId: "seed",
  });
  await until(
    () => get("subagents", "subagent_id", "interruptible").completionDelivery.state === "delivered",
    "delegated notification accepted by active provider",
  );
  const steered = db
    .prepare(
      `SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND json_extract(payload_json,'$.delegatedCompletion.taskIds[0]')='interruptible'`,
    )
    .all(parent);
  assert.equal(steered.length, 1);
  assert.equal(JSON.parse(steered[0].payload_json).runId, parentRun);
  assert.equal(get("runs", "run_id", parentRun).status, "running");
  const first = addReport("work", 1);
  set(db, "threads", "thread_id", child, { lineage });
  await read();
  assert.deepEqual(events(), []);
  publish(first);
  set(db, "threads", "thread_id", child, { lineage: { ...lineage, relationshipToParent: "fork" } });
  await read();
  assert.deepEqual(events(), []);
  set(db, "threads", "thread_id", child, { lineage });
  const short = await read({ maxCharsPerItem: 2 });
  assert.equal(short.items[0].textTruncated, true);
  const empty = await read({ itemId: "work-answer", textOffset: 99 });
  assert.equal(empty.items[0].text, "");
  assert.deepEqual(events(), []);

  set(db, "subagents", "subagent_id", "work", { result: null });
  const second = addReport("followup", 2);
  publish(second);
  runRow(db, parent, wake, 2, "queued", null, null);
  const ids = ["work", "followup"];
  const cohort = {
    disposition: "open",
    nextGeneration: 2,
    delivery: { generation: 1, messageId: "msg" + wake, taskIds: ids },
  };
  set(db, "runs", "run_id", parentRun, { delegatedCompletion: cohort });
  message(db, parent, wake, {
    createdBy: "system",
    creationSource: "server",
    delegatedCompletion: { parentRunId: parentRun, generation: 1, taskIds: ids },
  });
  await read({ itemId: "work-answer", textOffset: 4 });
  assert.deepEqual(get("subagents", "subagent_id", "work").completionDelivery, {
    state: "acknowledged",
    observedByRunId: parentRun,
  });
  assert.deepEqual(events(), ["subagent.updated", "run.updated", "message.updated"]);
  assert.deepEqual(get("runs", "run_id", parentRun).delegatedCompletion.delivery.taskIds, [
    "followup",
  ]);
  const rewritten = get("messages", "message_id", "msg" + wake);
  assert.deepEqual(rewritten.delegatedCompletion.taskIds, ["followup"]);
  assert.equal(
    rewritten.text,
    "Delegated task followup in child thread review [completed]:\nprevious result",
  );

  const notice = "turn-item:run:run%3Afollowup:signal:provider-stop-reason";
  item(db, child, notice, 201, "system_notice", { message: "Stopped by a hook." }, "run:followup");
  await read({ itemId: "followup-answer" });
  await read({ itemId: notice });
  assert.equal(events().length, 3);
  await read({ view: "activity" });
  assert.deepEqual(get("subagents", "subagent_id", "followup").completionDelivery, {
    state: "acknowledged",
    observedByRunId: parentRun,
  });
  assert.equal(get("runs", "run_id", parentRun).delegatedCompletion.delivery, null);
  assert.equal(get("runs", "run_id", wake).status, "cancelled");
  await read({ view: "activity" });
  assert.deepEqual(events(), [
    "subagent.updated",
    "run.updated",
    "message.updated",
    "subagent.updated",
    "run.updated",
    "run.updated",
  ]);
  // The idle credential can read a report, but cannot claim that a run observed it.
  await releaseProvider();
  await until(
    () => get("runs", "run_id", parentRun).status === "completed",
    "parent turn finished",
  );
  // A historical owner keeps these receipts independent of the live provider finishing its turn.
  parentRun = "idle-owner";
  runRow(db, parent, parentRun, 3, "completed", at, at);
  set(db, "runs", "run_id", parentRun, {
    delegatedCompletion: { disposition: "open", nextGeneration: 2, delivery: null },
  });
  const outstanding = (id, ordinal) => {
    publish(addReport(id, ordinal));
    const completionDelivery = { state: "pending", observedByRunId: null };
    set(db, "subagents", "subagent_id", id, { completionDelivery });
    db.prepare(
      "UPDATE orchestration_v2_projection_subagents SET completion_delivery_state='pending' WHERE subagent_id=?",
    ).run(id);
  };
  outstanding("late", 3);
  await read({ itemId: "late-answer" });
  assert.deepEqual(get("subagents", "subagent_id", "late").completionDelivery, {
    state: "claimed",
    observedByRunId: null,
  });
  const reserved = get("runs", "run_id", parentRun).delegatedCompletion;
  assert.equal(reserved.delivery.generation, 2);
  assert.equal(reserved.nextGeneration, 3);
  assert.deepEqual(reserved.delivery.taskIds, ["late"]);
  assert.match(reserved.delivery.messageId, /^message:thread:agent:ordinal:[0-9]+:[a-f0-9-]{36}$/);
  const accept = (commandId, messageId) =>
    dispatch("orchestration.dispatchCommand", {
      type: "notification.delivery.accept",
      threadId: parent,
      commandId,
      messageId,
    });
  const changes = (id) =>
    db
      .prepare("SELECT event_type FROM orchestration_events WHERE command_id=? ORDER BY sequence")
      .all(id)
      .map((e) => e.event_type);
  await accept("missing-delivery", "missing");
  assert.deepEqual(changes("missing-delivery"), ["thread.metadata-updated"]);
  outstanding("sibling", 5);
  const ownership = { parentRunId: parentRun, generation: 2, taskIds: ["late"] };
  message(db, parent, wake, { id: reserved.delivery.messageId, delegatedCompletion: ownership });
  const receipt = await accept("accept-late", reserved.delivery.messageId);
  assert.deepEqual(await accept("accept-late", reserved.delivery.messageId), receipt);
  assert.deepEqual(changes("accept-late"), ["subagent.updated", "subagent.updated", "run.updated"]);
  assert.equal(get("subagents", "subagent_id", "late").completionDelivery.state, "delivered");
  assert.equal(get("subagents", "subagent_id", "sibling").completionDelivery.state, "claimed");
  const successor = get("runs", "run_id", parentRun).delegatedCompletion;
  assert.equal(successor.nextGeneration, 4);
  assert.deepEqual(successor.delivery.taskIds, ["sibling"]);
  assert.equal(successor.delivery.generation, 3);
  await accept("old-delivery", reserved.delivery.messageId);
  assert.deepEqual(changes("old-delivery"), ["thread.metadata-updated"]);
  set(db, "runs", "run_id", parentRun, {
    delegatedCompletion: { ...reserved, disposition: "disposed", delivery: null },
  });
  outstanding("closed", 4);
  await read({ itemId: "closed-answer" });
  assert.deepEqual(get("subagents", "subagent_id", "closed").completionDelivery, {
    state: "disposed",
    observedByRunId: null,
  });
  // A real provider binding turns a new reservation into exactly one received prompt.
  set(db, "runs", "run_id", parentRun, {
    providerThreadId,
    delegatedCompletion: { disposition: "open", nextGeneration: 4, delivery: null },
  });
  outstanding("resume", 6);
  await read({ itemId: "resume-answer" });
  await until(
    () => get("subagents", "subagent_id", "resume").completionDelivery.state === "delivered",
    "parent received delegated result",
  );
  const sent = db
    .prepare(`SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND
    json_extract(payload_json,'$.delegatedCompletion.taskIds[0]')='resume'`)
    .all(parent);
  assert.equal(sent.length, 1);
  const received = JSON.parse(sent[0].payload_json);
  assert.equal(
    received.text,
    "Delegated task resume in child thread review [completed]:\nprevious result",
  );
  assert.equal(received.createdBy, "agent");
  assert.equal(received.creationSource, "server");
  await until(
    () => get("runs", "run_id", received.runId).status === "completed",
    "parent finished reading delegated result",
  );
  assert.equal(get("runs", "run_id", parentRun).delegatedCompletion.delivery, null);
  await dispatch("server.updateSettings", {
    patch: {
      projectSettingsOverrides: { p: { providerInstances: { codex: { enabled: false } } } },
    },
  });
  outstanding("disabled", 7);
  await read({ itemId: "disabled-answer" });
  await until(
    () => get("subagents", "subagent_id", "disabled").completionDelivery?.state === "disposed",
    "disabled provider released reservation",
  );
  assert.equal(get("runs", "run_id", parentRun).delegatedCompletion.delivery, null);
  assert.equal(
    db
      .prepare(
        "SELECT count(*) n FROM orchestration_events WHERE command_id LIKE 'command:fixture:delegated-completion:dispose-disabled:%' AND event_type='subagent.updated'",
      )
      .get().n,
    1,
  );
  return events();
}
