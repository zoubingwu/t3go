// A local Kiro process speaking ACP over stdin/stdout.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { appendFileSync, existsSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import { createInterface } from "node:readline";
import { setTimeout as delay } from "node:timers/promises";

const args = process.argv.slice(2);
const log = (entry) => appendFileSync(process.env.T3GO_KIRO_LOG, JSON.stringify(entry) + "\n");
log({ args, cwd: process.cwd() });
if (args[0] === "--version") {
  console.log("kiro-cli 2.32.0");
  process.exit(0);
}
if (args[0] === "whoami") {
  console.log(JSON.stringify({ accountType: "BuilderId", email: "dev@example.invalid" }));
  process.exit(0);
}
if (args[0] === "chat") {
  console.log(
    JSON.stringify({
      default_model: "fixture",
      models: [{ model_id: "fixture", model_name: "Fixture model" }],
    }),
  );
  process.exit(0);
}
if (args[0] !== "acp") process.exit(1);
const send = (frame) => console.log(JSON.stringify({ jsonrpc: "2.0", ...frame }));
async function readThread(server) {
  const bridge = spawn(server.command, server.args, {
    env: { ...process.env, ...Object.fromEntries(server.env.map((e) => [e.name, e.value])) },
    stdio: ["pipe", "pipe", "inherit"],
  });
  try {
    const responses = createInterface({ input: bridge.stdout })[Symbol.asyncIterator]();
    async function rpc(id, method, params) {
      bridge.stdin.write(JSON.stringify({ jsonrpc: "2.0", id, method, params }) + "\n");
      if (id === undefined) return;
      const line = await responses.next();
      assert.ok(!line.done);
      const frame = JSON.parse(line.value);
      assert.equal(frame.id, id);
      assert.ok(!frame.error, JSON.stringify(frame.error));
      return frame.result;
    }
    await rpc(1, "initialize", {
      protocolVersion: "2025-06-18",
      clientInfo: { name: "kiro-fixture", version: "1" },
      capabilities: {},
    });
    await rpc(undefined, "notifications/initialized", {});
    const result = await rpc(2, "tools/call", {
      name: "t3_thread_read",
      arguments: { threadId: "kiro-chat", view: "messages" },
    });
    assert.equal(result.structuredContent.thread.title, "Kiro conversation");
    log({ threadRead: true });
  } finally {
    bridge.stdin.end();
  }
}
const incoming = createInterface({ input: process.stdin })[Symbol.asyncIterator]();
const autopilot = {
  type: "select",
  id: "autopilot",
  name: "Autopilot",
  currentValue: "on",
  options: [
    { name: "Autopilot", value: "on" },
    { name: "Supervised", value: "off" },
  ],
};

async function editFile(sessionId) {
  const path = join(process.cwd(), "message.txt"),
    text = "Approved edit\n",
    toolCallId = "write-message";
  const options = [
    { optionId: "yes", name: "Allow", kind: "allow_once" },
    { optionId: "always", name: "Always allow", kind: "allow_always" },
    { optionId: "no", name: "Deny", kind: "reject_once" },
  ];
  function update(fields) {
    send({ method: "session/update", params: { sessionId, update: { toolCallId, ...fields } } });
  }
  async function ask(id, toolCall, _meta, choices) {
    send({
      id,
      method: "session/request_permission",
      params: { sessionId, toolCall, options: choices, _meta },
    });
    const response = JSON.parse((await incoming.next()).value);
    assert.equal(response.id, id);
    assert.deepEqual(response.result.outcome, { outcome: "selected", optionId: "yes" });
  }
  const change = {
    kind: "edit",
    title: "Write File",
    rawInput: { path, text },
    locations: [{ path }],
  };
  update({ sessionUpdate: "tool_call", status: "in_progress", ...change });
  await ask(
    301,
    { toolCallId, status: "pending", title: change.title },
    {
      kiro: {
        toolId: "fs_write",
        consent: {
          capability: "fs_write",
          resource: "message.txt",
          askType: "implicit",
          workspaceRoot: process.cwd(),
        },
      },
    },
    options,
  );
  const content = [
    { type: "diff", path: pathToFileURL(path).href, oldText: "Original\n", newText: text },
  ];
  update({ sessionUpdate: "tool_call_update", status: "pending", content });
  if (autopilot.currentValue === "off")
    await ask(
      302,
      { toolCallId: "turn-review", status: "pending", title: "Review changes" },
      { kiro: { type: "turn_approval", files: [{ path, toolCallId }] } },
      options.filter((o) => o.kind !== "allow_always"),
    );
  writeFileSync(path, text);
  update({
    sessionUpdate: "tool_call_update",
    status: "completed",
    ...change,
    content,
    rawOutput: { message: "Updated message.txt" },
  });
}
let threadServer;
for await (const line of incoming) {
  const { id, method, params: p } = JSON.parse(line);
  if (!method) continue;
  const reply = (result) => send({ id, result });
  const sessionId = p.sessionId ?? "kiro-local-session";
  log({ method, sessionId: p.sessionId, cwd: p.cwd, configId: p.configId, value: p.value });
  switch (method) {
    case "initialize":
      reply({
        protocolVersion: 1,
        agentCapabilities: { loadSession: true, mcpCapabilities: { http: true } },
        authMethods: [],
      });
      break;
    case "session/new":
      threadServer = p.mcpServers[0];
      reply({ sessionId, configOptions: [autopilot] });
      break;
    case "session/load":
    case "session/resume":
      threadServer = p.mcpServers[0];
      reply({ configOptions: [autopilot] });
      break;
    case "session/set_config_option":
      if (p.configId === "autopilot") autopilot.currentValue = p.value;
      reply({ configOptions: [autopilot] });
      break;
    case "session/prompt": {
      await readThread(threadServer);
      const texts = p.prompt.map((block) => block.text).filter(Boolean);
      const prompt = texts[0]?.match(/<user_request>\n([\s\S]*?)\n<\/user_request>/)?.[1] ?? texts[0];
      log({
        prompt,
        mode: texts[0]?.match(/T3 Code interaction mode: (\w+)/)?.[1] ?? null,
        runtime: texts.some((text) => text.startsWith("<runtime_info>")),
      });
      if (prompt === "Compact fixture context") {
        send({
          method: "session/update",
          params: {
            sessionId,
            update: { sessionUpdate: "compaction_update", status: "completed", compactionId: "fixture" },
          },
        });
      }
      const second = p.prompt.some((x) => x.text?.includes("Second question"));
      if (second) await editFile(sessionId);
      const answer = second ? "Second reply" : "First reply";
      const chunk = (text) =>
        send({
          method: "session/update",
          params: {
            sessionId,
            update: { sessionUpdate: "agent_message_chunk", content: { type: "text", text } },
          },
        });
      chunk(answer);
      while (!existsSync(process.env.T3GO_KIRO_GATE)) await delay(20);
      chunk(" complete.");
      reply({ stopReason: "end_turn" });
      break;
    }
    default:
      if (id != null) send({ id, error: { code: -32601, message: "Method not found" } });
  }
}
