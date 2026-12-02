#!/usr/bin/env node
import { randomUUID } from "node:crypto";
import { existsSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { setTimeout as delay } from "node:timers/promises";

const args = process.argv.slice(2);
if (args.includes("--version")) {
  console.log("2.1.290 (Claude Code)");
  process.exit(0);
}
if (args.includes("auth")) {
  console.log(JSON.stringify({ loggedIn: true, authMethod: "oauth_token" }));
  process.exit(0);
}
if (!args.includes("stream-json")) process.exit(1);
const flag = (name) =>
  args.find((v) => v.startsWith(name + "="))?.slice(name.length + 1) ??
  (args.includes(name) ? args[args.indexOf(name) + 1] : null);
const session = flag("--resume") ?? flag("--session-id");
const file = join(process.env.HOME, "fixture-session");
const emit = (v) =>
  console.log(
    JSON.stringify({ session_id: session, uuid: randomUUID(), ...v }),
  );
let awaitingApproval = false;
for await (const line of createInterface({ input: process.stdin })) {
  const frame = JSON.parse(line);
  if (frame.type === "control_request") {
    emit({
      type: "control_response",
      response: {
        subtype: "success",
        request_id: frame.request_id,
        response: {
          commands: [],
          models: [],
          agents: [],
          added: Object.keys(frame.request.servers ?? {}),
          removed: [],
          errors: {},
        },
      },
    });
  }
  const resumed = Boolean(flag("--resume"));
  if (awaitingApproval && frame.type === "control_response") {
    if (frame.response?.response?.behavior !== "allow")
      throw Error("approval was not granted");
    awaitingApproval = false;
  } else {
    if (frame.type !== "user") continue;
    const content = frame.message.content;
    const prompt =
      typeof content === "string"
        ? content
        : content.map((v) => v.text).join("");
    if (resumed && readFileSync(file, "utf8") !== session)
      throw Error("unexpected resume id");
    if (resumed !== prompt.includes("second question"))
      throw Error("unexpected prompt or resume");
    writeFileSync(file, session);
    if (resumed) {
      emit({
        type: "system",
        subtype: "init",
        model: "sonnet",
        cwd: process.cwd(),
        tools: ["Bash"],
        mcp_servers: [],
        slash_commands: [],
        permissionMode: "default",
        apiKeySource: "none",
      });
      emit({
        type: "control_request",
        request_id: "request-shell",
        request: {
          subtype: "can_use_tool",
          tool_name: "Bash",
          tool_use_id: "shell",
          input: { command: "pwd" },
          permission_suggestions: [],
        },
      });
      awaitingApproval = true;
      continue;
    }
  }
  const answer = resumed ? "Second answer." : "First answer.";
  const msg = {
    id: "msg_" + randomUUID(),
    type: "message",
    role: "assistant",
    model: "sonnet",
    content: [],
    usage: { input_tokens: 5, output_tokens: 2 },
  };
  const stream = (event) =>
    emit({ type: "stream_event", parent_tool_use_id: null, event });
  emit({
    type: "system",
    subtype: "init",
    model: msg.model,
    cwd: process.cwd(),
    tools: [],
    mcp_servers: [],
    slash_commands: [],
    agents: [],
    skills: [],
    permissionMode: "default",
    apiKeySource: "none",
  });
  stream({ type: "message_start", message: msg });
  stream({
    type: "content_block_start",
    index: 0,
    content_block: { type: "text", text: "" },
  });
  const delta = (text) =>
    stream({
      type: "content_block_delta",
      index: 0,
      delta: { type: "text_delta", text },
    });
  delta(answer.split(" ")[0]);
  while (!existsSync(join(process.env.HOME, "finish-" + Number(resumed))))
    await delay(25);
  delta(" answer.");
  stream({ type: "content_block_stop", index: 0 });
  emit({
    type: "assistant",
    message: { ...msg, content: [{ type: "text", text: answer }] },
    parent_tool_use_id: null,
  });
  emit({
    type: "result",
    subtype: "success",
    is_error: false,
    result: answer,
    num_turns: 1,
    duration_ms: 800,
    duration_api_ms: 750,
    total_cost_usd: 0,
    usage: msg.usage,
    modelUsage: {},
    permission_denials: [],
    stop_reason: "end_turn",
  });
}
