import { execFileSync } from "node:child_process";
import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { connect, until, withServer } from "./server-fixture.mjs";

async function stopAndContinue(call, stream, native) {
  const threadId = "chat";
  const send = (messageId, text) =>
    call("orchestration.dispatchCommand", {
      type: "message.dispatch",
      threadId,
      commandId: "send-" + messageId,
      messageId,
      text,
      createdBy: "user",
      creationSource: "web",
      attachments: [],
      dispatchMode: { type: "start_immediately" },
    });
  await send("slow-message", "Start a long operation");
  const card = await until(
    () =>
      stream.list.find(
        (v) =>
          v.event?.type === "turn-item.updated" &&
          v.event.payload.nativeItemRef?.nativeId === "slow" &&
          v.event.payload.status === "running",
      )?.event.payload,
    "active command",
  );
  await call("orchestration.dispatchCommand", {
    type: "run.interrupt",
    commandId: "stop-tool",
    threadId,
    runId: card.runId,
  });
  await until(
    () =>
      stream.list.some(
        (v) =>
          v.event?.type === "run.updated" &&
          v.event.payload.id === card.runId &&
          v.event.payload.status === "interrupted",
      ),
    "interrupted run",
  );
  const state = await call("orchestration.getThreadProjection", { threadId });
  const ended = state.turnItems.find((v) => v.id === card.id);
  assert.equal(ended.status, "interrupted");
  assert.equal(
    state.nodes.find((v) => v.id === card.nodeId).status,
    "interrupted",
  );
  await send("follow-up", "Continue after stopping");
  await until(
    () =>
      stream.list.some(
        (v) =>
          v.event?.type === "run.updated" &&
          v.event.payload.ordinal === 4 &&
          v.event.payload.status === "completed",
      ),
    "completed follow-up",
  );
  const resumed = await call("orchestration.getThreadProjection", { threadId });
  assert.equal(resumed.messages.at(-1).text, "Ready again.");
  assert.equal(resumed.providerThreads[0].nativeThreadRef.nativeId, native);
}

async function rewindTo(call, stream, work, ordinal) {
  const threadId = "chat";
  const before = await call("orchestration.getThreadProjection", { threadId });
  const checkpoint = before.checkpoints.find(
    (c) => (c.appRunOrdinal ?? 0) === ordinal && c.status === "ready",
  );
  assert.ok(checkpoint, "ready checkpoint at " + ordinal);
  await call("orchestration.dispatchCommand", {
    type: "checkpoint.rollback",
    threadId,
    commandId: "rewind-" + ordinal,
    scopeId: checkpoint.scopeId,
    checkpointId: checkpoint.id,
  });
  const last = before.runs.at(-1).id;
  await until(
    () =>
      stream.list.some(
        (v) =>
          v.event?.type === "run.updated" &&
          v.event.payload.id === last &&
          v.event.payload.status === "rolled_back",
      ),
    "rewind to " + ordinal,
  );
  const state = await call("orchestration.getThreadProjection", { threadId });
  assert.equal(
    await readFile(join(work, "README.md"), "utf8"),
    "First version\n",
  );
  assert.ok(
    state.runs
      .filter((r) => r.ordinal > ordinal)
      .every((r) => r.status === "rolled_back"),
  );
  if (ordinal)
    assert.equal(
      state.runs.find((r) => r.ordinal === ordinal).status,
      "completed",
    );
  return state;
}

