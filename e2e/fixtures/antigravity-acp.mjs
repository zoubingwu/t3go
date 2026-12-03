#!/usr/bin/env node
import assert from "node:assert/strict";
import { once } from "node:events";
import { readFile, rm, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { createInterface } from "node:readline";

const profile = process.argv[process.argv.indexOf("--gemini-dir") + 1];
assert.equal(profile, process.env.GEMINI_HOME);
const token = join(profile, "antigravity-acp", "acp_token.json");
const input = createInterface({ input: process.stdin });
if (process.argv.includes("--login")) {
  const q = new URLSearchParams({ state: "fixture", response_type: "code", redirect_uri: "https://antigravity.google/oauth-callback" });
  console.log("https://accounts.google.com/o/oauth2/auth?" + q);
  const [code] = await once(input, "line");
  assert.equal(code, "fixture-code");
  await writeFile(token, "fixture");
  input.close();
} else {
  const send = body => console.log(JSON.stringify({ jsonrpc: "2.0", ...body }));
  const setup = { sessionId: "agy-session", configOptions: [{ id: "model", type: "select", category: "model", currentValue: "basic",
    options: ["basic", "selected"].map(value => ({ value, name: value })) }] };
  let continued = false, cwd, promptID;
  function update(update) { send({ method: "session/update", params: { sessionId: setup.sessionId, update } }); }
  function finish(text) {
    update({ sessionUpdate: "agent_message_chunk", content: { type: "text", text } });
    send({ id: promptID, result: { stopReason: "end_turn" } });
  }
  for await (const line of input) {
    const { id, method, params, result } = JSON.parse(line);
    const reply = result => send({ id, result });
    switch (method) {
      case "initialize": reply({ protocolVersion: 2, agentCapabilities: { loadSession: true, sessionCapabilities: { resume: {} }, auth: { logout: {} } } }); break;
      case "authenticate": assert.equal(params.methodId, "oauth-personal"); assert.equal(await readFile(token, "utf8"), "fixture"); reply({}); break;
      case "logout": await rm(token); reply({}); break;
      case "session/resume": assert.equal(params.sessionId, setup.sessionId); continued = true;
      // fall through
      case "session/new": cwd = params.cwd; reply(setup); break;
      case "session/set_config_option": assert.equal(params.value, "selected"); reply({ configOptions: setup.configOptions }); break;
      case "session/prompt":
        promptID = id;
        if (continued) { finish("Continued original agy session"); break; }
        update({ sessionUpdate: "tool_call", toolCallId: "edit-1", kind: "edit", title: "Write file", status: "in_progress" });
        send({ id: "permission", method: "session/request_permission", params: {sessionId: setup.sessionId, toolCall: { toolCallId: "edit-1", kind: "edit", title: "Write file" }, options: [{kind:"allow_once", optionId:"yes"},{kind:"reject_once",optionId:"no"}]} }); break;
      case undefined:
        assert.equal(result.outcome.optionId, "yes");
        await writeFile(join(cwd,"note.txt"), "approved");
        update({sessionUpdate:"tool_call_update",toolCallId:"edit-1",status:"completed"});
        finish("First agy reply"); break;
      default: send({ id, error: { code: -32601, message: "Unknown fixture method" } });
    }
  }
}
