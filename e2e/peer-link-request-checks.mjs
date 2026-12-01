// The caller is a live provider in an isolated server. Answers use its user's WebSocket.
import assert from "node:assert/strict";
import { createServer } from "node:http";
import { once } from "node:events";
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

  // An interrupt marker can be durable before the provider acknowledges Stop.
  const marker = {
    ...card,
    id: "fixture-stop",
    type: "run_interrupt_request",
    status: "pending",
    message: "Stop",
  };
  db.prepare(
    "INSERT INTO orchestration_v2_projection_turn_items(turn_item_id,thread_id,run_id,node_id,ordinal,type,status,updated_at,payload_json) VALUES(?,?,?,?,?,?,?,?,?)",
  ).run(
    marker.id,
    threadId,
    card.runId,
    card.nodeId,
    card.ordinal + 7,
    marker.type,
    marker.status,
    card.updatedAt,
    JSON.stringify(marker),
  );
  const clean = (text) =>
    text
      .replaceAll(card.runId, "<run>")
      .replaceAll(first.id.split(":").at(-2), "<namespace>");
  for (const label of ["stopped", "replayed"]) {
    const result = await call({ clientRequestId: "after-stop" });
    if (!result.isError) throw Error("Stop must prevent another card");
    observations["request after stop " + label] = clean(result.content[0].text);
  }
  db.prepare(
    "DELETE FROM orchestration_v2_projection_turn_items WHERE turn_item_id=?",
  ).run(marker.id);
  const resultAfterMarker = await call({ clientRequestId: "after-stop" });
  observations["rejected link key survives stop marker"] =
    resultAfterMarker.isError
      ? clean(resultAfterMarker.content[0].text)
      : "pending";
  const legacy = await ask("legacy", { url: "http://127.0.0.1:1" });
  db.prepare(
    "UPDATE orchestration_v2_projection_turn_items SET payload_json=json_set(payload_json,'$.environmentId','old-id') WHERE turn_item_id=?",
  ).run(legacy.id);
  const legacyAnswer = await answer(legacy.id, {
    type: "link",
    environmentId: "old-id",
    urls: [auth.base],
    access: "auto",
    pairingCode: "unused-fixture",
  });
  assert.equal(legacyAnswer._tag, "Success");
  assert.equal(
    read(legacy.id).failure,
    "This request is from before an update. Ask for the link again.",
  );
  observations["legacy address and identity never reused"] = true;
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
  const racing = await ask("racing", { hint: "test host" });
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
  let accept;
  const arrived = new Promise((resolve) => {
    accept = resolve;
  });
  let reply;
  const server = createServer((req, res) => {
    reply = res;
    accept();
  }).listen(0, "127.0.0.1");
  await once(server, "listening");
  try {
    const pending = answer(racing.id, {
      type: "link",
      urls: ["http://127.0.0.1:" + server.address().port],
      access: "read-only",
      pairingCode: "fixture",
    });
    await Promise.race([
      arrived,
      pending.then(() => {
        throw Error("peer answered before discovery");
      }),
    ]);
    const stopped = await firstFrame(auth, "orchestration.dispatchCommand", {
      type: "thread.stop",
      commandId: "stop-link-request",
      threadId,
    });
    assert.equal(stopped._tag, "Success", JSON.stringify(stopped));
    assert.equal(read(racing.id).linkStatus, "cancelled");
    reply.writeHead(503);
    reply.end();
    const answered = await pending;
    assert.equal(answered._tag, "Success", JSON.stringify(answered));
    assert.equal(read(racing.id).linkStatus, "cancelled");
    const rows = db
      .prepare("SELECT event_type FROM orchestration_events WHERE command_id=?")
      .all("link-request:" + racing.id + ":failed");
    observations["late answer records stopped card without wake"] = rows.map(
      (r) => r.event_type,
    );
  } finally {
    server.closeAllConnections();
    await new Promise((resolve) => server.close(resolve));
  }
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
  await ask("persist through restart");
  writeFileSync(join(base, "provider-gate"), "go");
  await until(
    () =>
      !remoteDB
        .prepare(
          "SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=? AND status IN ('preparing','starting','queued','running','waiting')",
        )
        .get(threadId),
    "finish original provider before restart",
  );
}

export async function answerAfterRestart(auth, db, observations) {
  const card = db
    .prepare(
      "SELECT turn_item_id id, thread_id threadId, payload_json FROM orchestration_v2_projection_turn_items WHERE type='link_request' AND turn_item_id LIKE '%:persist%20through%20restart'",
    )
    .get();
  assert.equal(JSON.parse(card.payload_json).linkStatus, "pending");
  const ask = () =>
    firstFrame(auth, "peerLinks.answerRequest", {
      threadId: card.threadId,
      turnItemId: card.id,
      answer: { type: "decline" },
    });
  const answered = await ask();
  assert.equal(answered._tag, "Success", JSON.stringify(answered));
  const row = db
    .prepare(
      "SELECT payload_json FROM orchestration_v2_projection_messages WHERE message_id=?",
    )
    .get("message:link-request:" + card.id);
  const msg = JSON.parse(row.payload_json);
  assert.equal(msg.notification.outcome, "cancelled");
  assert.equal((await ask()).cause[0].error.reason, "already_answered");
  observations["answer persisted card after switching server binaries"] = [
    msg.text,
    msg.notification,
  ];
}
