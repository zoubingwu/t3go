import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtemp, mkdir, readFile, writeFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { connect, withServer } from "./server-fixture.mjs";

async function exercise(firstBinary, secondBinary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-fork-"));
  try {
    const repo = join(dir, "repo");
    await mkdir(repo);
    execFileSync("git", ["init", "-q", repo]);
    const env = await peerProvider(dir);
    env.T3GO_FIXTURE_FORKS = join(dir, "native");
    await mkdir(env.T3GO_FIXTURE_FORKS);
    await writeFile(env.T3GO_FIXTURE_GATE, "");
    for (const [phase, binary] of [
      ["fork", firstBinary],
      ["continue", secondBinary],
    ]) {
      await withServer(
        binary,
        dir,
        async (_, get, auth) => {
          const c = await connect(auth);
          const call = async (method, payload) => {
            const r = await c.call(method, payload);
            assert.equal(r._tag, "Success", JSON.stringify(r));
            return r.value;
          };
          const read = (threadId) => call("orchestration.getThreadProjection", { threadId });
          const command = (cmd) => call("orchestration.dispatchCommand", cmd);
          async function send(threadId, text) {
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
            for (let i = 0; i < 200; i++) {
              const state = await read(threadId);
              const run = state.runs.find((r) => r.userMessageId === text);
              if (run?.status === "completed") return state;
              assert.notEqual(run?.status, "failed", JSON.stringify(state.turnItems.at(-1)));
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
                modelSelection: { instanceId: "codex", model: "fixture" },
                workspaceStrategy: { type: "root" },
              });
              const first = await send("source", "marker-alpha");
              const second = await send("source", "marker-beta");
              assert.equal(second.messages.at(-1).text, "marker-alpha / marker-beta");
              const fork = {
                type: "thread.fork",
                commandId: "fork",
                sourceThreadId: "source",
                targetThreadId: "branch",
                sourcePoint: { type: "run", runId: first.runs[0].id },
                createdBy: "user",
                creationSource: "web",
              };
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
            } else {
              const branch = await send("branch", "marker-gamma");
              assert.equal(branch.messages.at(-1).text, "marker-alpha / marker-gamma");
              assert.equal(branch.contextTransfers[0].resolution.strategy, "native_fork");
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
              const forks = (await readFile(env.T3GO_FIXTURE_LOG, "utf8"))
                .trim()
                .split("\n")
                .map(JSON.parse)
                .filter(([method]) => method === "thread/fork");
              assert.equal(forks.length, 1);
              const params = forks[0][1];
              assert.equal(params.lastTurnId, source.providerTurns[0].nativeTurnRef.nativeId);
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
      "Prior-turn fork and independent continuation passed:",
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
for (const first of binaries) for (const second of binaries) await exercise(first, second);
