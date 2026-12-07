// Exercise the private input card through the provider's MCP credential and the client RPC.
import assert from "node:assert/strict";
import { mkdtemp, readFile, rm, stat } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { outsideCall } from "./mcp-transport.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { connect, until, withServer } from "./server-fixture.mjs";

const binary = resolve(process.argv[2] ?? "./t3go");
const dir = await mkdtemp(join(tmpdir(), "t3go-secret-request-"));
try {
  const env = await peerProvider(dir);
  await withServer(binary, dir, async (db, _get, auth) => {
    const client = await connect(auth);
    const rpc = async (tag, args) => {
      const result = await client.call(tag, args);
      assert.equal(result._tag, "Success", JSON.stringify(result));
      return result.value;
    };
    const threadId = "secret-agent";
    try {
      await rpc("projects.mutate", {
        type: "project.create", commandId: "project", projectId: "p",
        title: "Secret request fixture", workspaceRoot: dir,
      });
      await rpc("orchestration.launchThread", {
        commandId: "launch", threadId, projectId: "p", title: "Secret request fixture",
        runtimeMode: "approval-required", interactionMode: "default",
        modelSelection: { instanceId: "codex", model: "fixture" },
        workspaceStrategy: { type: "root" },
        initialMessage: { messageId: "first", text: "Exercise private input", attachments: [] },
      });
      await until(() => db.prepare("SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE status='running'").get(), "active provider");
      const calls = (await readFile(env.T3GO_FIXTURE_LOG, "utf8")).trim().split("\n").map(JSON.parse);
      const config = calls.find(([method]) => method === "thread/start")[1].config["mcp_servers.t3-code"];
      const token = config.http_headers.Authorization.slice(7);
      const ask = (label, extra = {}) => outsideCall(auth.base, token, "request_secret", {
        label, reason: "Fixture value", clientRequestId: label, timeoutMs: 5000, ...extra,
      });
      const result = async (pending) => {
        const response = await pending;
        assert.equal(response.isError, false, JSON.stringify(response));
        return response.structuredContent;
      };
      const card = (name) => until(() => db.prepare(`
        SELECT turn_item_id AS id FROM orchestration_v2_projection_turn_items
        WHERE type='secret_request' AND json_extract(payload_json, '$.label')=?
      `).get(name), "private input card " + name);
      const respond = async (label, answer) => rpc("secrets.answerRequest", {
        threadId, turnItemId: (await card(label)).id, answer,
      });
      const privateValue = "fixture-value-abc123";
      const opaque = ask("Opaque secret");
      await respond("Opaque secret", { type: "save", secret: privateValue });
      const { status, secretRef } = await result(opaque);
      assert.equal(status, "saved");
      assert.match(secretRef, /^secret-ref:[0-9a-f]{32}$/);
      const rel = "secret-request-" + secretRef.slice("secret-ref:".length) + ".bin";
      const stored = join(dir, "userdata", "secrets", rel);
      assert.equal(JSON.parse(await readFile(stored, "utf8")).value, privateValue);
      if (process.platform !== "win32") assert.equal((await stat(stored)).mode & 0o777, 0o600);
      const schedule = {
        title: "Signed fixture", prompt: "Run when invoked", enabled: false, projectId: "p",
        modelSelection: { instanceId: "codex", model: "fixture" },
        runtimeMode: "full-access", interactionMode: "default", workspaceStrategy: { type: "root" },
        schedule: { type: "webhook", signature: { header: "X-Signature", encoding: "hex", prefix: "sha256=", secretRef } },
      };
      await rpc("scheduledTasks.upsert", { ...schedule, commandId: "consume-ref" });
      await assert.rejects(stat(stored), { code: "ENOENT" });
      const reuse = await client.call("scheduledTasks.upsert", { ...schedule, commandId: "reuse-ref" });
      assert.notEqual(reuse._tag, "Success", JSON.stringify(reuse));

      const multi = ask("Multiple fields", {
        fields: [{ name: "account", label: "Account", secret: false }, { name: "password", label: "Password" }],
      });
      await respond("Multiple fields", {
        type: "save", values: { account: "fixture@example.invalid", password: privateValue },
      });
      const { files } = await result(multi);
      assert.equal(await readFile(files.account, "utf8"), "fixture@example.invalid");
      assert.equal(await readFile(files.password, "utf8"), privateValue);
      if (process.platform !== "win32") assert.equal((await stat(files.password)).mode & 0o777, 0o600);

      const declined = ask("Declined secret");
      await respond("Declined secret", { type: "decline" });
      assert.equal((await result(declined)).status, "declined");
      assert.equal((await result(ask("Timed out", { timeoutMs: 1000 }))).status, "timed_out");
      const pasted = " " + privateValue + " ";
      const { file } = await result(ask("Pasted secret", { value: pasted }));
      assert.equal(await readFile(file, "utf8"), pasted);

      const projection = await rpc("orchestration.getThreadProjection", { threadId });
      assert.ok(!JSON.stringify(projection).includes(privateValue));
      const events = db.prepare("SELECT payload_json FROM orchestration_events WHERE stream_id=?").all(threadId);
      assert.ok(!JSON.stringify(events).includes(privateValue));
    } finally {
      client.close();
    }
  }, env);
  console.log("Private input card, scoped secret reference, owner-only files, decline, timeout and projection passed");
} finally {
  await rm(dir, { recursive: true, force: true });
}
