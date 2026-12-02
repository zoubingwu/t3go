// Exercise the local callback URLs returned by the public workflow tool.
import { generateKeyPairSync, sign } from "node:crypto";
import assert from "node:assert/strict";
import { mkdir, mkdtemp, realpath, rm, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { withServer, until } from "./server-fixture.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
const [ref, go] = process.argv.slice(2).map((p) => resolve(p));
const root = await realpath(await mkdtemp(join(tmpdir(), "t3go-hooks-")));
const bin = join(root, "bin");
await mkdir(bin);
await symlink(process.execPath, join(bin, "node"));
const source = `
T3.workflow("callbacks",{version:1,payload:T3.WebhookRequest,
 triggers:[T3.webhook("issue.opened",{key:r=>{
 if(r.query==="error")throw new Error("cannot read");
 if(r.query==="authored")return r.headers["x-author-key"];
 }}),T3.webhook("another")]
},r=>Effect.succeed({method:r.method,query:r.query,body:r.body,header:r.headers["x-extra"],
 cookie:r.headers.cookie??null,length:r.headers["content-length"]??null,host:r.headers.host?.split(":")[0]}));
`;
const baseline = new Map();
async function exercise(binary, dir, official) {
  await mkdir(join(dir, "workflows"), { recursive: true });
  await mkdir(join(dir, "userdata"));
  await writeFile(join(dir, "workflows/hooks.mjs"), source);
  await writeFile(join(dir, "userdata/settings.json"), '{"workflowsEnabled":true}');
  const env = { PATH: bin + ":" + process.env.PATH };
  let path;
  function record(key, val) {
    if (official) baseline.set(key, val);
    else assert.deepEqual(val, baseline.get(key), key);
  }
  async function serve(fn) {
    await withServer(
      binary,
      dir,
      async (db, _get, auth) => {
        const token = await mcpClient(auth, "full-access");
        const tool = async (args) => {
          const r = await outsideCall(auth.base, token, "t3_workflow", args);
          assert.equal(r.isError, false, r.content[0].text);
          return r.structuredContent;
        };
        async function send(url, method, body, headers = {}) {
          const r = await fetch(auth.base + url, {
            method,
            body,
            headers: { cookie: "private=test", "x-extra": "seen", ...headers },
            ...(body instanceof ReadableStream ? { duplex: "half" } : {}),
          });
          const text = await r.text();
          return [
            r.status,
            r.headers.get("x-t3-hook-outcome"),
            r.headers.get("allow"),
            r.headers.get("retry-after"),
            text ? JSON.parse(text) : null,
          ];
        }
        await fn({
          db,
          tool,
          send,
          environment: async () =>
            (await (await fetch(auth.base + "/.well-known/t3/environment")).json()).environmentId,
        });
      },
      env,
    );
  }
  await serve(async ({ db, tool, send, environment }) => {
    const { hooks } = await tool({ action: "hooks" });
    path = hooks.find((h) => h.name === "issue.opened").path;
    const bad = path.slice(0, -1) + (path.endsWith("f") ? "a" : "f");
    record("token", await send(bad, "GET"));
    record("unknown", await send("/api/hooks/wf-unknown/token", "GET"));
    record("unknown task", await send("/api/hooks/missing-task/token", "GET"));
    record("head", await send(path, "HEAD"));
    record("limit", await send(path, "PUT", "x".repeat(1024 * 1024 + 1)));
    record("key problem", await send(path + "?error", "POST", "abc"));
    for (const method of ["GET", "POST", "PUT", "PATCH"]) {
      const data =
        method === "GET"
          ? undefined
          : method === "PATCH"
            ? new Uint8Array([239, 187, 191, 65, 255, 255])
            : "data-π";
      const headers = {
        "x-github-delivery": method,
        "idempotency-key": "other",
        "x-t3-relay-delivery-id": "unverified",
      };
      const reply = await send(path + "?raw=%2F&x=1&x=2", method, data, headers);
      assert.equal(reply[0], 202, JSON.stringify(reply));
      const id = reply[4].runId;
      record(method, reply);
      await until(
        () =>
          db.prepare("SELECT 1 FROM workflow_runs WHERE run_id=? AND status='completed'").get(id),
        "hook workflow",
      );
      record(method + " input", (await tool({ action: "read", runId: id })).run.result);
      record(method + " repeat", await send(path, method, data, headers));
    }
    const custom = await send(path + "?authored", "POST", "z", {
      "x-author-key": "custom",
      "x-github-delivery": "GET",
    });
    record("key precedence", custom);
    assert.equal(
      db.prepare("SELECT idempotency_key FROM workflow_runs WHERE run_id=?").get(custom[4].runId)
        .idempotency_key,
      "hook:wf-callbacks.issue%2Eopened:custom",
    );
    const issuer = "https://relay.test.invalid";
    const { publicKey, privateKey } = generateKeyPairSync("ed25519");
    const secrets = join(dir, "userdata", "secrets");
    await writeFile(
      join(secrets, "cloud-mint-ed25519-public-key.bin"),
      publicKey.export({ type: "spki", format: "pem" }),
    );
    await writeFile(join(secrets, "cloud-relay-issuer.bin"), issuer + "/");
    const environmentId = await environment();
    const receivedAt = new Date().toISOString();
    const seconds = Math.floor(Date.now() / 1000);
    const envelope = {
      iss: issuer,
      aud: "t3-env:" + environmentId,
      jti: "notification",
      sub: "relay",
      iat: seconds,
      exp: seconds + 300,
      environmentId,
      hookId: "wf-callbacks.issue%2Eopened",
      receivedAt,
      deliveryId: "forwarded",
    };
    const encode = (value) => Buffer.from(JSON.stringify(value)).toString("base64url");
    async function relay(patch) {
      const unsigned =
        encode({ alg: "EdDSA", typ: "t3-relay-hook-delivery+jwt" }) +
        "." +
        encode({ ...envelope, ...patch });
      const proof =
        unsigned + "." + sign(null, Buffer.from(unsigned), privateKey).toString("base64url");
      return await send(path, "POST", "relay", {
        "x-t3-relay-delivery": proof,
        "x-t3-relay-delivery-id": "forwarded",
        "x-t3-relay-received-at": receivedAt,
      });
    }
    const signed = await relay({});
    record("signed", signed);
    assert.equal(
      db.prepare("SELECT idempotency_key FROM workflow_runs WHERE run_id=?").get(signed[4].runId)
        .idempotency_key,
      "hook:wf-callbacks.issue%2Eopened:relay:forwarded",
    );
    record("signed retry", await relay({}));
    for (const [key, patch] of Object.entries({
      expired: { exp: seconds - 121 },
      old: { iat: seconds - 27 * 3600 },
      otherHook: { hookId: "wf-other" },
      otherAudience: { aud: "t3-env:other" },
    })) {
      const other = await relay(patch);
      assert.equal(other[0], 202);
      record(key, other[4].runId !== signed[4].runId);
    }
    const second = hooks.find((h) => h.name === "another").path;
    for (let i = 0; i < 60; i++)
      assert.equal((await send(second, "GET", undefined, { "webhook-id": String(i) }))[0], 202);
    record("rate", await send(second, "GET", undefined, { "webhook-id": "new" }));
    record("retry at cap", await send(second, "GET", undefined, { "webhook-id": "0" }));
  });
  await serve(async ({ send }) => {
    record(
      "restart before listing",
      await send(path, "GET", undefined, { "x-github-delivery": "GET" }),
    );
  });
}
try {
  await exercise(ref, join(root, "ref"), true);
  await exercise(go, join(root, "go"), false);
  console.log(baseline.size + " local webhook comparisons matched");
} finally {
  await rm(root, { force: true, recursive: true });
}
