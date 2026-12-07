// One-use local processes for the Muse MSP and ACP Registry conversation fixture.
import assert from "node:assert/strict";
import { createInterface } from "node:readline";

const [driver, ...args] = process.argv.slice(2);
if (args[0] === "--version") {
  console.log("muse 1.4.3");
  process.exit(0);
}
const write = (frame) => console.log(JSON.stringify({ jsonrpc: "2.0", ...frame }));
let resumed = false;
let pending;
for await (const line of createInterface({ input: process.stdin })) {
  const { id, method, params } = JSON.parse(line);
  if (id == null) continue;
  let result = {};
  if (driver === "registry") {
    assert.deepEqual(args, ["--catalog"]);
    assert.equal(process.env.T3GO_REGISTRY_FIXTURE, "1");
    if (method === "initialize") result = { protocolVersion: 2, agentCapabilities: { loadSession: true } };
    if (method === "session/load") {
      assert.equal(params.sessionId, "registry-session");
      resumed = true;
    }
    if (method === "session/new" || method === "session/load") result = { sessionId: "registry-session" };
    if (method === "session/prompt") {
      const content = { type: "text", text: resumed ? "continued" : "first reply" };
      write({ method: "session/update", params: { sessionId: params.sessionId, update: { sessionUpdate: "agent_message_chunk", content } } });
      result = { stopReason: "end_turn" };
    }
  } else {
    if (method === "initialize") result = { schema: { version: 1, fingerprint: "fixture" }, grantedCapabilities: ["sessionMcp"] };
    if (method === "model/list") result = { providerId: "meta", models: [{ providerId: "meta", modelId: "fixture", displayLabel: "Fixture", isDefault: true }] };
    if (method === "session/resume" || method === "session/start") {
      resumed = method === "session/resume";
      assert.equal(params.permissionProfile, ":ask-me");
      result = { session: { sessionId: params.sessionId, modelId: "fixture" } };
    }
    if (method === "turn/start") {
      assert.match(params.input[0].text, /Muse Code harness/);
      assert.match(params.input[0].text, /<pull_request_linking>/);
      pending = { sessionId: params.sessionId, turnId: params.commandId };
      result = { turnId: pending.turnId };
      if (!resumed) write({ method: "approval/requested", params: {
        ...pending, approvalId: "approval", currentRequirementId: { approvalId: "approval", sourceIndex: 0 },
        subject: { kind: "shell", command: "pwd" },
        availableChoices: [{ choiceId: "once", label: "Allow once", scope: "once", decision: "approved" }],
      } });
    }
    if (method === "approval/decide") assert.equal(params.choiceId, "once");
    if (method === "approval/decide" || (method === "turn/start" && resumed)) {
      const item = { itemId: pending.turnId + "-item", turnId: pending.turnId, kind: "agentMessage" };
      write({ method: "item/started", params: { ...pending, item } });
      const text = resumed ? "continued" : "first reply";
      write({ method: "item/delta", params: { ...pending, itemId: item.itemId, field: "text", delta: text } });
      write({ method: "item/completed", params: { ...pending, item: { ...item, text } } });
      write({ method: "turn/completed", params: { ...pending, terminal: "completed" } });
    }
  }
  write({ id, result });
}
