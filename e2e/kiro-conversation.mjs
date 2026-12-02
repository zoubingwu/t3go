// Start and resume one Kiro conversation via the released servers' client interfaces.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, readFile, writeFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { connect, until, withServer } from "./server-fixture.mjs";

async function exercise(binary) {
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
                runtimeMode: "approval-required",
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
          } finally {
            c.close();
          }
        },
        { T3GO_KIRO_LOG: log, T3GO_KIRO_GATE: gate },
      );
    }
    const calls = (await readFile(log, "utf8")).trim().split("\n").map(JSON.parse);
    assert.equal(calls.filter((c) => c.threadRead).length, 2);
    assert.ok(calls.some((c) => c.method === "session/new" && c.cwd === repo));
    assert.ok(
      calls.some(
        (c) =>
          ["session/load", "session/resume"].includes(c.method) &&
          c.sessionId === "kiro-local-session",
      ),
    );
    console.log("Kiro conversation and restart passed:", binary);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
for (const binary of process.argv.slice(2)) await exercise(resolve(binary));
