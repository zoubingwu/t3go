import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { mkdtemp, mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { connect, withServer } from "./server-fixture.mjs";

async function exercise(firstBinary, secondBinary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-switch-"));
  try {
    const env = await peerProvider(dir);
    env.T3GO_FIXTURE_FORKS = join(dir, "native");
    const repo = join(dir, "project");
    await Promise.all(
      [env.T3GO_FIXTURE_FORKS, repo].map((path) => mkdir(path)),
    );
    await writeFile(env.T3GO_FIXTURE_GATE, "");
    const binaryPath = join(dir, "bin", "claude");
    const script = await readFile(
      new URL("./fixtures/claude-conversation.mjs", import.meta.url),
      "utf8",
    );
    await writeFile(
      binaryPath,
      script.replace(/^#![^\n]+/, "#!" + process.execPath),
      { mode: 0o755 },
    );
    await mkdir(join(dir, "userdata"));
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
    const threadId = "chat";
    const codex = { instanceId: "codex", model: "fixture" },
      claude = { instanceId: "claudeAgent", model: "sonnet" };
    const label = "marker-" + randomUUID().replace(/[^a-f]/g, "");
    let originalNative;
    for (const phase of ["first-switch", "switch-back"]) {
      await withServer(
        phase === "first-switch" ? firstBinary : secondBinary,
        dir,
        async (db, __, auth) => {
          const delivery = db.prepare(
            "SELECT json_extract(payload_json,'$.delivery.status') AS status FROM orchestration_v2_projection_context_handoffs WHERE context_handoff_id=?",
          );
          const deliveryStatus = (id) => delivery.get(id)?.status;
          const c = await connect(auth);
          async function call(method, payload) {
            const r = await c.call(method, payload);
            assert.equal(r._tag, "Success", JSON.stringify(r));
            return r.value;
          }
          const command = (cmd) =>
            call("orchestration.dispatchCommand", {
              threadId,
              commandId: randomUUID(),
              ...cmd,
            });
          async function dispatch(text, extra = {}) {
            const messageId = randomUUID();
            await command({
              type: "message.dispatch",
              messageId,
              text,
              attachments: [],
              createdBy: "user",
              creationSource: "web",
              dispatchMode: { type: "start_immediately" },
              ...extra,
            });
            return messageId;
          }
          const send = async (text) => finished(await dispatch(text));
          async function finished(messageId) {
            for (let i = 0; i < 200; i++) {
              const p = await call("orchestration.getThreadProjection", {
                threadId,
              });
              const run = p.runs.find((r) => r.userMessageId === messageId);
              if (run?.status === "completed") return p;
              assert.notEqual(
                run?.status,
                "failed",
                JSON.stringify(p.turnItems.at(-1)),
              );
              await delay(50);
            }
            throw Error("timed out waiting for reply");
          }
          try {
            if (phase === "first-switch") {
              await call("projects.mutate", {
                type: "project.create",
                commandId: "project",
                projectId: "project",
                title: "Project",
                workspaceRoot: repo,
              });
              await call("orchestration.launchThread", {
                threadId,
                commandId: "launch",
                projectId: "project",
                title: "Chat",
                runtimeMode: "auto",
                interactionMode: "default",
                modelSelection: codex,
                workspaceStrategy: { type: "root" },
              });
              const first = await send(label);
              originalNative =
                first.providerThreads[0].nativeThreadRef.nativeId;
              await command({
                type: "thread.model-selection.set",
                modelSelection: claude,
              });
              const p = await send("Repeat the previous label");
              assert.equal(p.messages.at(-1).text, label + " remembered");
              assert.equal(p.providerThreads.length, 2);
              const [h] = p.contextHandoffs;
              assert.equal(h.strategy, "full_thread_summary");
              assert.deepEqual(h.coveredRunOrdinals, { from: 1, to: 1 });
              assert.equal(deliveryStatus(h.id), "inline");
              assert.equal(p.runs.at(-1).contextHandoffId, h.id);
              assert.equal(
                p.contextTransfers[0].sourcePoint.runId,
                p.runs[0].id,
              );
              assert.ok(
                p.turnItems.some(
                  (item) =>
                    item.type === "handoff" && item.contextHandoffId === h.id,
                ),
              );
            } else {
              await command({ type: "provider.switch", modelSelection: codex });
              const p = await send("marker-back");
              assert.equal(p.providerThreads.length, 2);
              const active = p.providerThreads.find(
                (v) => v.id === p.thread.activeProviderThreadId,
              );
              assert.equal(active.nativeThreadRef.nativeId, originalNative);
              const h = p.contextHandoffs.find(
                (h) => h.id === p.runs.at(-1).contextHandoffId,
              );
              assert.equal(h.strategy, "delta_since_target_last_seen");
              assert.deepEqual(h.coveredRunOrdinals, { from: 2, to: 2 });
              assert.equal(deliveryStatus(h.id), "injected");
              const transfer = p.contextTransfers.find(
                (v) => v.id === h.transferId,
              );
              assert.equal(transfer.basePoint.runId, p.runs[0].id);
              assert.equal(transfer.sourcePoint.runId, p.runs[1].id);
              const injected = (await readFile(env.T3GO_FIXTURE_LOG, "utf8"))
                .trim()
                .split("\n")
                .map(JSON.parse)
                .filter(([method]) => method === "thread/inject_items");
              assert.equal(injected.length, 1);
              assert.ok(
                JSON.stringify(injected[0]).includes(label + " remembered"),
              );
              await rm(env.T3GO_FIXTURE_GATE);
              await dispatch("marker-queued");
              const queued = await dispatch("Recall the queued label", {
                modelSelection: claude,
                dispatchMode: { type: "queue_after_active" },
              });
              const waiting = await call("orchestration.getThreadProjection", {
                threadId,
              });
              assert.equal(
                waiting.runs.find((r) => r.userMessageId === queued).status,
                "queued",
              );
              await writeFile(env.T3GO_FIXTURE_GATE, "");
              const done = await finished(queued);
              const lastRun = done.runs.find((r) => r.userMessageId === queued);
              const delta = done.contextHandoffs.find(
                (v) => v.id === lastRun.contextHandoffId,
              );
              assert.deepEqual(delta.coveredRunOrdinals, { from: 3, to: 4 });
              assert.equal(delta.strategy, "delta_since_target_last_seen");
              assert.equal(done.thread.providerInstanceId, "claudeAgent");
              assert.ok(
                done.messages.at(-1).text.endsWith("marker-queued received"),
              );
            }
          } finally {
            c.close();
          }
        },
        env,
      );
    }
    console.log(
      "Codex → Claude → original Codex context passed:",
      firstBinary,
      "→",
      secondBinary,
    );
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const binaries = process.argv.slice(2).map((path) => resolve(path));
assert.ok(binaries.length);
for (const first of binaries)
  for (const second of binaries) await exercise(first, second);
