// Run from the repository root on macOS or Linux. All agents, models and packages are local fixtures.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { connect, withServer } from "./server-fixture.mjs";

const binary = resolve(process.argv[2] ?? "./t3go");
const fixture = fileURLToPath(new URL("./fixtures/registry-muse.mjs", import.meta.url));
const root = await mkdtemp(join(tmpdir(), "t3go-harness-"));
const bin = join(root, "fixture-bin");
const project = join(root, "repo");
const quote = (s) => "'" + s.replaceAll("'", "'\\''") + "'";
const launcher = (driver) => "#!/bin/sh\nexec " + quote(process.execPath) + " " + quote(fixture) + " " + driver + ' "$@"\n';
let stream;
let resumed = false;
let openCodeInstructionsApplied = 0;
const helper = createServer(async (req, res) => {
  const path = new URL(req.url, "http://localhost").pathname;
  let data = "";
  for await (const chunk of req) data += chunk;
  const body = data ? JSON.parse(data) : {};
  const json = (v) => { res.setHeader("Content-Type", "application/json"); res.end(JSON.stringify(v)); };
  if (path.startsWith("/v2/")) {
    switch (path.slice(3)) {
      case "/api/info":
        return json({ version: "2.2.6" });
      case "/api/session":
        assert.equal(body.model.providerID, "fixture");
        resumed = false;
        return json({ data: { id: "ses_fixture2" } });
      case "/api/session/ses_fixture2":
        resumed = true;
        return json({});
      case "/api/session/ses_fixture2/model":
      case "/api/session/ses_fixture2/agent":
        return json({});
      case "/api/experimental/session/ses_fixture2/instructions/entries/t3-code":
        assert.equal(req.method, "PUT");
        assert.match(body.value, /OpenCode harness, as fixture\/agent/);
        assert.match(body.value, /<pull_request_linking>/);
        assert.doesNotMatch(body.value, /## T3 Code orchestration/);
        openCodeInstructionsApplied++;
        return res.writeHead(204).end();
      case "/api/event":
        stream = res;
        res.writeHead(200, { "Content-Type": "text/event-stream" });
        return res.flushHeaders();
      case "/api/session/ses_fixture2/prompt": {
        assert.equal(openCodeInstructionsApplied, resumed ? 2 : 1);
        assert.equal(body.text, resumed ? "Continue" : "Start");
        res.writeHead(204).end();
        const sessionID = "ses_fixture2";
        const event = (type, data) =>
          stream.write("data: " + JSON.stringify({ type, data: { sessionID, ...data } }) + "\n\n");
        event("session.text.delta", {
          assistantMessageID: "assistant_" + body.id,
          ordinal: 0,
          delta: resumed ? "continued" : "first reply",
        });
        event("session.execution.succeeded", {});
        return;
      }
    }
  }
  if (path === "/global/health") return json({ version: "1.15.13", healthy: true });
  if (path === "/provider") return json({ connected: ["fixture"], all: [{ id: "fixture", models: { agent: { id: "agent", name: "Agent" } } }] });
  if (path === "/session" || (path === "/session/ses_fixture" && req.method === "PATCH")) {
    resumed = req.method === "PATCH";
    assert.ok(body.permission.some((r) => r.permission === "bash" && r.action === "ask"));
    return json({ id: "ses_fixture" });
  }
  if (path === "/event") {
    stream = res;
    res.writeHead(200, { "Content-Type": "text/event-stream" });
    res.flushHeaders();
    return;
  }
  if (path === "/session/ses_fixture/prompt_async") {
    assert.deepEqual(body.model, { providerID: "fixture", modelID: "agent" });
    assert.match(body.system, /OpenCode harness, as fixture\/agent/);
    assert.doesNotMatch(body.system, /## T3 Code orchestration/);
    res.writeHead(204).end();
    const sessionID = "ses_fixture", messageID = "assistant_" + body.messageID, partID = "part_" + body.messageID;
    const emit = (type, properties) => stream.write("data: " + JSON.stringify({ type, properties }) + "\n\n");
    emit("message.updated", { info: { sessionID, id: messageID, parentID: body.messageID, role: "assistant" } });
    emit("message.part.updated", { part: { sessionID, id: partID, messageID, type: "text", text: "" } });
    emit("message.part.delta", { sessionID, messageID, partID, field: "text", delta: resumed ? "continued" : "first reply" });
    emit("session.idle", { sessionID });
    return;
  }
  res.writeHead(404).end();
});
try {
  await mkdir(bin); await mkdir(project);
  await writeFile(join(bin, "muse"), launcher("muse"), { mode: 0o755 });
  await writeFile(join(bin, "catalog-agent"), launcher("registry"), { mode: 0o755 });
  await writeFile(join(bin, "npm"), '#!/bin/sh\nset -eu\ntest "$1" = install\ntest "$3" = --prefix\nmkdir -p "$4/bin"\ncp ' + quote(join(bin, "catalog-agent")) + ' "$4/bin/catalog-agent"\n', { mode: 0o755 });
  process.env.PATH = bin + ":" + process.env.PATH;
  const cache = join(root, "caches", "acp-registry");
  await mkdir(cache, { recursive: true });
  await writeFile(join(cache, "registry.json"), JSON.stringify({ version: "1.0", agents: [{
    id: "catalog-agent", name: "Catalog agent", version: "1.2.3", description: "Test agent",
    distribution: { npx: { package: "catalog-agent@1.2.3", args: ["--catalog"], env: { T3GO_REGISTRY_FIXTURE: "1" } } },
  }] }));
  await new Promise((r) => helper.listen(0, "127.0.0.1", r));
  const providers = [
    ["muse", "muse", "fixture", { binaryPath: join(bin, "muse") }],
    ["opencode", "opencode", "fixture/agent", { serverUrl: "http://127.0.0.1:" + helper.address().port }],
    ["opencode2", "opencode", "fixture/agent", { serverUrl: "http://127.0.0.1:" + helper.address().port + "/v2" }],
    ["catalog-agent", "acpRegistry", "default", { source: "registry", agentId: "catalog-agent" }],
  ];
  for (const resume of [false, true]) {
    await withServer(binary, root, async (_db, _http, auth) => {
      const client = await connect(auth);
      const call = async (tag, input) => {
        const reply = await client.call(tag, input);
        assert.equal(reply._tag, "Success", JSON.stringify(reply));
        return reply.value;
      };
      try {
        if (!resume) {
          await call("projects.mutate", { type: "project.create", commandId: "create", projectId: "p", title: "Harnesses", workspaceRoot: project });
          const search = await call("server.searchAcpRegistry", { query: "catalog-agent" });
          assert.equal(search.agents[0].distribution, "npx");
          assert.equal((await call("server.prepareAcpRegistryAgent", { agentId: "catalog-agent" })).prepared, true);
        }
        for (const [instanceId, driver, model, config] of providers) {
          const threadId = "task-" + instanceId;
          if (resume) {
            await call("orchestration.dispatchCommand", { type: "message.dispatch", threadId, commandId: "resume-" + instanceId, messageId: "next-" + instanceId, text: "Continue", attachments: [], createdBy: "user", creationSource: "web", dispatchMode: { type: "start_immediately" } });
          } else {
            await call("server.updateSettings", { providerInstanceMutation: { operation: "upsert", instanceId, instance: { driver, enabled: true, config } }, patch: { enableProviderUpdateChecks: false } });
            await call("orchestration.launchThread", { commandId: "start-" + instanceId, threadId, projectId: "p", title: driver, runtimeMode: "approval-required", interactionMode: "default", modelSelection: { instanceId, model }, workspaceStrategy: { type: "root" }, initialMessage: { messageId: "first-" + instanceId, text: "Start", attachments: [] } });
          }
          let approved = false;
          for (let i = 0; ; i++) {
            const view = await call("orchestration.getThreadProjection", { threadId });
            assert.ok(!view.runs.some((r) => r.status === "failed"), JSON.stringify(view.runs));
            const request = view.runtimeRequests.find((r) => r.status === "pending");
            if (!approved && request) {
              await call("orchestration.dispatchCommand", { type: "runtime-request.respond", threadId, commandId: "accept-" + instanceId, requestId: request.id, decision: "accept" });
              approved = true;
            }
            if (view.runs.filter((r) => r.status === "completed").length === (resume ? 2 : 1)) {
              assert.ok(view.messages.some((m) => m.text === (resume ? "continued" : "first reply")));
              if (driver === "muse" && !resume) assert.ok(approved);
              break;
            }
            assert.ok(i < 120, driver + " did not finish"); await delay(100);
          }
        }
      } finally { client.close(); }
    });
  }
  console.log("Passed Muse, OpenCode 1.x, OpenCode 2.x and ACP Registry tasks and restart");
} finally {
  helper.closeAllConnections(); helper.close();
  await rm(root, { recursive: true, force: true });
}
