import assert from "node:assert/strict";
import { writeFile } from "node:fs/promises";
import { until } from "./server-fixture.mjs";

export async function checkRestart({ db, call, dispatch, frames, gate, nextGate, refused, delayed }) {
  const run = () => JSON.parse(db.prepare(
    "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id='agent'",
  ).get().payload_json);
  const original = run();
  const message = "replacement";
  const starts = () => frames().filter(([method]) => method === "turn/start");
  let messageId;
  if (refused) {
    messageId = "replacement-via-rpc";
    const payload = {
      type: "message.dispatch", threadId: "agent", commandId: "restart-live", messageId,
      text: message, attachments: [], createdBy: "user", creationSource: "web",
      dispatchMode: { type: "start_immediately" }, deliveryIntent: "restart",
    };
    const receipt = await dispatch("orchestration.dispatchCommand", payload);
    assert.deepEqual(await dispatch("orchestration.dispatchCommand", payload), receipt);
  } else {
    const args = { threadId: "agent", mode: "restart", clientRequestId: "restart-live", message };
    const reply = await call("restart live", args, "t3_thread_send");
    assert.equal(reply.isError, false, reply.content[0].text);
    const sent = reply.structuredContent;
    assert.equal(sent.delivery, "restarted");
    assert.equal(sent.status, "starting");
    assert.equal(sent.runId, original.id);
    assert.deepEqual((await call("restart replay", args, "t3_thread_send")).structuredContent, sent);
    messageId = sent.messageId;
  }
  const after = run();
  assert.equal(after.id, original.id);
  assert.equal(after.userMessageId, messageId);
  assert.notEqual(after.activeAttemptId, original.activeAttemptId);
  const events = db.prepare(
    "SELECT event_type FROM orchestration_events WHERE command_id LIKE '%restart-live' ORDER BY sequence",
  ).all().map((e) => e.event_type);
  await until(() => frames().some(([m]) => m === "turn/interrupt"), "old provider turn interrupted");
  if (!refused) {
    if (delayed) {
      await until(() => frames().filter(([m]) => m === "turn/interrupt").length >= 2, "unacknowledged restart retried");
    }
    assert.equal(starts().length, 1);
    await writeFile(gate, "go");
  }
  await until(() => starts().length === 2, "replacement delivered");
  const effects = () => db.prepare(
    "SELECT status FROM orchestration_v2_effect_outbox WHERE effect_type='provider-turn.restart'",
  ).all().map((e) => e.status);
  await until(() => effects()[0] === "succeeded", "replacement acknowledged");
  assert.deepEqual(effects(), ["succeeded"]);
  assert.equal(run().status, "running");
  assert.equal(starts()[0][1].threadId, starts()[1][1].threadId);
  const prompt = starts()[1][1].input[0].text;
  assert.equal(prompt, refused ? message : '[T3 Code: the agent in T3 thread "agent" sent this message, not the user.]\n\n' + message);
  await writeFile(gate, "go");
  await writeFile(nextGate, "go");
  await until(() => run().status === "completed", "replacement completed");
  const attempts = db.prepare(
    "SELECT status,attempt_ordinal,payload_json FROM orchestration_v2_projection_run_attempts WHERE run_id=? ORDER BY attempt_ordinal",
  ).all(original.id).map((a) => [a.attempt_ordinal, a.status, JSON.parse(a.payload_json).reason]);
  const turns = db.prepare(
    "SELECT status FROM orchestration_v2_projection_provider_turns WHERE thread_id='agent' ORDER BY ordinal",
  ).all().map((t) => t.status);
  assert.deepEqual(attempts, [[1, "superseded", "initial"], [2, "completed", "steering_restart"]]);
  assert.deepEqual(turns, ["interrupted", "completed"]);
  const trace = frames().map(([m]) => m).filter((m) => ["turn/start", "turn/interrupt", "thread/start", "thread/resume"].includes(m));
  const interrupts = delayed ? ["turn/interrupt", "turn/interrupt"] : ["turn/interrupt"];
  assert.deepEqual(trace, ["thread/start", "turn/start", ...interrupts, "turn/start"]);
  return { events, attempts, turns, trace, prompt };
}