async function continueRewind(call, client, work) {
  const threadId = "chat";
  const stream = client.stream("orchestration.subscribeThread", {
    threadId,
    requestCompletionMarker: true,
    acceptBoundedSnapshot: true,
  });
  const state = await call("orchestration.getThreadProjection", { threadId });
  const target = state.providerTurns.find((t) => t.ordinal === 1).nativeTurnRef;
  assert.deepEqual(state.providerThreads[0].nativeConversationHeadRef, target);
  const send = async (id, text, reply) => {
    await call("orchestration.dispatchCommand", {
      type: "message.dispatch",
      threadId,
      commandId: "send-" + id,
      messageId: id,
      text,
      createdBy: "user",
      creationSource: "web",
      attachments: [],
      dispatchMode: { type: "start_immediately" },
    });
    await until(
      () =>
        stream.list.some(
          (v) =>
            v.event?.type === "run.updated" &&
            v.event.payload.userMessageId === id &&
            v.event.payload.status === "completed",
        ),
      "reply to " + id,
    );
    const next = await call("orchestration.getThreadProjection", { threadId });
    assert.equal(next.messages.at(-1).text, reply);
    return next;
  };
  const fresh = await send(
    "rewound",
    "Continue from first answer",
    "First branch resumed.",
  );
  assert.equal(fresh.providerThreads[0].nativeConversationHeadRef, null);
  await send("next", "Continue on new branch", "New branch continued.");
  const empty = await rewindTo(call, stream, work, 0);
  const resetID = empty.thread.activeProviderThreadId;
  assert.notEqual(resetID, state.thread.activeProviderThreadId);
  const reset = await send(
    "reset",
    "Start after full rewind",
    "New empty conversation.",
  );
  const provider = reset.providerThreads.find((p) => p.id === resetID);
  assert.equal(provider.nativeConversationHeadRef, null);
  assert.notEqual(
    provider.nativeThreadRef.nativeId,
    state.providerThreads[0].nativeThreadRef.nativeId,
  );
}

