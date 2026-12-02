// Exercise one conversation as the client sees it, including continuation after restart.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtemp, mkdir, rename, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { connect, until, withServer } from "./server-fixture.mjs";

const threadId = "conversation";
const projectId = "project";
const prompts = ["What does this project do?", "Summarize that in one line."];
const replies = ["This project runs a server.", "It runs a server."];

async function reviewFromTerminal(client, call, cwd) {
  const key = { threadId, terminalId: "workspace" };
  await call("terminal.open", { ...key, cwd, env: { T3CODE_TERMINAL_SHELL: "/bin/sh" } });
  try {
    const stream = client.stream("terminal.attach", { ...key, cols: 80, rows: 24 });
    await until(() => stream.list.some((e) => e.type === "snapshot"), "terminal attached");
    await call("terminal.write", {
      ...key,
      data: "printf 'Example server v2\\n' > README.md && git diff --numstat README.md\n",
    });
    await until(
      () =>
        stream.list
          .filter((e) => e.type === "output")
          .map((e) => e.data)
          .join("")
          .includes("1\t1\tREADME.md"),
      "Git output from the project terminal",
    );
    const preview = await call("review.getDiffPreview", { cwd, sourceKind: "working-tree" });
    const source = preview.sources.find((s) => s.files.some((f) => f.path === "README.md"));
    assert.match(source.diff, /\+Example server v2/);
  } finally {
    await call("terminal.close", key);
  }
}

async function exercise(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-conversation-"));
  try {
    const workspaceRoot = join(dir, "work");
    await mkdir(workspaceRoot);
    const git = (...args) =>
      execFileSync("git", ["-C", workspaceRoot, ...args], {
        stdio: "pipe",
        env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_NOSYSTEM: "1" },
      });
    git("init", "-b", "main");
    await writeFile(join(workspaceRoot, "README.md"), "Example server\n");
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
    const env = await peerProvider(dir);
    const gate = env.T3GO_FIXTURE_GATE;
    async function emit(...messages) {
      await writeFile(gate + "-tmp", JSON.stringify(messages));
      await rename(gate + "-tmp", gate + "-notifications");
    }
    let nativeThread;
    for (const [i, prompt] of prompts.entries()) {
      await rm(gate, { force: true });
      await withServer(
        binary,
        dir,
        async (_, get, auth) => {
          const client = await connect(auth);
          const call = async (method, payload) => {
            const response = await client.call(method, payload);
            assert.equal(response._tag, "Success", JSON.stringify(response));
            return response.value;
          };
          const projection = () => call("orchestration.getThreadProjection", { threadId });
          try {
            if (i === 0) {
              assert.ok((await call("server.getConfig", {})).environment.serverVersion);
              await call("projects.mutate", {
                type: "project.create",
                projectId,
                commandId: "create",
                title: "Example",
                workspaceRoot,
              });
              await call("orchestration.launchThread", {
                projectId,
                threadId,
                commandId: "launch",
                title: "Example conversation",
                runtimeMode: "auto",
                interactionMode: "default",
                modelSelection: { instanceId: "codex", model: "fixture" },
                workspaceStrategy: { type: "root" },
                initialMessage: { messageId: "first", text: prompt, attachments: [] },
              });
            } else {
              const response = await get("/api/orchestration/threads/" + threadId);
              assert.equal(response.status, 200);
              assert.deepEqual(
                (await response.json()).projection.messages.map((m) => m.text),
                [prompts[0], replies[0]],
              );
              await call("orchestration.dispatchCommand", {
                type: "message.dispatch",
                commandId: "continue",
                messageId: "second",
                threadId,
                createdBy: "user",
                creationSource: "web",
                text: prompt,
                attachments: [],
                dispatchMode: { type: "start_immediately" },
              });
            }
            const timeline = client.stream("orchestration.subscribeThread", {
              threadId,
              requestCompletionMarker: true,
              acceptBoundedSnapshot: true,
            });
            await until(
              () => timeline.list.some((v) => v.kind === "synchronized"),
              "thread subscription",
            );
            const id = "answer-" + i;
            const item = { id, type: "agentMessage", phase: "final_answer", text: "" };
            const partial = replies[i].split(" ")[0];
            await emit(
              { method: "item/started", params: { startedAtMs: Date.now(), item } },
              { method: "item/agentMessage/delta", params: { itemId: id, delta: partial } },
            );
            const live = await until(
              () =>
                timeline.list.find(
                  (v) => v.event?.type === "turn-item.updated" && v.event.payload.text === partial,
                )?.event.payload,
              "first visible reply chunk",
            );
            assert.equal(live.streaming, true);
            assert.equal(live.phase, "final_answer");
            assert.equal(live.nativeItemRef.nativeId, id);
            assert.ok(live.providerTurnId);
            await emit({
              method: "item/completed",
              params: { completedAtMs: Date.now(), item: { ...item, text: replies[i] } },
            });
            await until(
              () =>
                timeline.list.some(
                  (v) => v.event?.payload.id === live.id && v.event.payload.streaming === false,
                ),
              "completed reply",
            );
            await writeFile(gate, "");
            await until(
              () =>
                timeline.list.some(
                  (v) =>
                    v.event?.type === "run.updated" &&
                    v.event.payload.id === live.runId &&
                    v.event.payload.status === "completed",
                ),
              "completed turn",
            );
            const state = await projection();
            assert.deepEqual(
              state.messages.map((m) => m.text),
              prompts.slice(0, i + 1).flatMap((q, n) => [q, replies[n]]),
            );
            assert.equal(state.messages.at(-1).id, live.messageId);
            assert.equal(state.messages.at(-1).nodeId, live.nodeId);
            assert.equal(state.providerThreads.length, 1);
            const ref = state.providerThreads[0].nativeThreadRef.nativeId;
            if (i) assert.equal(ref, nativeThread);
            nativeThread = ref;
            if (i === 1) await reviewFromTerminal(client, call, workspaceRoot);
          } finally {
            client.close();
          }
        },
        env,
      );
    }
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

assert.ok(process.argv.length >= 3, "pass a released server binary");
for (const path of process.argv.slice(2)) {
  await exercise(resolve(path));
  console.log(
    path +
      " passed login, project creation, live reply, restart, history, follow-up, terminal and working-tree diff.",
  );
}
