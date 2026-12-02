import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  mkdtemp,
  mkdir,
  readFile,
  realpath,
  writeFile,
  rm,
} from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { outsideCall } from "./mcp-transport.mjs";
import { mcpClient, peerProvider } from "./peer-mcp-checks.mjs";
import { connect, withServer, until } from "./server-fixture.mjs";

async function exercise(firstBinary, secondBinary, provider) {
  const dir = await mkdtemp(join(tmpdir(), "t3-fork-"));
  try {
    await mkdir(join(dir, "repo"));
    const repo = await realpath(join(dir, "repo"));
    execFileSync("git", ["init", "-q", repo]);
    const env = await peerProvider(dir);
    env.T3GO_FIXTURE_FORKS = join(dir, "native");
    await mkdir(env.T3GO_FIXTURE_FORKS);
    await writeFile(env.T3GO_FIXTURE_GATE, "");
    {
      const script = await readFile(
        new URL("./fixtures/claude-conversation.mjs", import.meta.url),
        "utf8",
      );
      const binaryPath = join(dir, "bin", "claude");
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
    }
    let portableId;
    for (const [phase, binary] of [
      ["fork", firstBinary],
      ["continue", secondBinary],
      ...(provider === "claudeAgent" ? [["resume-branch", firstBinary]] : []),
    ]) {
      await withServer(
        binary,
        dir,
        async (db, get, auth) => {
          const c = await connect(auth);
          const call = async (method, payload) => {
            const r = await c.call(method, payload);
            assert.equal(r._tag, "Success", JSON.stringify(r));
            return r.value;
          };
          const read = (threadId) =>
            call("orchestration.getThreadProjection", { threadId });
          const command = (cmd) => call("orchestration.dispatchCommand", cmd);
          async function callTool(token, name, args) {
            const reply = await outsideCall(auth.base, token, name, args);
            assert.equal(reply?.isError, false, JSON.stringify(reply));
            return reply.structuredContent;
          }
          async function send(threadId, text, duringTurn) {
            await command({
              type: "message.dispatch",
              threadId,
              commandId: text,
              messageId: text,
              text,
              attachments: [],
              createdBy: "user",
              creationSource: "web",
              dispatchMode: { type: "start_immediately" },
            });
            if (duringTurn) await duringTurn();
            for (let i = 0; i < 200; i++) {
              const state = await read(threadId);
              const run = state.runs.find((r) => r.userMessageId === text);
              if (run?.status === "completed") return state;
              assert.notEqual(
                run?.status,
                "failed",
                JSON.stringify(state.turnItems.at(-1)),
              );
              await delay(50);
            }
            throw Error("missing completed run for " + text);
          }
          try {
            if (phase === "fork") {
              await call("projects.mutate", {
                type: "project.create",
                projectId: "project",
                commandId: "project",
                title: "Project",
                workspaceRoot: repo,
              });
              await call("orchestration.launchThread", {
                threadId: "source",
                commandId: "launch",
                projectId: "project",
                title: "Original",
                runtimeMode: "auto",
                interactionMode: "default",
                modelSelection: {
                  instanceId: provider,
                  model: provider === "codex" ? "fixture" : "sonnet",
                },
                workspaceStrategy: { type: "root" },
              });
              const first = await send("source", "marker-alpha");
              const sourcePoint = { type: "run", runId: first.runs[0].id };
              const createPortable = async (token, threadId) => {
                const reply = await callTool(token, "t3_thread_transfer", {
                  action: "fork",
                  threadId,
                  sourcePoint,
                  title: "Model switch",
                });
                assert.ok(reply.sequence > 0);
                assert.match(reply.targetThreadId, /^mcp:[a-f0-9-]+:fork$/);
                portableId = reply.targetThreadId;
                const child = await read(portableId);
                assert.equal(child.thread.createdBy, "agent");
                assert.equal(child.thread.creationSource, "mcp");
                assert.equal(child.thread.title, "Model switch");
                assert.equal(child.runs.length, 0);
                const { transfers } = await callTool(
                  token,
                  "t3_thread_transfer",
                  {
                    action: "status",
                    threadId,
                  },
                );
                assert.deepEqual(
                  transfers.find((t) => t.targetThreadId === portableId),
                  {
                    id: child.contextTransfers[0].id,
                    sourceThreadId: "source",
                    targetThreadId: portableId,
                    status: "pending",
                  },
                );
              };
              let duringTurn;
              if (provider === "codex") {
                await rm(env.T3GO_FIXTURE_GATE);
                duringTurn = async () => {
                  try {
                    await until(
                      () =>
                        db
                          .prepare(
                            "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE status='running'",
                          )
                          .get(),
                      "active calling turn",
                    );
                    const frames = (
                      await readFile(env.T3GO_FIXTURE_LOG, "utf8")
                    )
                      .trim()
                      .split("\n")
                      .map(JSON.parse);
                    const cfg = frames.findLast(
                      ([method, params]) =>
                        ["thread/start", "thread/resume"].includes(method) &&
                        params.config?.["mcp_servers.t3-code"],
                    )[1].config["mcp_servers.t3-code"];
                    await createPortable(
                      cfg.http_headers.Authorization.slice(7),
                      undefined,
                    );
                  } finally {
                    await writeFile(env.T3GO_FIXTURE_GATE, "");
                  }
                };
              } else {
                await createPortable(
                  await mcpClient(auth, "full-access"),
                  "source",
                );
              }
              const second = await send("source", "marker-beta", duringTurn);
              assert.equal(
                second.messages.at(-1).text,
                "marker-alpha / marker-beta",
              );
              const fork = {
                type: "thread.fork",
                commandId: "fork",
                sourceThreadId: "source",
                targetThreadId: "branch",
                sourcePoint: { type: "run", runId: first.runs[0].id },
                createdBy: "user",
                creationSource: "web",
              };
              const target =
                provider === "codex"
                  ? { instanceId: "claudeAgent", model: "sonnet" }
                  : { instanceId: "codex", model: "fixture" };
              const owner = await mcpClient(auth, "full-access");
              const reader = await mcpClient(auth, "read-only");
              const previous = await callTool(reader, "t3_thread_configure", {
                threadId: portableId,
              });
              assert.equal(previous.modelSelection.instanceId, provider);
              const selected = await callTool(owner, "t3_thread_configure", {
                threadId: portableId,
                modelSelection: target,
              });
              assert.ok(selected.sequence > 0);
              assert.deepEqual(
                await callTool(reader, "t3_thread_configure", {
                  threadId: portableId,
                }),
                { ...previous, modelSelection: target },
              );
              const receipt = await command(fork);
              assert.deepEqual(await command(fork), receipt);
              const branch = await read("branch");
              assert.equal(branch.thread.title, "Original fork");
              assert.equal(branch.thread.lineage.parentThreadId, "source");
              assert.equal(branch.thread.forkedFrom.runId, first.runs[0].id);
              assert.equal(branch.contextTransfers[0].status, "pending");
              assert.deepEqual(
                branch.visibleTurnItems
                  .filter((v) => v.visibility === "inherited" && v.item.text)
                  .map((v) => v.item.text),
                ["marker-alpha", "marker-alpha"],
              );
              assert.deepEqual(
                branch.contextTransfers[0].sourcePoint.providerTurnRef,
                first.providerTurns.at(-1).nativeTurnRef,
              );
            } else if (phase === "resume-branch") {
              const next = await send("branch", "marker-epsilon");
              assert.equal(
                next.messages.at(-1).text,
                "marker-alpha / marker-gamma / marker-epsilon",
              );
            } else {
              const branch = await send("branch", "marker-gamma");
              assert.equal(
                branch.messages.at(-1).text,
                "marker-alpha / marker-gamma",
              );
              assert.equal(
                branch.contextTransfers[0].resolution.strategy,
                "native_fork",
              );
              const source = await send("source", "marker-delta");
              assert.equal(
                source.messages.at(-1).text,
                "marker-alpha / marker-beta / marker-delta",
              );
              assert.deepEqual(branch.providerThreads.at(-1).forkedFrom, {
                providerThreadId: source.providerThreads[0].id,
                providerTurnId: source.providerTurns[0].id,
              });
              const result = branch.contextTransfers[0];
              assert.equal(result.status, "consumed");
              assert.deepEqual(
                result.resolution.providerThreadRef,
                branch.providerThreads[0].nativeThreadRef,
              );
              assert.notEqual(
                result.resolution.providerThreadRef.nativeId,
                source.providerThreads[0].nativeThreadRef.nativeId,
              );
              const portable = await send(
                portableId,
                provider === "codex"
                  ? "List the inherited labels"
                  : "marker-new",
              );
              if (provider === "codex") {
                assert.equal(portable.messages.at(-1).text, "marker-alpha");
              } else {
                const frames = (await readFile(env.T3GO_FIXTURE_LOG, "utf8"))
                  .trim()
                  .split("\n")
                  .map(JSON.parse);
                const inject = frames.find(
                  ([method, params]) =>
                    method === "thread/inject_items" &&
                    params.threadId ===
                      portable.providerThreads[0].nativeThreadRef.nativeId,
                );
                assert.ok(inject, "Codex received the branch history");
                assert.ok(JSON.stringify(inject).includes("marker-alpha"));
                assert.ok(!JSON.stringify(inject).includes("marker-beta"));
              }
              const transfer = portable.contextTransfers.find(
                (v) => v.targetThreadId === portableId,
              );
              assert.equal(transfer.status, "consumed");
              assert.equal(transfer.resolution.strategy, "portable_context");
              const handoff = portable.contextHandoffs.find(
                (v) => v.id === transfer.resolution.contextHandoffId,
              );
              assert.equal(handoff.id, portable.runs[0].contextHandoffId);
              assert.deepEqual(handoff.coveredRunOrdinals, { from: 1, to: 1 });
              assert.deepEqual(handoff.fromProviderThreadIds, [
                source.providerThreads[0].id,
              ]);
              assert.equal(handoff.summaryText, "");
              const stored = JSON.parse(
                db
                  .prepare(
                    "SELECT payload_json FROM orchestration_v2_projection_context_handoffs WHERE context_handoff_id=?",
                  )
                  .get(handoff.id).payload_json,
              );
              assert.ok(stored.history.coverage.includes("Thread: source."));
              assert.deepEqual(
                stored.history.messages.map((m) => m.text),
                ["marker-alpha", "marker-alpha"],
              );
              assert.ok(
                portable.turnItems.some(
                  (v) =>
                    v.contextHandoffId === handoff.id &&
                    v.title === "Fork context",
                ),
              );
              const merge = {
                type: "thread.merge_back",
                commandId: "merge",
                sourceThreadId: "branch",
                targetThreadId: "source",
                sourcePoint: { type: "run", runId: branch.runs.at(-1).id },
                createdBy: "user",
                creationSource: "web",
              };
              if (provider === "codex") {
                const token = await mcpClient(auth, "full-access");
                const result = await callTool(token, "t3_thread_transfer", {
                  action: "merge_back",
                  threadId: "branch",
                  targetThreadId: "source",
                });
                assert.ok(result.sequence > 0);
                assert.equal(result.targetThreadId, "source");
              } else {
                await command(merge);
              }

              const pending = (await read("source")).contextTransfers.find(
                (v) => v.type === "merge_back",
              );
              assert.equal(pending.status, "pending");
              assert.equal(pending.basePoint.runId, source.runs[0].id);
              const merged = await send(
                "source",
                provider === "codex"
                  ? "marker-merged"
                  : "List the inherited labels",
              );
              const applied = merged.contextTransfers.find(
                (v) => v.id === pending.id,
              );
              assert.equal(applied.status, "consumed");
              if (provider === "codex") {
                const reader = await mcpClient(auth, "read-only");
                const { transfers } = await callTool(
                  reader,
                  "t3_thread_transfer",
                  {
                    action: "status",
                    threadId: "branch",
                  },
                );
                assert.equal(
                  transfers.find((t) => t.id === applied.id).status,
                  "consumed",
                );
                const denied = await outsideCall(
                  auth.base,
                  reader,
                  "t3_thread_transfer",
                  { action: "fork", threadId: "branch" },
                );
                assert.equal(
                  JSON.parse(denied.content[0].text).code,
                  "capability_denied",
                );
              }
              assert.equal(applied.resolution.strategy, "fork_delta_context");
              const mergedRun = merged.runs.at(-1);
              assert.equal(applied.targetRunId, mergedRun.id);
              assert.equal(
                applied.resolution.contextHandoffId,
                mergedRun.contextHandoffId,
              );
              const card = merged.turnItems.find(
                (v) => v.contextHandoffId === mergedRun.contextHandoffId,
              );
              assert.equal(card.title, "Merge-back context");
              const delta = JSON.parse(
                db
                  .prepare(
                    "SELECT payload_json FROM orchestration_v2_projection_context_handoffs WHERE context_handoff_id=?",
                  )
                  .get(card.contextHandoffId).payload_json,
              );
              assert.equal(delta.strategy, "fork_delta_summary");
              assert.deepEqual(
                delta.history.messages.map((m) => m.text),
                ["marker-gamma", "marker-alpha / marker-gamma"],
              );
              assert.ok(delta.summaryText.includes("Covered fork runs: 1-1"));
              if (provider === "codex") {
                const input = (await readFile(env.T3GO_FIXTURE_LOG, "utf8"))
                  .trim()
                  .split("\n")
                  .map(JSON.parse)
                  .find(
                    ([method, params]) =>
                      method === "thread/inject_items" &&
                      params.threadId ===
                        source.providerThreads[0].nativeThreadRef.nativeId,
                  );
                assert.ok(JSON.stringify(input).includes("marker-gamma"));
              } else {
                assert.ok(merged.messages.at(-1).text.includes("marker-gamma"));
              }
              if (provider === "claudeAgent") {
                const native = branch.providerThreads[0];
                const sourceCursor =
                  source.providerTurns[0].nativeTurnRef.nativeId;
                const forkCursor = native.nativeMetadata?.forkHeadMessageId;
                assert.ok(forkCursor);
                assert.notEqual(forkCursor, sourceCursor);
                const transcriptDir = join(
                  dir,
                  ".claude",
                  "projects",
                  repo.replace(/[^a-zA-Z0-9]/g, "-"),
                );
                const transcript = await readFile(
                  join(
                    transcriptDir,
                    native.nativeThreadRef.nativeId + ".jsonl",
                  ),
                  "utf8",
                );
                const inherited = transcript
                  .trim()
                  .split("\n")
                  .map(JSON.parse)
                  .find((row) => row.uuid === forkCursor);
                assert.equal(inherited.message.content[0].text, "marker-alpha");
                assert.deepEqual(inherited.forkedFrom, {
                  sessionId: source.providerThreads[0].nativeThreadRef.nativeId,
                  messageUuid: sourceCursor,
                });
                return;
              }
              const forks = (await readFile(env.T3GO_FIXTURE_LOG, "utf8"))
                .trim()
                .split("\n")
                .map(JSON.parse)
                .filter(([method]) => method === "thread/fork");
              assert.equal(forks.length, 1);
              const params = forks[0][1];
              assert.equal(
                params.lastTurnId,
                source.providerTurns[0].nativeTurnRef.nativeId,
              );
              assert.equal(
                params.config["shell_environment_policy.set.T3CODE_THREAD_ID"],
                "branch",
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
      provider,
      "prior-turn fork and independent continuation passed:",
      firstBinary,
      "→",
      secondBinary,
    );
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const binaries = process.argv.slice(2).map((p) => resolve(p));
assert.ok(binaries.length);
for (const first of binaries)
  for (const second of binaries)
    for (const provider of ["codex", "claudeAgent"])
      await exercise(first, second, provider);
