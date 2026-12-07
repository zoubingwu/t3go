// Start and resume one Kiro conversation via the released servers' client interfaces.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, readFile, realpath, writeFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { connect, until, withServer } from "./server-fixture.mjs";

async function exercise(binary, runtimeMode) {
  const dir = await mkdtemp(join(tmpdir(), "t3-kiro-"));
  const repo = join(dir, "repo"),
    cli = join(dir, "kiro-cli"),
    gate = join(dir, "gate"),
    log = join(dir, "calls.jsonl");
  const fixture = fileURLToPath(new URL("./fixtures/kiro-acp.mjs", import.meta.url));
  const threadId = "kiro-chat",
    projectId = "kiro-project";
  try {
    await mkdir(repo);
    const file = join(repo, "message.txt");
    await writeFile(file, "Original\n");
    await writeFile(cli, `#!/bin/sh\nexec "${process.execPath}" "${fixture}" "$@"\n`, {
      mode: 0o755,
    });
    for (const [i, prompt] of ["First question", "Second question"].entries()) {
      await rm(gate, { force: true });
      await withServer(
        binary,
        dir,
        async (db, get, auth) => {
          const c = await connect(auth);
          const call = async (tag, input) => {
            const v = await c.call(tag, input);
            assert.equal(v._tag, "Success", JSON.stringify(v));
            return v.value;
          };
          try {
            if (i === 0) {
              await call("server.updateSettings", {
                providerInstanceMutation: {
                  operation: "upsert",
                  instanceId: "kiro",
                  instance: { driver: "kiro", enabled: true, config: { binaryPath: cli } },
                },
                patch: { enableProviderUpdateChecks: false },
              });
              const providers = await call("server.refreshProviders", { instanceId: "kiro" });
              const kiro = providers.providers.find((p) => p.instanceId === "kiro");
              assert.equal(kiro.status, "ready");
              assert.equal(kiro.version, "2.32.0");
              assert.equal(kiro.auth.email, "dev@example.invalid");
              assert.equal(kiro.models[0].name, "Fixture model");
              await call("projects.mutate", {
                type: "project.create",
                commandId: "project",
                projectId,
                title: "ACP",
                workspaceRoot: repo,
              });
              await call("orchestration.launchThread", {
                commandId: "launch",
                threadId,
                projectId,
                title: "Kiro conversation",
                runtimeMode,
                interactionMode: "default",
                modelSelection: { instanceId: "kiro", model: "default" },
                workspaceStrategy: { type: "root" },
                initialMessage: { messageId: "first", text: prompt, attachments: [] },
              });
            } else {
              const history = await call("orchestration.getThreadProjection", { threadId });
              assert.deepEqual(
                history.messages.map((m) => m.text),
                ["First question", "First reply complete."],
              );
              await call("orchestration.dispatchCommand", {
                type: "message.dispatch",
                threadId,
                commandId: "continue",
                messageId: "second",
                text: prompt,
                attachments: [],
                createdBy: "user",
                creationSource: "web",
                dispatchMode: { type: "start_immediately" },
              });
            }
            const timeline = c.stream("orchestration.subscribeThread", {
              threadId,
              requestCompletionMarker: true,
            });
            if (i && runtimeMode === "approval-required") {
              for (const [k, label] of ["Write File", "Review changes"].entries()) {
                const nativeId = k ? "turn-review" : "write-message";
                const req = await until(
                  () =>
                    timeline.list
                      .flatMap((v) =>
                        v.event?.type === "runtime-request.updated"
                          ? [v.event.payload]
                          : (v.projection?.runtimeRequests ?? []),
                      )
                      .find(
                        (r) => r.nativeRequestRef?.nativeId === nativeId && r.status === "pending",
                      ),
                  "Kiro approval " + label,
                );
                const state = await call("orchestration.getThreadProjection", { threadId });
                const card = state.turnItems.find((a) => a.requestId === req.id);
                assert.equal(card.prompt, label);
                assert.equal(card.requestKind, "command");
                assert.deepEqual(card.options, [
                  { decision: "accept", label: "Allow once" },
                  { decision: "decline", label: "Deny" },
                  { decision: "cancel", label: "Cancel" },
                ]);
                const node = state.nodes.find((n) => n.id === req.nodeId);
                assert.equal(node.parentNodeId, node.rootNodeId);
                assert.equal(node.status, "waiting");
                const edit = state.turnItems.find((a) => a.type === "file_change");
                assert.equal(edit.status, k ? "pending" : "running");
                assert.equal(
                  edit.fileName,
                  k ? pathToFileURL(await realpath(file)).href : await realpath(file),
                );
                assert.equal(await readFile(file, "utf8"), "Original\n");
                await call("orchestration.dispatchCommand", {
                  type: "runtime-request.respond",
                  threadId,
                  commandId: "approve-" + k,
                  requestId: req.id,
                  decision: "accept",
                });
              }
            }
            const text = i ? "Second reply" : "First reply";
            await until(() => {
              const terminal = timeline.list.find(
                (v) => v.event?.type === "run.updated" && v.event.payload.status === "failed",
              );
              assert.ok(!terminal, JSON.stringify(terminal?.event.payload));
              return timeline.list.some(
                (v) =>
                  (v.event?.payload.type === "assistant_message" &&
                    v.event.payload.text === text &&
                    v.event.payload.streaming) ||
                  v.projection?.turnItems?.some(
                    (it) => it.type === "assistant_message" && it.text === text && it.streaming,
                  ),
              );
            }, "Kiro streaming reply");
            await writeFile(gate, "done");
            await until(
              () =>
                timeline.list.some(
                  (v) =>
                    v.event?.type === "run.updated" &&
                    v.event.payload.userMessageId === (i ? "second" : "first") &&
                    v.event.payload.status === "completed",
                ),
              "Kiro completed",
            );
            const state = await call("orchestration.getThreadProjection", { threadId });
            if (i) {
              assert.equal(await readFile(file, "utf8"), "Approved edit\n");
              const edit = state.turnItems.find((a) => a.type === "file_change");
              assert.equal(edit.title, "Changed files");
              assert.equal(edit.status, "completed");
              assert.equal(edit.fileName, await realpath(file));
              assert.equal(edit.nativeItemRef.nativeId, "write-message");
              assert.deepEqual(
                state.runtimeRequests.map((r) => r.status),
                runtimeMode === "full-access" ? [] : ["resolved", "resolved"],
              );
            }
            assert.equal(state.messages.at(-1).text, text + " complete.");
            assert.equal(
              state.providerThreads.at(-1).nativeThreadRef.nativeId,
              "kiro-local-session",
            );
            const nativeTurn = "kiro-local-session:turn:" + (i + 1);
            assert.deepEqual(state.providerTurns.at(-1).nativeTurnRef, {
              driver: "kiro",
              nativeId: nativeTurn,
              strength: "weak",
            });
            assert.equal(
              state.turnItems.findLast((it) => it.type === "assistant_message").nativeItemRef
                .nativeId,
              nativeTurn + ":assistant:0",
            );
            if (i && runtimeMode === "full-access") {
              for (const [index, text] of [
                "Ordinary follow-up",
                "Compact fixture context",
                "First after compaction",
                "/help",
                "First plan question",
                "Plan follow-up",
              ].entries()) {
                if (text === "/help") {
                  await call("orchestration.dispatchCommand", {
                    type: "thread.interaction-mode.set",
                    threadId,
                    commandId: "plan",
                    interactionMode: "plan",
                  });
                }
                const messageId = "follow-up-" + index;
                await call("orchestration.dispatchCommand", {
                  type: "message.dispatch",
                  threadId,
                  commandId: messageId,
                  messageId,
                  text,
                  attachments: [],
                  createdBy: "user",
                  creationSource: "web",
                  dispatchMode: { type: "start_immediately" },
                });
                await until(() => {
                  const run = timeline.list.find((v) =>
                    v.event?.type === "run.updated" &&
                    v.event.payload.userMessageId === messageId &&
                    ["completed", "failed"].includes(v.event.payload.status),
                  );
                  if (run) assert.equal(run.event.payload.status, "completed", JSON.stringify(run));
                  return run;
                }, "Kiro follow-up " + text);
              }
            }
          } finally {
            c.close();
          }
        },
        { T3GO_KIRO_LOG: log, T3GO_KIRO_GATE: gate },
      );
    }
    const calls = (await readFile(log, "utf8")).trim().split("\n").map(JSON.parse);
    const prompts = [
      ["First question", "Default", true],
      ["Second question", "Default", true],
    ];
    if (runtimeMode === "full-access") {
      prompts.push(
        ["Ordinary follow-up", null, false],
        ["Compact fixture context", null, false],
        ["First after compaction", "Default", true],
        ["/help", null, false],
        ["First plan question", "Plan", false],
        ["Plan follow-up", null, false],
      );
    }
    assert.deepEqual(calls.filter((c) => c.prompt).map((c) => [c.prompt, c.mode, c.runtime]), prompts);
    assert.equal(calls.filter((c) => c.threadRead).length, prompts.length);
    const writes = calls.filter((c) => c.configId === "autopilot");
    if (runtimeMode === "full-access") assert.equal(writes.length, 0);
    else assert.ok(writes.length > 0 && writes.every((c) => c.value === "off"));
    assert.ok(calls.some((c) => c.method === "session/new" && c.cwd === repo));
    assert.ok(
      calls.some(
        (c) =>
          ["session/load", "session/resume"].includes(c.method) &&
          c.sessionId === "kiro-local-session",
      ),
    );
    console.log("Kiro stream, restart, MCP and file edit passed:", runtimeMode, binary);
  } finally {
    await rm(dir, { recursive: true, force: true, maxRetries: 5 });
  }
}
for (const binary of process.argv.slice(2)) {
  for (const mode of ["approval-required", "full-access"]) await exercise(resolve(binary), mode);
}
