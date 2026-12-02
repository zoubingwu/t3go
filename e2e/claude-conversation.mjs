import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { connect, until, withServer } from "./server-fixture.mjs";

async function exercise(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-claude-chat-"));
  const projectId = "project",
    threadId = "chat";
  try {
    const workspaceRoot = join(dir, "work");
    await mkdir(workspaceRoot);
    await mkdir(join(dir, "userdata"));
    const script = fileURLToPath(
      new URL("./fixtures/claude-conversation.mjs", import.meta.url),
    );
    const binaryPath = join(dir, "claude");
    await writeFile(
      binaryPath,
      '#!/bin/sh\nexec "' + process.execPath + '" "' + script + '" "$@"\n',
      { mode: 0o755 },
    );
    await writeFile(
      join(dir, "userdata/settings.json"),
      JSON.stringify({
        providerInstances: {
          claudeAgent: {
            driver: "claudeAgent",
            enabled: true,
            config: { binaryPath },
          },
        },
      }),
    );
    let native;
    for (const i of [0, 1]) {
      await withServer(binary, dir, async (_, get, auth) => {
        const client = await connect(auth);
        const call = async (name, input) => {
          const result = await client.call(name, input);
          assert.equal(result._tag, "Success", JSON.stringify(result));
          return result.value;
        };
        try {
          if (i === 0) {
            await call("projects.mutate", {
              type: "project.create",
              projectId,
              commandId: "create",
              title: "Example",
              workspaceRoot,
            });
            await call("orchestration.launchThread", {
              threadId,
              projectId,
              commandId: "launch",
              title: "Chat",
              runtimeMode: "approval-required",
              interactionMode: "default",
              modelSelection: { instanceId: "claudeAgent", model: "sonnet" },
              workspaceStrategy: { type: "root" },
              initialMessage: {
                messageId: "one",
                text: "first question",
                attachments: [],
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
          if (i) {
            const req = await until(
              () =>
                stream.list
                  .flatMap((v) =>
                    v.event?.type === "runtime-request.updated"
                      ? [v.event.payload]
                      : (v.snapshot?.runtimeRequests ?? []),
                  )
                  .find((r) => r.status === "pending"),
              "Claude approval",
            );
            await call("orchestration.dispatchCommand", {
              type: "runtime-request.respond",
              threadId,
              commandId: "approve",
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
            const request = state.runtimeRequests.at(-1);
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
  console.log("Claude conversation, streaming and restart passed for", binary);
}
