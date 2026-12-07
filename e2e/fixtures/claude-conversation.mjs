#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import {
  appendFileSync,
  mkdirSync,
  existsSync,
  readdirSync,
  readFileSync,
  writeFileSync,
} from "node:fs";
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
const path = join(process.cwd(), "README.md");
const command = "git diff --numstat -- README.md";
const edit = {
  file_path: path,
  old_string: "First version",
  new_string: "Second version",
};
const toolUse = (id, name, input) =>
  emit({
    type: "assistant",
    message: {
      id: "msg_" + randomUUID(),
      type: "message",
      role: "assistant",
      model: "sonnet",
      content: [{ type: "tool_use", id, name, input }],
      usage: { input_tokens: 1, output_tokens: 1 },
    },
    parent_tool_use_id: null,
  });
const toolResult = (id, content, result) =>
  emit({
    type: "user",
    message: {
      role: "user",
      content: [
        { type: "tool_result", tool_use_id: id, content, is_error: false },
      ],
    },
    tool_use_result: result,
    parent_tool_use_id: null,
  });
function ask(tool, id, input) {
  toolUse(id, tool, input);
  emit({
    type: "control_request",
    request_id: "request-" + id,
    request: {
      subtype: "can_use_tool",
      tool_name: tool,
      tool_use_id: id,
      input,
      permission_suggestions: [],
    },
  });
}
async function readThread(server) {
  const bearer = server?.headers?.Authorization;
  if (!bearer?.startsWith("Bearer "))
    throw Error("missing thread tool registration");
  const token = bearer.slice(7);
  if (
    !token ||
    [...args, ...Object.values(process.env)].some((value) =>
      value.includes(token),
    )
  )
    throw Error("thread credential inherited by child processes");
  const headers = {
    authorization: bearer,
    accept: "application/json, text/event-stream",
    "content-type": "application/json",
  };
  const rpc = async (method, params) => {
    const res = await fetch(server.url, {
      method: "POST",
      headers,
      body: JSON.stringify({ jsonrpc: "2.0", id: 1, method, params }),
    });
    if (!res.ok) throw Error("thread MCP HTTP status " + res.status);
    return res;
  };
  const init = await rpc("initialize", {
    protocolVersion: "2025-06-18",
    capabilities: {},
    clientInfo: { name: "claude-fixture", version: "1" },
  });
  headers["mcp-session-id"] = init.headers.get("mcp-session-id");
  await init.arrayBuffer();
  const result = await (
    await rpc("tools/call", {
      name: "t3_thread_read",
      arguments: { threadId: "chat", view: "messages" },
    })
  ).json();
  if (result.result?.structuredContent?.thread?.title !== "Chat")
    throw Error("registered MCP server did not return the current thread");
}
function replyFromTranscript(marker, userId) {
  const config =
    process.env.CLAUDE_CONFIG_DIR ?? join(process.env.HOME, ".claude");
  const cwd = process.cwd();
  const dir = join(config, "projects", cwd.replace(/[^a-zA-Z0-9]/g, "-"));
  mkdirSync(dir, { recursive: true });
  const transcript = join(dir, session + ".jsonl");
  const rows =
    flag("--resume") || existsSync(transcript)
      ? readFileSync(transcript, "utf8").trim().split("\n").map(JSON.parse)
      : [];
  const conversation = rows.filter((row) =>
    ["user", "assistant"].includes(row.type),
  );
  const answer = [
    ...conversation
      .filter((row) => row.type === "user")
      .map((row) => row.message.content),
    marker,
  ].join(" / ");
  const assistant = {
    role: "assistant",
    id: "msg_" + randomUUID(),
    type: "message",
    model: "sonnet",
    content: [{ type: "text", text: answer }],
    usage: { input_tokens: 2, output_tokens: 2 },
  };
  const base = {
    sessionId: session,
    cwd,
    timestamp: new Date().toISOString(),
    isSidechain: false,
  };
  const uuid = randomUUID();
  for (const entry of [
    {
      type: "user",
      uuid: userId,
      parentUuid: conversation.at(-1)?.uuid ?? null,
      message: { role: "user", content: marker },
    },
    { type: "assistant", uuid, parentUuid: userId, message: assistant },
  ])
    appendFileSync(transcript, JSON.stringify({ ...base, ...entry }) + "\n");
  emit({
    type: "assistant",
    uuid,
    message: assistant,
    parent_tool_use_id: null,
  });
  emit({
    type: "result",
    subtype: "success",
    is_error: false,
    result: answer,
    num_turns: 1,
    duration_ms: 10,
    duration_api_ms: 5,
    total_cost_usd: 0,
    usage: assistant.usage,
    modelUsage: {},
    permission_denials: [],
    stop_reason: "end_turn",
  });
}
let threadServer;
let pending;
let onBranch = false;
let slow = false;
let instructions = "";
const checkInstructions = process.env.T3GO_CLAUDE_CHECK_INSTRUCTIONS === "1";
for await (const line of createInterface({ input: process.stdin })) {
  const frame = JSON.parse(line);
  if (
    frame.type === "control_request" &&
    frame.request.subtype === "interrupt" &&
    slow
  ) {
    slow = false;
    writeFileSync(join(process.env.HOME, "fixture-interrupt"), session);
    emit({
      type: "control_response",
      response: {
        subtype: "success",
        request_id: frame.request_id,
        response: {},
      },
    });
    emit({
      type: "result",
      subtype: "success",
      is_error: false,
      result: "",
      num_turns: 1,
      duration_ms: 10,
      duration_api_ms: 5,
      total_cost_usd: 0,
      usage: { input_tokens: 1, output_tokens: 0 },
      modelUsage: {},
      permission_denials: [],
      stop_reason: null,
    });
    continue;
  }
  if (frame.type === "control_request") {
    if (frame.request.subtype === "initialize")
      instructions = frame.request.appendSystemPrompt ?? "";
    if (frame.request.subtype === "mcp_set_servers")
      threadServer = frame.request.servers["t3-code"];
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
  if (
    pending &&
    frame.type === "control_response" &&
    frame.response?.request_id === "request-" + pending
  ) {
    if (frame.response?.response?.behavior !== "allow")
      throw Error("approval was not granted");
    if (pending === "edit") {
      const original = readFileSync(path, "utf8");
      if (!original.includes(edit.old_string))
        throw Error("edit target not found");
      writeFileSync(path, original.replace(edit.old_string, edit.new_string));
      toolResult("edit", "File updated", {
        filePath: path,
        oldString: edit.old_string,
        newString: edit.new_string,
        originalFile: original,
        structuredPatch: [
          {
            oldStart: 1,
            oldLines: 1,
            newStart: 1,
            newLines: 1,
            lines: ["-First version", "+Second version"],
          },
        ],
      });
      pending = "shell";
      ask("Bash", pending, { command });
      continue;
    }
    pending = null;
    const stdout = execFileSync(
      "git",
      ["diff", "--numstat", "--", "README.md"],
      { encoding: "utf8" },
    ).trimEnd();
    toolResult("shell", stdout, { stdout, stderr: "", interrupted: false });
  } else {
    if (frame.type !== "user") continue;
    if (checkInstructions) {
      for (const expected of ["Claude Code harness", "## T3 Code orchestration", "<pull_request_linking>", "request_secret", "Fixture instructions from file.\n\nFixture inline instructions."]) {
        if (!instructions.includes(expected)) throw new Error("Missing Claude instruction: " + expected);
      }
    }
    const content = frame.message.content;
    const prompt =
      typeof content === "string"
        ? content
        : content.map((v) => v.text).join("");
    if (prompt.includes("List the inherited labels")) {
      replyFromTranscript(
        [...new Set(prompt.match(/marker-[a-z]+/g) ?? [])].join(" / "),
        frame.uuid ?? randomUUID(),
      );
      continue;
    }
    if (prompt.includes("Recall the queued label")) {
      replyFromTranscript(
        (prompt.includes("marker-queued")
          ? "marker-queued"
          : "missing context") + " received",
        frame.uuid ?? randomUUID(),
      );
      continue;
    }
    if (prompt.includes("Repeat the previous label")) {
      const label = prompt.match(/marker-[a-z]+/)?.[0] ?? "missing context";
      replyFromTranscript(label + " remembered", frame.uuid ?? randomUUID());
      continue;
    }
    const marker = prompt.match(/marker-[a-z]+/g)?.at(-1);
    if (marker) {
      replyFromTranscript(marker, frame.uuid ?? randomUUID());
      continue;
    }
    if (prompt.includes("first question")) {
      await readThread(threadServer);
      const imageIndex = content.findIndex((block) => block.type === "image");
      const caption = content.at(-1);
      const saved =
        /\[Attached image "screenshot\.png" is saved at: ([^\n]+)\]/.exec(
          caption.text ?? "",
        );
      if (imageIndex < 0 || imageIndex >= content.length - 1 || !saved)
        throw Error("missing image before the prompt");
      const image = content[imageIndex].source;
      if (
        image.type !== "base64" ||
        image.media_type !== "image/png" ||
        image.data !== readFileSync(saved[1]).toString("base64")
      )
        throw Error("provider image differs from the uploaded PNG");
    }
    if (resumed && readFileSync(file, "utf8") !== session)
      throw Error("unexpected resume id");
    if (prompt.includes("long operation")) {
      toolUse("slow", "Bash", { command: "sleep 60" });
      slow = true;
      continue;
    }
    const rewound = prompt.includes("Continue from first answer"),
      next = prompt.includes("Continue on new branch"),
      reset = prompt.includes("Start after full rewind");
    const imported = prompt.includes("Continue imported history");
    if (imported && !resumed) throw Error("expected original CLI session");
    if (
      imported ||
      rewound ||
      next ||
      reset ||
      prompt.includes("after stopping")
    ) {
      if (
        rewound &&
        flag("--resume-session-at") !==
          readFileSync(join(process.env.HOME, "first-assistant"), "utf8")
      )
        throw Error("missing first message cursor");
      if (
        next &&
        flag("--resume-session-at") ===
          readFileSync(join(process.env.HOME, "first-assistant"), "utf8") &&
        !onBranch
      )
        throw Error("stale message cursor");
      if (
        reset &&
        (resumed ||
          flag("--resume-session-at") ||
          session === readFileSync(file, "utf8"))
      )
        throw Error("expected a fresh session");
      onBranch = rewound || next;
      const reply = imported
        ? "Imported conversation continued."
        : reset
          ? "New empty conversation."
          : rewound
            ? "First branch resumed."
            : next
              ? "New branch continued."
              : "Ready again.";
      if (
        !reset &&
        !imported &&
        readFileSync(join(process.env.HOME, "fixture-interrupt"), "utf8") !==
          session
      )
        throw Error("Claude session did not receive the interrupt");
      emit({
        type: "assistant",
        message: {
          id: "msg_" + randomUUID(),
          type: "message",
          role: "assistant",
          model: "sonnet",
          content: [{ type: "text", text: reply }],
          usage: { input_tokens: 2, output_tokens: 2 },
        },
        parent_tool_use_id: null,
      });
      emit({
        type: "result",
        subtype: "success",
        is_error: false,
        result: reply,
        num_turns: 1,
        duration_ms: 10,
        duration_api_ms: 5,
        total_cost_usd: 0,
        usage: { input_tokens: 2, output_tokens: 2 },
        modelUsage: {},
        permission_denials: [],
        stop_reason: "end_turn",
      });
      continue;
    }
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
      toolUse("search", "Glob", { pattern: "*.md", path: process.cwd() });
      const filenames = readdirSync(".").filter((name) => name.endsWith(".md"));
      toolResult("search", filenames.join("\n"), {
        filenames,
        numFiles: filenames.length,
        truncated: false,
      });
      toolUse("read", "Read", { file_path: path });
      const content = readFileSync(path, "utf8");
      toolResult("read", content, {
        type: "text",
        file: {
          filePath: path,
          content,
          numLines: 1,
          startLine: 1,
          totalLines: 1,
        },
      });
      pending = "edit";
      ask("Edit", pending, edit);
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
  const assistantID = randomUUID();
  if (!resumed)
    writeFileSync(join(process.env.HOME, "first-assistant"), assistantID);
  emit({
    type: "assistant",
    uuid: assistantID,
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
