// A local Kiro process speaking ACP over stdin/stdout.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { appendFileSync, existsSync } from "node:fs";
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
let threadServer;
for await (const line of createInterface({ input: process.stdin })) {
  const { id, method, params: p } = JSON.parse(line);
  if (!method) continue;
  const reply = (result) => send({ id, result });
  const sessionId = p.sessionId ?? "kiro-local-session";
  log({ method, sessionId: p.sessionId, cwd: p.cwd });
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
      reply({ sessionId });
      break;
    case "session/load":
    case "session/resume":
      threadServer = p.mcpServers[0];
      reply({ configOptions: [] });
      break;
    case "session/set_config_option":
      reply({ configOptions: [] });
      break;
    case "session/prompt": {
      await readThread(threadServer);
      const second = p.prompt.some((x) => x.text?.includes("Second question"));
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