async function exercise(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-claude-chat-"));
  const projectId = "project",
    threadId = "chat";
  try {
    const workspaceRoot = join(dir, "repo"),
      work = join(dir, "work");
    await mkdir(workspaceRoot);
    const git = (...args) =>
      execFileSync("git", ["-C", workspaceRoot, ...args], {
        env: {
          ...process.env,
          GIT_CONFIG_GLOBAL: "/dev/null",
          GIT_CONFIG_NOSYSTEM: "1",
        },
        stdio: "pipe",
      });
    git("init", "-b", "main");
    await writeFile(join(workspaceRoot, "README.md"), "First version\n");
    git("add", "README.md");
    git(
      "-c",
      "user.name=Fixture",
      "-c",
      "user.email=fixture@localhost",
      "commit",
      "-m",
      "Initial project",
    );
    git("worktree", "add", "-q", "-b", "topic", work);
    await mkdir(join(dir, "userdata"));
    const script = fileURLToPath(
      new URL("./fixtures/claude-conversation.mjs", import.meta.url),
    );
    const binaryPath = join(dir, "claude");
    const promptPath = join(dir, "claude-instructions.txt");
    await writeFile(promptPath, "Fixture instructions from file.\n");
    await writeFile(
      binaryPath,
      '#!/bin/sh\nexport T3GO_CLAUDE_CHECK_INSTRUCTIONS=1\nexec "' + process.execPath + '" "' + script + '" "$@"\n',
      { mode: 0o755 },
    );
    await writeFile(
      join(dir, "userdata/settings.json"),
      JSON.stringify({
        providerInstances: {
          claudeAgent: {
            driver: "claudeAgent",
            enabled: true,
            config: {
              binaryPath,
              launchArgs: `--append-system-prompt-file "${promptPath}" --append-system-prompt "Fixture inline instructions."`,
            },
          },
        },
      }),
    );
    const png = Buffer.from(
      "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGNwaDgAAAKEAYEml6crAAAAAElFTkSuQmCC",
      "base64",
    );
    const image = {
      type: "image",
      name: "screenshot.png",
      mimeType: "image/png",
      sizeBytes: png.length,
    };
    let native;
    for (const i of [0, 1, 2]) {
      await withServer(binary, dir, async (_, get, auth) => {
        const client = await connect(auth);
        const call = async (name, input) => {
          const result = await client.call(name, input);
          assert.equal(result._tag, "Success", JSON.stringify(result));
          return result.value;
        };
        try {
          if (i === 2) {
            await continueRewind(call, client, work);
            return;
          }
          if (i === 0) {
            await call("projects.mutate", {
              type: "project.create",
              projectId,
              commandId: "create",
              title: "Example",
              workspaceRoot,
            });
            const upload = await call("attachments.createUploadUrl", image);
            const uploaded = await fetch(auth.base + upload.relativeUrl, {
              method: "POST",
              body: png,
            });
            assert.equal(uploaded.status, 204);
            await call("orchestration.launchThread", {
              threadId,
              projectId,
              commandId: "launch",
              title: "Chat",
              runtimeMode: "approval-required",
              interactionMode: "default",
              modelSelection: { instanceId: "claudeAgent", model: "sonnet" },
              workspaceStrategy: {
                type: "existing_worktree",
                worktreePath: work,
                branch: "topic",
              },
              initialMessage: {
                messageId: "one",
                text: "first question",
                attachments: [{ ...image, id: upload.attachmentId }],
              },
            });
          } else {
            const saved = await (
              await get("/api/orchestration/threads/chat")
            ).json();
            assert.deepEqual(
              saved.projection.messages.map((m) => m.text),
              ["first question", "First answer."],
            );
            const [savedImage] = saved.projection.messages[0].attachments;
            for (const [key, value] of Object.entries(image))
              assert.equal(savedImage[key], value);
            const asset = await call("assets.createUrl", {
              resource: {
                _tag: "attachment",
                attachmentId: savedImage.id,
                disposition: "inline",
              },
            });
            const response = await get(asset.relativeUrl, false);
            assert.equal(response.status, 200);
            assert.equal(response.headers.get("content-type"), "image/png");
            assert.deepEqual(Buffer.from(await response.arrayBuffer()), png);
            await call("orchestration.dispatchCommand", {
              type: "message.dispatch",
              commandId: "continue",
              messageId: "two",
              threadId,
              createdBy: "user",
              creationSource: "web",
              text: "second question",
              attachments: [],
              dispatchMode: { type: "start_immediately" },
            });
          }
          const stream = client.stream("orchestration.subscribeThread", {
            threadId,
            requestCompletionMarker: true,
            acceptBoundedSnapshot: true,
          });
          const started = new Map();
          for (const tool of i ? ["edit", "shell"] : []) {
            const req = await until(
              () =>
                stream.list
                  .flatMap((v) =>
                    v.event?.type === "runtime-request.updated"
                      ? [v.event.payload]
                      : (v.snapshot?.runtimeRequests ?? []),
                  )
                  .find(
                    (r) =>
                      r.status === "pending" &&
                      r.nativeRequestRef?.nativeId === tool,
                  ),
              "Claude approval",
            );
            const type = tool === "edit" ? "file_change" : "command_execution";
            const active = await until(
              () =>
                stream.list
                  .flatMap((v) =>
                    v.event?.type === "turn-item.updated"
                      ? [v.event.payload]
                      : (v.snapshot?.turnItems ?? []),
                  )
                  .find(
                    (v) =>
                      v.nativeItemRef?.nativeId === tool &&
                      v.type === type &&
                      v.status === "running",
                  ),
              "running " + type,
            );
            started.set(tool, active);
            const current = await call("orchestration.getThreadProjection", {
              threadId,
            });
            const approval = current.nodes.find((n) => n.id === req.nodeId);
            assert.equal(approval.runtimeRequestId, req.id);
            assert.equal(approval.parentNodeId, active.nodeId);
            assert.equal(approval.status, "waiting");
            await call("orchestration.dispatchCommand", {
              type: "runtime-request.respond",
              threadId,
              commandId: "approve-" + tool,
              requestId: req.id,
              decision: "accept",
            });
          }
          const first = i ? "Second" : "First";
          const item = await until(() => {
            const fail = stream.list.find(
              (v) =>
                v.event?.type === "run.updated" &&
                v.event.payload.status === "failed",
            );
            assert.ok(
              !fail,
              JSON.stringify(
                stream.list
                  .map((v) => v.event?.payload.failure)
                  .filter(Boolean),
              ),
            );
            return stream.list
              .flatMap((v) =>
                v.event?.type === "turn-item.updated"
                  ? [v.event.payload]
                  : (v.snapshot?.turnItems ?? []),
              )
              .find((v) => v.text === first && v.streaming);
          }, "Claude streamed text");
          assert.equal(item.nativeItemRef.driver, "claudeAgent");
          await writeFile(join(dir, "finish-" + i), "");
          await until(
            () =>
              stream.list.some(
                (v) =>
                  v.event?.type === "run.updated" &&
                  v.event.payload.id === item.runId &&
                  v.event.payload.status === "completed",
              ),
            "Claude completion",
          );
          const state = await call("orchestration.getThreadProjection", {
            threadId,
          });
          const turn = state.providerTurns.at(-1);
          assert.equal(turn.nativeTurnRef.strength, "weak");
          assert.match(turn.nativeTurnRef.nativeId, /^[0-9a-f-]{36}$/);
          assert.deepEqual(turn.turnTokenUsage, {
            usageScope: "main_agent",
            hasSubagents: false,
            models: ["sonnet"],
            usageStatus: "complete",
            inputTokens: 5,
            outputTokens: 2,
          });
          if (i) {
            async function detail(tool, type) {
              const card = state.turnItems.find(
                (v) => v.nativeItemRef?.nativeId === tool && v.type === type,
              );
              assert.ok(card, tool);
              assert.equal(card.status, "completed");
              assert.equal(card.providerTurnId, turn.id);
              const active = started.get(tool);
              if (active) {
                assert.equal(card.id, active.id);
                assert.equal(card.nodeId, active.nodeId);
                assert.equal(card.startedAt, active.startedAt);
              }
              return (
                await call("orchestration.getTurnItem", {
                  threadId,
                  itemId: card.id,
                })
              ).item;
            }
            assert.deepEqual(
              state.nodes
                .filter((n) => n.kind === "approval_request")
                .map((n) => n.status),
              ["completed", "completed"],
            );
            const search = await detail("search", "dynamic_tool");
            assert.equal(search.title, "Searched *.md in work");
            assert.deepEqual(search.output.filenames, ["README.md"]);
            const read = await detail("read", "dynamic_tool");
            assert.equal(read.title, "Read " + read.input.file_path);
            assert.equal(read.output.file.content, "First version\n");
            const edit = await detail("edit", "file_change");
            assert.equal(edit.fileName, read.input.file_path);
            assert.equal(
              edit.diffStr,
              "--- " +
                edit.fileName +
                "\n+++ " +
                edit.fileName +
                "\n@@ -1,1 +1,1 @@\n-First version\n+Second version\n",
            );
            const shell = await detail("shell", "command_execution");
            assert.equal(shell.input, "git diff --numstat -- README.md");
            assert.equal(shell.output, "1\t1\tREADME.md");
            const preview = await call("review.getDiffPreview", {
              cwd: work,
              sourceKind: "working-tree",
            });
            const source = preview.sources.find((s) =>
              s.files.some((f) => f.path === "README.md"),
            );
            assert.match(source.diff, /\+Second version/);
            const request = state.runtimeRequests.find(
              (r) => r.nativeRequestRef.nativeId === "shell",
            );
            assert.equal(request.status, "resolved");
            assert.equal(request.nativeRequestRef.nativeId, "shell");
            assert.equal(request.decision, "accept");
          }
          const reply = state.messages.at(-1);
          assert.equal(reply.id, item.messageId);
          assert.equal(reply.text, first + " answer.");
          assert.equal(state.messages.length, (i + 1) * 2);
          const ref = state.providerThreads[0].nativeThreadRef;
          assert.equal(ref.driver, "claudeAgent");
          if (i) assert.equal(ref.nativeId, native);
          native = ref.nativeId;
          if (!i) {
            await until(
              () =>
                stream.list.some(
                  (v) =>
                    v.event?.type === "checkpoint.captured" &&
                    v.event.payload.appRunOrdinal === 1 &&
                    v.event.payload.status === "ready",
                ),
              "first file checkpoint",
            );
          }
          if (i) {
            await stopAndContinue(call, stream, native);
            await rewindTo(call, stream, work, 1);
          }
        } finally {
          client.close();
        }
      });
    }
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
assert.ok(process.argv.length > 2);
for (const binary of process.argv.slice(2)) {
  await exercise(resolve(binary));
  console.log(
    "Claude conversation, MCP thread read, workspace edit, interruption, rewind and restart passed for",
    binary,
  );
}
