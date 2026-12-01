// The caller is a live provider in an isolated server. Answers use its user's WebSocket.
import assert from "node:assert/strict";
import { outsideCall } from "./mcp-transport.mjs";
import { readFileSync, writeFileSync } from "node:fs";
import { join, dirname } from "node:path";
import { firstFrame, until } from "./server-fixture.mjs";

export async function linkRequestChecks(
  auth,
  db,
  threadId,
  token,
  client,
  environmentId,
  observations,
) {
  const tool = "t3_environment_link";
  const call = (args, credential = token) =>
    outsideCall(auth.base, credential, tool, args);
  const answer = (id, response) =>
    firstFrame(auth, "peerLinks.answerRequest", {
      threadId,
      turnItemId: id,
      answer: response,
    });
  const read = (id) =>
    JSON.parse(
      db
        .prepare(
          "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND turn_item_id=?",
        )
        .get(threadId, id).payload_json,
    );
  const success = async (args) => {
    const result = await call(args);
    assert.equal(result.isError, false, result.content[0].text);
    return result.structuredContent;
  };
  for (const [tag, bearer, args] of [
    ["outside caller", client, {}],
    ["limited thread", token, {}],
    ["invalid access", client, { requestedAccess: "wrong" }],
    ["invalid input", client, { hint: "  " }],
  ]) {
    const result = await call(args, bearer);
    assert.equal(result.isError, true, tag);
    observations["link request " + tag] = result.content;
  }
  const change = await firstFrame(auth, "orchestration.dispatchCommand", {
    type: "thread.runtime-mode.set",
    commandId: "permit-link",
    threadId,
    runtimeMode: "full-access",
  });
  assert.equal(change._tag, "Success", JSON.stringify(change));
  const conflict = await call({ environmentId, url: auth.base });
  assert.equal(JSON.parse(conflict.content[0].text).code, "invalid_request");
  observations["ambiguous link request"] = conflict.content;
  const linked = await success({ environmentId });
  assert.equal(linked.status, "linked");
  assert.equal(linked.environmentId, environmentId);
  observations["link already present"] = { ...linked, environmentId: "<peer>" };
  const ask = async (key, fields) => {
    const args = { clientRequestId: key, ...fields };
    const { turnItemId, status } = await success(args);
    assert.equal(status, "pending");
    assert(turnItemId.endsWith(":" + encodeURIComponent(key)));
    return { id: turnItemId, args };
  };
  const first = await ask("same / 🙂", {
    hint: " Peer ",
    reason: " Need help ",
    requestedAccess: "auto",
  });
  const second = await ask("second", { hint: "Peer", requestedAccess: "auto" });
  assert.deepEqual(await success({ ...first.args, reason: "changed" }), {
    status: "pending",
    turnItemId: first.id,
  });
  const card = read(first.id);
  assert.equal(card.hint, "Peer");
  assert.equal(card.reason, "Need help");
  assert.equal(card.status, "waiting");
  assert.equal(card.requestedAccess, "auto");
  assert(card.providerTurnId && card.runId && card.nodeId);
  assert.equal(
    db
      .prepare(
        "SELECT count(*) n FROM orchestration_events WHERE json_extract(payload_json,'$.id')=? AND event_type='turn-item.updated'",
      )
      .get(first.id).n,
    1,
  );
  observations["pending card and idempotent replay"] = Object.keys(card).sort();

  for (const [tag, request, response, status, outcome] of [
    [
      "declined",
      await ask("declined", { url: "https://test.invalid" }),
      { type: "decline" },
      "declined",
      "cancelled",
    ],
    [
      "missing",
      await ask("missing", { environmentId: "old" }),
      { type: "use-existing", environmentId: "old" },
      "failed",
      "failed",
    ],
    [
      "already linked",
      second,
      { type: "use-existing", environmentId },
      "linked",
      "completed",
    ],
  ]) {
    const res = await answer(request.id, response);
    assert.equal(res._tag, "Success", JSON.stringify(res));
    observations["link answer " + tag] = res;
    assert.equal(read(request.id).linkStatus, status);
    const replay = await success(request.args);
    assert.equal(replay.status, status);
    const repeated = await answer(request.id, response);
    assert.equal(repeated.cause[0].error.reason, "already_answered");
    const msgId = "message:link-request:" + request.id;
    const msg = JSON.parse(
      db
        .prepare(
          "SELECT payload_json FROM orchestration_v2_projection_messages WHERE message_id=?",
        )
        .get(msgId).payload_json,
    );
    assert.equal(msg.notification.outcome, outcome);
    assert.equal(msg.createdBy, "agent");
    assert.equal(msg.creationSource, "server");
    observations["link notice " + tag] = [
      repeated,
      msg.text.replaceAll(environmentId, "<peer>"),
      msg.notification,
    ];
  }
  assert.equal((await success(first.args)).status, "cancelled");
  observations["older matching card closed"] = true;
  const retry = await ask("retry", { hint: "later" });
  const done = await success({ ...retry.args, environmentId });
  assert.equal(done.status, "linked");
  assert.equal(read(retry.id).linkStatus, "linked");
  assert.equal(
    db
      .prepare(
        "SELECT count(*) n FROM orchestration_v2_projection_messages WHERE message_id=?",
      )
      .get("message:link-request:" + retry.id).n,
    0,
  );
  observations["link discovered during retry"] = true;
  observations["missing card in existing thread"] = await answer("missing", {
    type: "decline",
  });
  const late = await ask("late", { hint: "later" });
  const base = dirname(dirname(db.prepare("PRAGMA database_list").get().file));
  const log = join(base, "provider.log");
  const idle = () =>
    db
      .prepare(
        "SELECT count(*) n FROM orchestration_v2_projection_runs WHERE thread_id=? AND status IN ('preparing','queued','starting','running','waiting')",
      )
      .get(threadId).n === 0;
  writeFileSync(join(base, "provider-gate"), "go");
  await until(idle, "delivery of the three link notices");
  const delivered = readFileSync(log, "utf8")
    .split("\n")
    .filter(Boolean)
    .map(JSON.parse)
    .filter(([m]) => m === "turn/start")
    .map(([, v]) => JSON.stringify(v.input));
  for (const text of [
    "The user declined to link",
    "Linking old failed",
    "The user linked Peer",
  ])
    assert(
      delivered.some((v) => v.includes(text)),
      text,
    );
  await until(
    () =>
      !db
        .prepare(
          "SELECT 1 FROM orchestration_v2_effect_outbox WHERE thread_id=? AND status IN ('pending','running')",
        )
        .get(threadId) && idle(),
    "settled provider effects",
  );
  const lateReply = await answer(late.id, { type: "decline" });
  assert.equal(lateReply._tag, "Success", JSON.stringify(lateReply));
  await until(
    () =>
      idle() &&
      readFileSync(log, "utf8").includes(
        "The user declined to link a machine.",
      ),
    "notification wakes idle provider",
  );
  const eventRows = db
    .prepare(
      "SELECT event_type FROM orchestration_events WHERE command_id=? ORDER BY sequence",
    )
    .all("link-request:" + late.id + ":declined");
  observations["idle notice starts another provider turn"] = eventRows.map(
    (e) => e.event_type,
  );
  const rendered = JSON.parse(
    db
      .prepare(
        "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE turn_item_id=?",
      )
      .get(
        "turn-item:message:" +
          encodeURIComponent("message:link-request:" + late.id),
      ).payload_json,
  );
  assert.equal(rendered.type, "notification");
  assert.equal(rendered.outcome, "cancelled");
  observations["idle notification visible in timeline"] =
    Object.keys(rendered).sort();
}

