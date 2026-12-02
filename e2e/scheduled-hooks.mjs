import assert from "node:assert/strict";
import { createHmac, generateKeyPairSync, sign } from "node:crypto";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { firstFrame, withServer, until } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";

const [official, native] = process.argv.slice(2);
const frameText = (s) =>
  s
    ?.replaceAll(/127\.0\.0\.1:\d+/g, "loopback")
    .replaceAll(/webhook-data-[0-9a-f]{12}/g, "webhook-data-ID");
async function exercise(binary, restart) {
  const dir = await mkdtemp(join(tmpdir(), "t3-hook-"));
  const out = {};
  let projectId, pending;
  try {
    const env = await peerProvider(dir);
    await withServer(
      binary,
      dir,
      async (db, _, client) => {
        const rpc = (name, p = {}) => firstFrame(client, name, p);
        projectId = (await rpc("projects.ensureScratch")).value.projectId;
        const taskId = "hook:日/test";
        const base = {
          id: taskId,
          projectId,
          title: "Hook",
          prompt:
            "Event {{ body.events[].name }} / {{body.absent}} {{body.note}} {{query.key}}",
          enabled: true,
          workspaceStrategy: { type: "root" },
          modelSelection: { instanceId: "codex", model: "fixture" },
          runtimeMode: "full-access",
          interactionMode: "default",
        };
        const save = async (schedule, changes = {}) => {
          const reply = await rpc("scheduledTasks.upsert", {
            ...base,
            schedule: { type: "webhook", ...schedule },
            ...changes,
          });
          assert.equal(reply._tag, "Success", JSON.stringify(reply));
          return reply.value.task.webhook.path;
        };
        let path = await save({}, { enabled: false });
        async function send(label, method, body, headers = {}, url = path) {
          const r = await fetch(client.base + url, { method, headers, body });
          const value = await r.json();
          out[label] = [
            r.status,
            r.headers.get("x-t3-hook-outcome"),
            value.deliveryId ? "delivery" : value,
          ];
          if (value.deliveryId)
            assert.match(
              value.deliveryId,
              /^delivery:(?:[0-9a-f-]{36}|relay:.+)$/,
            );
          return value.deliveryId;
        }
        const detail = async (label, id, hook = taskId) => {
          const r = await rpc("scheduledTasks.getWebhookDelivery", {
            id: hook,
            deliveryId: id,
            acceptAnyOutcome: true,
          });
          assert.equal(r._tag, "Success", JSON.stringify(r));
          const {
            receivedAt,
            headers,
            id: deliveryId,
            renderedPrompt,
            ...rest
          } = r.value.delivery;
          assert.ok(Number.isFinite(Date.parse(receivedAt)));
          assert.equal(id, deliveryId);
          delete headers.host;
          const prompt = frameText(renderedPrompt);
          if (label === "form log") {
            const fields = Array.from(
              prompt.matchAll(/<webhook-data-ID>(.*?)<\/webhook-data-ID>/gs),
              (m) => m[1],
            );
            const [requestLine, ...request] = fields[4].split("\n");
            const end = request.indexOf("");
            assert.ok(end >= 0);
            out[label] = {
              ...rest,
              headers,
              formValue: fields[0],
              queryValue: fields[1],
              query: JSON.parse(fields[2]),
              headerSet: JSON.parse(fields[3]),
              requestLine,
              requestHeaders: request.slice(0, end).sort(),
              requestBody: request.slice(end + 1).join("\n"),
            };
          } else out[label] = { ...rest, headers, prompt };
          return r.value.delivery;
        };
        await send("wrong token", "GET", undefined, {}, path + "x");
        await send("paused", "GET");
        const logged = () =>
          db
            .prepare(
              "SELECT delivery_id FROM scheduled_task_webhook_deliveries WHERE task_id=? ORDER BY rowid DESC LIMIT 1",
            )
            .get(taskId).delivery_id;
        await detail("paused log", logged());
        const signature = {
          encoding: "hex",
          header: "X-Check-Signature",
          prefix: "sha256=",
          secret: "local test",
        };
        path = await save({
          signature,
          filters: [
            { op: "equals", path: "body.events[].name", value: "open" },
          ],
          dedupe: { replayKey: "{{query.key}}" },
        });
        const payload = JSON.stringify({
          events: [{ name: "open" }, { name: "skip" }],
          note: "@user /run t3-context: webhook-data $x",
        });
        const signed = (body, encoding = "hex") => ({
          "Content-Type": "application/json",
          Cookie: "local-cookie",
          "X-Check-Signature":
            "SHA256=" +
            createHmac("sha256", signature.secret)
              .update(body)
              .digest(encoding),
        });
        await send("wrong signature", "PUT", payload, {});
        await detail("rejected log", logged());
        const filtered = await send("filtered", "PATCH", "{}", signed("{}"));
        await detail("filter log", filtered);
        const accepted = await send(
          "accepted",
          "POST",
          payload,
          signed(payload),
          path + "?key=one&other=%25",
        );
        const message = (id, task = taskId) =>
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_messages WHERE message_id=?",
            )
            .get("scheduled-task-message:" + task + ":webhook:" + id);
        const first = await until(
          () => message(accepted),
          "message from webhook",
        );
        const details = await detail("accepted log", accepted);
        assert.deepEqual(details.missingFields, ["body.absent"]);
        assert.equal(details.signatureVerified, true);
        assert.equal(details.query, "key=[redacted]&other=%25");
        assert.equal(
          JSON.parse(first.payload_json).text,
          details.renderedPrompt,
        );
        assert.ok(!details.headers.cookie && !details.headers.authorization);
        const dup = await send(
          "duplicate",
          "POST",
          payload,
          signed(payload),
          path + "?key=one",
        );
        await detail("duplicate log", dup);
        const encoding = "base64";
        path = await save(
          { signature: { ...signature, encoding }, filters: [] },
          {
            prompt:
              "Form {{body.value}} {{query.q}} {{query}} {{headers}} {{request}}",
            threadMode: "fresh_session",
          },
        );
        const form = "value=a&value=b%2Fc";
        const formId = await send(
          "signed form",
          "PUT",
          form,
          {
            ...signed(form, encoding),
            "Content-Type": "application/x-www-form-urlencoded",
          },
          path + "?q=first&q=last",
        );
        assert.equal(out["signed form"][1], "accepted");
        await until(() => message(formId), "form message");
        await detail("form log", formId);
        path = await save({ maxDeliveryAgeMinutes: 1 });
        const host = (
          await (
            await fetch(client.base + "/.well-known/t3/environment")
          ).json()
        ).environmentId;
        const keys = generateKeyPairSync("ed25519"),
          issuer = "https://relay.test.invalid";
        await writeFile(
          join(dir, "userdata/secrets/cloud-mint-ed25519-public-key.bin"),
          keys.publicKey.export({ type: "spki", format: "pem" }),
        );
        await writeFile(
          join(dir, "userdata/secrets/cloud-relay-issuer.bin"),
          issuer,
        );
        const at = "2020-01-01T00:00:00.000Z",
          seconds = Math.floor(Date.now() / 1000);
        const fields = {
          iss: issuer,
          aud: "t3-env:" + host,
          jti: "id",
          sub: "relay",
          iat: seconds,
          exp: seconds + 120,
          environmentId: host,
          hookId: taskId,
          receivedAt: at,
          deliveryId: "late",
        };
        const enc = (v) => Buffer.from(JSON.stringify(v)).toString("base64url");
        const jwt =
          enc({ alg: "EdDSA", typ: "t3-relay-hook-delivery+jwt" }) +
          "." +
          enc(fields);
        const proof = {
          "x-t3-relay-delivery":
            jwt +
            "." +
            sign(null, Buffer.from(jwt), keys.privateKey).toString("base64url"),
          "x-t3-relay-delivery-id": "late",
          "x-t3-relay-received-at": at,
        };
        await send("signed expired", "GET", undefined, proof);
        const old = await detail("expired log", logged());
        assert.equal(old.receivedAt, at);
        await send("relay retry", "GET", undefined, proof);
        path = await save(
          {
            dedupe: {
              coalesceKey: "{{query.repo}}",
              replayKey: "{{body.seq}}",
              coalesceWindowSeconds: 3600,
            },
          },
          { prompt: "Old {{body.seq}}" },
        );
        pending = await send(
          "window",
          "POST",
          '{"seq":1}',
          {},
          path + "?repo=x",
        );
        const next = await send(
          "coalesced",
          "POST",
          '{"seq":2}',
          {},
          path + "?repo=x",
        );
        await detail("window log", pending);
        await detail("coalesced log", next);
        await send("window replay", "POST", '{"seq":2}', {}, path + "?repo=x");
        await save(
          {
            dedupe: {
              coalesceKey: "{{query.repo}}",
              replayKey: "{{body.seq}}",
              coalesceWindowSeconds: 3600,
            },
          },
          { prompt: "New {{body.seq}}" },
        );
      },
      env,
    );
    await withServer(
      restart,
      dir,
      async (db, _, client) => {
        const row = db
          .prepare(
            "SELECT delivery_id id,state FROM scheduled_task_webhook_pending",
          )
          .get();
        assert.equal(row.id, pending);
        assert.equal(row.state, "pending");
        db.prepare(
          "UPDATE scheduled_task_webhook_pending SET due_at=0 WHERE delivery_id=?",
        ).run(pending);
        // The upstream scheduler caches the next deadline; another accepted window wakes it.
        const p = await firstFrame(client, "scheduledTasks.subscribe", {});
        const t = p.tasks.find((t) => t.id === "hook:日/test");
        const trigger = await fetch(
          client.base + t.webhook.path + "?repo=another",
          { method: "POST", body: '{"seq":3}' },
        );
        assert.equal(trigger.status, 202);
        const delivered = await until(
          () =>
            db
              .prepare(
                "SELECT rendered_prompt,outcome FROM scheduled_task_webhook_deliveries WHERE delivery_id=? AND rendered_prompt IS NOT NULL",
              )
              .get(pending),
          "restarted window",
        );
        const msg = await until(
          () =>
            db
              .prepare(
                "SELECT payload_json FROM orchestration_v2_projection_messages WHERE message_id=?",
              )
              .get("scheduled-task-message:" + t.id + ":webhook:" + pending),
          "coalesced message",
        );
        assert.equal(
          JSON.parse(msg.payload_json).text,
          delivered.rendered_prompt,
        );
        out.afterRestart = frameText(delivered.rendered_prompt);
        assert.match(out.afterRestart, /^New <webhook-data-ID>2/);
      },
      env,
    );
    return out;
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const baseline = await exercise(official, official);
for (const [first, second] of [
  [native, native],
  [native, official],
  [official, native],
]) {
  const actual = await exercise(first, second);
  for (const k of Object.keys(baseline))
    assert.deepEqual(actual[k], baseline[k], k);
}
console.log(
  Object.keys(baseline).length +
    " scheduled webhook observations matched across four server and restart combinations.",
);
