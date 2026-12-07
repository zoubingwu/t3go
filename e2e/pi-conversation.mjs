// Exercise the installed Pi through the client API with a deterministic loopback model.
import assert from "node:assert/strict";
import { once } from "node:events";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { connect, withServer } from "./server-fixture.mjs";

const binary = resolve(process.argv[2] ?? "./t3go");
const base = await mkdtemp(join(tmpdir(), "t3go-pi-"));
const repo = join(base, "repo");
const profile = join(base, ".pi", "agent");
const requests = [];
const model = createServer(async (req, res) => {
  let body = "";
  for await (const chunk of req) body += chunk;
  const request = JSON.parse(body);
  requests.push(request);
  const content = requests.length === 1 ? "First Pi reply" : "Second Pi reply";
  res.writeHead(200, { "content-type": "text/event-stream" });
  const send = (delta, finish_reason = null) => res.write("data: " + JSON.stringify({
    id: "completion-" + requests.length, object: "chat.completion.chunk",
    created: 1, model: "fixture", choices: [{ index: 0, delta, finish_reason }],
  }) + "\n\n");
  if (requests.length === 2) {
    send({role:"assistant", tool_calls:[{index:0,id:"call_fixture_write",type:"function",function:{name:"write",arguments:JSON.stringify({path:"pi-note.txt",content:"Approved"})}}]});
    send({}, "tool_calls");
    res.end("data: [DONE]\n\n");
    return;
  }
  if (requests.length === 4) {
    send({role:"assistant",content:"Working"});
    return;
  }
  send({ role: "assistant", content: content.split(" ")[0] });
  await delay(120);
  send({ content: content.slice(content.indexOf(" ")) });
  send({}, "stop");
  res.end("data: [DONE]\n\n");
});
model.listen(0, "127.0.0.1");
await once(model, "listening");
try {
  await mkdir(repo);
  await mkdir(profile, { recursive: true });
  await writeFile(join(profile, "models.json"), JSON.stringify({ providers: { local: {
    baseUrl: "http://127.0.0.1:" + model.address().port + "/v1", api: "openai-completions",
    apiKey: "local-fixture", models: [{ id: "fixture", name: "Local fixture" }],
  } } }));
  for (let i = 0; i < 3; i++) {
    await withServer(binary, base, async (_db, _get, auth) => {
      const client = await connect(auth);
      const call = async (tag, input) => {
        const response = await client.call(tag, input);
        assert.equal(response._tag, "Success", JSON.stringify(response));
        return response.value;
      };
      const threadId = "pi-restart";
      try {
        if (i === 0) {
          await call("server.updateSettings", {
            providerInstanceMutation: { operation: "upsert", instanceId: "pi",
              instance: { driver: "pi", enabled: true, config: { launchArgs: "--offline" },
                environment: [{ name: "PI_CODING_AGENT_DIR", value: profile, sensitive: false }] } },
            patch: { enableProviderUpdateChecks: false },
          });
          const registry = await call("server.refreshProviders", { instanceId: "pi" });
          const pi = registry.providers.find(p => p.instanceId === "pi");
          assert.equal(pi.status, "ready", pi.message);
          assert.ok(pi.models.some(m => m.slug === "local/fixture"));
          await call("projects.mutate", { type: "project.create", commandId: "create", projectId: "pi-project", title: "Pi", workspaceRoot: repo });
          await call("orchestration.launchThread", { commandId: "launch", threadId, projectId: "pi-project", title: "Pi RPC", runtimeMode: "approval-required",
            interactionMode: "default", modelSelection: { instanceId: "pi", model: "local/fixture" }, workspaceStrategy: { type: "root" },
            initialMessage: { messageId: "first", text: "First question", attachments: [] } });
        } else {
          const prior = await call("orchestration.getThreadProjection", { threadId });
          assert.ok(prior.messages.some(m => m.text === "First Pi reply"));
          await call("orchestration.dispatchCommand", { type: "message.dispatch", threadId, commandId: "continue-"+i, messageId: "next-"+i, text: i === 1 ? "Write pi-note.txt" : "Wait for interruption", attachments: [], createdBy: "user", creationSource: "web", dispatchMode: { type: "start_immediately" } });
        }
        const expected = i ? "Second Pi reply" : "First Pi reply";
        let acted = false;
        for (let tries = 0; ; tries++) {
          const state = await call("orchestration.getThreadProjection", { threadId });
          const request = state.runtimeRequests.find(v => v.status === "pending");
          if (i === 1 && request && !acted) {
            assert.ok(!await readFile(join(repo,"pi-note.txt"),"utf8").then(()=>true,()=>false));
            await call("orchestration.dispatchCommand",{type:"runtime-request.respond",threadId,commandId:"approve",requestId:request.id,decision:"accept"});
            acted=true;
          }
          if (i === 2 && !acted && state.turnItems.some(v=>v.type==="assistant_message" && v.text==="Working")) {
            const run = state.runs.find(v=>v.status==="running");
            await call("orchestration.dispatchCommand",{type:"run.interrupt",threadId,runId:run.id,commandId:"interrupt"});
            acted=true;
          }
          if (i === 2 && acted && state.runs.some(v=>v.status==="interrupted")) break;
          const failed = state.runs.find(r => r.status === "failed");
          assert.ok(!failed, JSON.stringify({ failed, errors: state.turnItems?.filter(v => v.type === "error") }));
          if (state.runs.filter(r => r.status === "completed").length === i + 1 && state.messages.some(m => m.text === expected)) {
            if (i === 1) {
              assert.ok(acted);
              assert.equal(await readFile(join(repo,"pi-note.txt"),"utf8"),"Approved");
              assert.ok(state.turnItems.some(v => v.type === "file_change" && v.status === "completed"));
            }
            break;
          }
          assert.ok(tries < 160, "Pi did not complete the turn");
          await delay(250);
        }
      } finally { client.close(); }
    }, { PI_CODING_AGENT_DIR: profile });
  }
  assert.equal(requests.length, 4);
  for (const request of requests) {
    const system = request.messages.filter(m => m.role === "system").map(m => JSON.stringify(m.content)).join("\n");
    assert.match(system, /## T3 Code orchestration/);
    assert.match(system, /<pull_request_linking>/);
    assert.match(system, /request_secret/);
    assert.doesNotMatch(system, /html_preview|html_render/);
  }
  assert.ok(requests[1].messages.some(m => m.role === "assistant" && JSON.stringify(m.content).includes("First Pi reply")));
  console.log("Pi model discovery, streaming, file-change approval, service restart, continuation and interruption passed.");
} finally {
  model.close();
  await rm(base, { recursive: true, force: true });
}
