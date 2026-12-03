import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import {
  firstFrame,
  normalizeMissingTableStage,
  withServer,
} from "./server-fixture.mjs";

const [official, native] = process.argv.slice(2);
const list = "scheduledTasks.listWebhookDeliveries";
const get = "scheduledTasks.getWebhookDelivery";
const id = "task-one";
const iso = "2026-01-01T00:00:00.000Z";

function seed(db) {
  const add = db.prepare(`INSERT INTO scheduled_task_webhook_deliveries
    (delivery_id,task_id,received_at,method,query,headers_json,body,body_bytes,body_truncated,outcome,
     signature_verified,missing_fields_json,rendered_prompt,error) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`);
  const outcomes = [
    "accepted",
    "duplicate",
    "filtered",
    "coalesced",
    "disabled",
    "rejected_signature",
    "rate_limited",
    "expired",
    "dispatch_failed",
    "future_outcome",
    "accepted",
  ];
  for (const [i, outcome] of outcomes.entries()) {
    add.run(
      "d" + i,
      id,
      i < 2 ? "2025-12-31T23:00:00.000Z" : iso,
      "POST",
      "?after=2",
      i === 6
        ? '{"partial":null}'
        : '{"content-type":"application/json","x-event":"push"}',
      "\u6b63\u6587",
      6,
      i % 2,
      outcome,
      i % 2,
      i === 6 ? '["a",null]' : '["event"]',
      i % 2 ? null : "Start build",
      i === 8 ? "dispatch error" : null,
    );
  }
  db.exec("PRAGMA foreign_keys=OFF");
  const pending = db.prepare(`INSERT INTO scheduled_task_webhook_pending
    (delivery_id,task_id,coalesce_key,due_at,state,task_json,request_json,delivery_ids_json)
    VALUES (?,?,?,32503680000000,?,'{}','{}','[]')`);
  for (const [delivery, state] of [
    ["d0", "dispatching"],
    ["d1", "pending"],
    ["d10", "pending"],
  ])
    pending.run(delivery, id, delivery, state);
  db.exec("PRAGMA foreign_keys=ON");
}

async function exercise(binary) {
  const home = await mkdtemp(join(tmpdir(), "t3-deliveries-"));
  const cases = {};
  try {
    await withServer(binary, home, async (db, _, client) => {
      const check = async (name, method, input) =>
        (cases[name] = await firstFrame(client, method, input));
      await check("empty", list, { id });
      seed(db);
      for (const flag of [undefined, false, true]) {
        const payload = { id, acceptAnyOutcome: flag };
        await check("list-" + flag, list, payload);
        for (const deliveryId of [
          "d0",
          "d1",
          "d6",
          "d8",
          "d9",
          "d10",
          "absent",
        ])
          await check("get-" + flag + "-" + deliveryId, get, {
            ...payload,
            deliveryId,
          });
      }
      await check("wrong-task", get, { id: "other", deliveryId: "d0" });
      await check("normalize-ids", get, {
        id: " " + id + " ",
        deliveryId: " d0 ",
        extra: 1,
      });
      for (const [i, payload] of [
        {},
        { id: " " },
        { id, acceptAnyOutcome: null },
        { id, deliveryId: 3 },
        { id, acceptAnyOutcome: "true" },
        { id, acceptAnyOutcome: 0 },
      ].entries())
        for (const method of [list, get])
          await check(method + "-invalid-" + i, method, payload);
      const { scopes } = db
        .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
        .get();
      db.exec(`UPDATE auth_sessions SET scopes='["orchestration:read"]'`);
      await check("no-list-permission", list, { id });
      await check("no-get-permission", get, { id, deliveryId: "d1" });
      db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
      db.exec(
        "ALTER TABLE scheduled_task_webhook_deliveries RENAME TO hidden_deliveries",
      );
      try {
        await check("list-db-error", list, { id });
        await check("get-db-error", get, { id, deliveryId: "d1" });
      } finally {
        db.exec(
          "ALTER TABLE hidden_deliveries RENAME TO scheduled_task_webhook_deliveries",
        );
      }
    });
    await withServer(binary, home, async (_, __, client) => {
      cases.restarted = await firstFrame(client, get, { id, deliveryId: "d8" });
    });
    return cases;
  } finally {
    await rm(home, { recursive: true, force: true });
  }
}

const want = await exercise(official);
assert.deepEqual(want.empty.value, { deliveries: [] });
assert.equal(want["list-true"].value.deliveries.length, 11);
assert.equal(want["get-undefined-d0"].value.delivery.pendingWindow, true);
assert.equal(want["get-undefined-d1"]._tag, "Failure");
assert.equal(want["no-list-permission"]._tag, "Failure");
const got = await exercise(native);
for (const label of ["list-db-error", "get-db-error"]) {
  normalizeMissingTableStage(want[label]);
  normalizeMissingTableStage(got[label]);
}
for (const key of Object.keys(want)) assert.deepEqual(got[key], want[key], key);
console.log(
  Object.keys(want).length + " scheduled delivery RPC comparisons matched.",
);
