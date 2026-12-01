import assert from "node:assert/strict";
import { at, item, thread } from "./thread-fixture.mjs";
import { connect, firstFrame, until } from "./server-fixture.mjs";

export async function peerThreadChecks(
  db,
  peer,
  authHeaders,
  observations,
  local,
  auth,
  environmentId,
) {
  const threadId = "peer-thread",
    itemId = "peer-message";
  thread(db, threadId);
  item(db, threadId, itemId, 1, "assistant_message", {
    messageId: "m",
    text: "Peer answer",
    streaming: false,
  });
  const root = peer.base + "/api/links/thread/";
  async function read(label, path, headers, status) {
    const res = await fetch(root + path, { headers });
    assert.equal(res.status, status, label);
    assert.equal(res.headers.get("cache-control"), "no-store");
    const expiry = res.headers.get("t3-link-expires-at");
    assert.equal(Boolean(Date.parse(expiry)), status === 200);
    observations[label] = await res.json();
  }
  for (const route of ["item", "history", "stream"]) {
    await read(route + " anonymous", route, {}, 401);
    await read(
      route + " browser",
      route,
      { ...authHeaders, origin: peer.base },
      403,
    );
    await read(route + " no thread", route, authHeaders, 400);
    await read(
      route + " missing thread",
      route + "?thread=absent",
      authHeaders,
      404,
    );
  }
  const query = "?thread=" + threadId;
  await read("missing item parameter", "item" + query, authHeaders, 400);
  await read(
    "unknown item",
    "item" + query + "&item=unknown",
    authHeaders,
    200,
  );
  await read(
    "item detail",
    "item" + query + "&item=" + itemId,
    authHeaders,
    200,
  );
  await read("no history cursor", "history" + query, authHeaders, 400);
  await read(
    "invalid history cursor",
    "history" + query + "&cursor=bad",
    authHeaders,
    500,
  );
  const cursor = Buffer.from(
    JSON.stringify({
      v: 1,
      seq: 0,
      st: threadId,
      si: itemId,
      p: 1,
      inclusive: true,
    }),
  ).toString("base64url");
  await read(
    "history page",
    "history" + query + "&cursor=" + cursor,
    authHeaders,
    200,
  );
  const relay = (method, input) =>
    firstFrame(auth, "peerLinks." + method, {
      environmentId,
      threadId,
      ...input,
    });
  const remoteRead = async (key, method, input, expected) => {
    const reply = await relay(method, input);
    assert.equal(reply._tag, "Success", key + " " + JSON.stringify(reply));
    assert.deepEqual(reply.value, observations[expected], key);
    observations[key] = true;
  };
  const denied = async (key, input, reason) => {
    const reply = await relay("threadItem", { itemId, ...input });
    assert.equal(reply._tag, "Failure", key);
    assert.equal(reply.cause[0].error.reason, reason, key);
    observations[key] = reply;
  };
  await remoteRead("relayed item", "threadItem", { itemId }, "item detail");
  await remoteRead(
    "relayed history",
    "threadHistoryPage",
    { cursor },
    "history page",
  );
  const invalidPage = await relay("threadHistoryPage", { cursor: "bad" });
  assert.equal(invalidPage.cause[0].error.reason, "unreachable");
  observations["relay invalid cursor"] = invalidPage;
  const shortExpiry = new Date(Date.now() + 60_000).toISOString();
  local
    .prepare("UPDATE peer_environment_links SET expires_at=?")
    .run(shortExpiry);
  await remoteRead(
    "relay refreshes expiry",
    "threadItem",
    { itemId },
    "item detail",
  );
  assert(
    local.prepare("SELECT expires_at FROM peer_environment_links").get()
      .expires_at > shortExpiry,
  );
  await denied(
    "missing relay target",
    { environmentId: "absent" },
    "unknown_link",
  );
  await denied(
    "missing peer thread",
    { threadId: "absent" },
    "thread_not_found",
  );
  observations["absent thread still reachable"] = local
    .prepare("SELECT last_error IS NULL AS ok FROM peer_environment_links")
    .get().ok;
  const settings = (which, on) =>
    firstFrame(which, "server.updateSettings", {
      patch: { linkedEnvironmentsEnabled: on },
    });
  await settings(peer, false);
  await denied("relay rejected remotely", {}, "rejected");
  assert.equal(
    local.prepare("SELECT last_error FROM peer_environment_links").get()
      .last_error,
    observations["relay rejected remotely"].cause[0].error.message,
  );
  await settings(peer, true);
  await settings(auth, false);
  await denied("relay disabled locally", {}, "disabled");
  await settings(auth, true);
  const saved = local.prepare("SELECT * FROM peer_environment_links").get();
  local.prepare("UPDATE peer_environment_links SET expires_at=linked_at").run();
  await denied("relay expired", {}, "expired");
  local
    .prepare(
      "UPDATE peer_environment_links SET expires_at=?,secret_name='missing-peer-key'",
    )
    .run(saved.expires_at);
  await denied("relay lost credential", {}, "unknown_link");
  local
    .prepare("UPDATE peer_environment_links SET secret_name=?")
    .run(saved.secret_name);
  await remoteRead("relay recovers", "threadItem", { itemId }, "item detail");
  assert.equal(
    local.prepare("SELECT last_error FROM peer_environment_links").get()
      .last_error,
    null,
  );
  const controller = new AbortController();
  const stream = await fetch(root + "stream" + query, {
    headers: authHeaders,
    signal: AbortSignal.any([
      controller.signal,
      AbortSignal.timeout(
        process.env.T3GO_CHECK_PEER_STREAM_EXPIRY ? 45000 : 12000,
      ),
    ]),
  });
  const socket = await connect(auth);
  try {
    const missing = socket.stream("peerLinks.subscribeThread", {
      environmentId: "unknown",
      threadId,
    });
    const failed = await until(missing.exit, "missing linked environment");
    assert.equal(failed.cause[0].error.reason, "unknown_link");
    observations["unknown stream target"] = failed;
    const subscription = socket.stream("peerLinks.subscribeThread", {
      environmentId,
      threadId,
    });
    assert.equal(stream.status, 200);
    assert.equal(stream.headers.get("x-accel-buffering"), "no");
    assert.equal(stream.headers.get("cache-control"), "no-store, no-transform");
    assert(stream.headers.get("content-type").startsWith("text/event-stream"));
    assert(Date.parse(stream.headers.get("t3-link-expires-at")));
    const reader = stream.body.pipeThrough(new TextDecoderStream()).getReader();
    let buffer = "";
    async function next() {
      for (;;) {
        const end = buffer.indexOf("\n\n");
        if (end !== -1) {
          const frame = buffer.slice(0, end);
          buffer = buffer.slice(end + 2);
          if (frame.startsWith("data: ")) return JSON.parse(frame.slice(6));
        } else {
          const { value, done } = await reader.read();
          assert(!done, "peer stream ended");
          buffer += value;
        }
      }
    }
    const snapshot = await next();
    assert.equal(snapshot.kind, "snapshot");
    observations["peer thread snapshot"] = snapshot;
    const relayedSnapshot = await until(
      () => subscription.list[0],
      "relayed snapshot",
    );
    assert.deepEqual(relayedSnapshot, snapshot);
    observations["relayed thread snapshot"] = true;
    const visited = await firstFrame(peer, "orchestration.dispatchCommand", {
      type: "thread.visit",
      threadId,
      commandId: "peer-visit",
      visitedAt: at,
    });
    assert.equal(visited._tag, "Success");
    const change = await next();
    assert.equal(change.kind, "event");
    observations["live peer event"] = [
      change.sequence,
      change.event.type,
      change.event.threadId,
      change.event.payload.visitedAt,
    ];
    assert.deepEqual(
      await until(() => subscription.list[1], "relayed event"),
      change,
    );
    observations["relayed live event"] = true;
    const cancelled = socket.stream("peerLinks.subscribeThread", {
      environmentId,
      threadId,
    });
    await until(() => cancelled.list.length, "second subscription");
    cancelled.stop();
    const stopped = await until(cancelled.exit, "subscription interrupt");
    assert.equal(stopped.cause[0]._tag, "Interrupt");
    observations["cancelled peer subscription"] = true;
    if (process.env.T3GO_CHECK_PEER_STREAM_EXPIRY) {
      const settings = (enabled) =>
        firstFrame(peer, "server.updateSettings", {
          patch: { linkedEnvironmentsEnabled: enabled },
        });
      assert.equal((await settings(false))._tag, "Success");
      try {
        for (;;) {
          const { done, value } = await reader.read();
          if (done) break;
          buffer += value;
        }
        assert(buffer.includes(": ping\n\n"));
        observations["peer heartbeat and access recheck"] = true;
        const exit = await until(
          subscription.exit,
          "remote closed subscription",
        );
        assert.equal(exit.cause[0].error.reason, "unreachable");
        observations["closed peer subscription"] = exit;
      } finally {
        await settings(true);
      }
    }
  } finally {
    controller.abort();
    socket.close();
  }
}