export async function pairFromCard(
  owner,
  peer,
  remoteDB,
  threadId,
  observations,
) {
  const base = dirname(
    dirname(remoteDB.prepare("PRAGMA database_list").get().file),
  );
  const calls = readFileSync(join(base, "provider.log"), "utf8")
    .split("\n")
    .filter(Boolean)
    .map(JSON.parse);
  const headers = calls.find(([m]) => m === "thread/start")[1].config[
    "mcp_servers.t3-code"
  ].http_headers;
  const bearer = Object.entries(headers)
    .find(([k]) => k.toLowerCase() === "authorization")[1]
    .slice(7);
  const auth = await firstFrame(peer, "orchestration.dispatchCommand", {
    type: "thread.runtime-mode.set",
    threadId,
    commandId: "permit-reciprocal",
    runtimeMode: "full-access",
  });
  assert.equal(auth._tag, "Success");
  const { environmentId } = await (
    await fetch(owner.base + "/.well-known/t3/environment")
  ).json();
  const ask = async (key) => {
    const result = await outsideCall(peer.base, bearer, "t3_environment_link", {
      clientRequestId: key,
      hint: "Client",
      requestedAccess: "auto",
    });
    assert.equal(result.isError, false, result.content[0].text);
    return result.structuredContent.turnItemId;
  };
  const card = await ask("link with code");
  const response = await fetch(owner.base + "/api/auth/pairing-token", {
    method: "POST",
    headers: { cookie: owner.cookie, "content-type": "application/json" },
    body: JSON.stringify({ purpose: "peer-link", access: "auto" }),
  });
  const { credential } = await response.json();
  assert(credential);
  const fields = {
    threadId,
    turnItemId: card,
    answer: {
      type: "link",
      urls: [owner.base],
      access: "auto",
      pairingCode: credential,
    },
  };
  const answers = await Promise.all([
    firstFrame(peer, "peerLinks.answerRequest", fields),
    firstFrame(peer, "peerLinks.answerRequest", fields),
  ]);
  assert.equal(answers.filter((v) => v._tag === "Success").length, 1);
  assert.equal(
    answers.find((v) => v._tag === "Failure").cause[0].error.reason,
    "already_answered",
  );
  const stored = remoteDB
    .prepare(
      "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE turn_item_id=?",
    )
    .get(card).payload_json;
  assert.equal(
    JSON.parse(stored).linkedEnvironmentId,
    environmentId,
    JSON.parse(stored).failure,
  );
  assert.equal(JSON.parse(stored).linkedAccess, "auto");
  assert.equal(JSON.parse(stored).linkStatus, "linked");
  assert.equal(
    remoteDB
      .prepare(
        "SELECT count(*) n FROM orchestration_events WHERE instr(payload_json,?)>0",
      )
      .get(credential).n,
    0,
  );
  assert(
    remoteDB
      .prepare("SELECT 1 FROM peer_environment_links WHERE environment_id=?")
      .get(environmentId),
  );
  observations["one pairing and notice from two concurrent answers"] = true;
  const forgotten = await firstFrame(peer, "peerLinks.unlink", {
    environmentId,
  });
  assert.deepEqual(forgotten.value, { removed: true, endedThere: true });
  const lost = await firstFrame(peer, "peerLinks.answerRequest", {
    threadId: "absent",
    turnItemId: "absent",
    answer: { type: "decline" },
  });
  observations["absent thread for card answer"] = lost;
}
