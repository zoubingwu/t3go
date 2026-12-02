// Exercise the sidebar title through WebSocket, MCP, text generation and restart.
import assert from "node:assert/strict";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { outsideCall } from "./mcp-transport.mjs";
import { mcpClient, peerProvider } from "./peer-mcp-checks.mjs";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

async function exercise(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-title-"));
  const threadId = "conversation",
    prompt = "Review the workspace settings";
  const generated = "Workspace Settings Review";
  try {
    const env = await peerProvider(dir);
    env.T3GO_FIXTURE_REPORT = prompt;
    env.T3GO_FIXTURE_TITLE = generated;
    await writeFile(env.T3GO_FIXTURE_GATE, "");
    for (const restarted of [false, true]) {
      await withServer(
        binary,
        dir,
        async (db, _, auth) => {
          const client = await connect(auth);
          const rpc = async (name, args) => {
            const r = await client.call(name, args);
            assert.equal(r._tag, "Success", JSON.stringify(r));
            return r.value;
          };
          try {
            const token = await mcpClient(auth, "full-access");
            const tool = async (name, args) => {
              const r = await outsideCall(auth.base, token, name, args);
              assert.equal(r?.isError, false, JSON.stringify(r));
              return r.structuredContent;
            };
            if (!restarted) {
              await rpc("projects.mutate", {
                type: "project.create",
                projectId: "p",
                commandId: "p",
                title: "Sandbox",
                workspaceRoot: dir,
              });
              await rpc("orchestration.launchThread", {
                threadId,
                commandId: "launch",
                projectId: "p",
                title: "First title",
                generateTitle: true,
                runtimeMode: "auto",
                interactionMode: "default",
                modelSelection: { instanceId: "codex", model: "fixture" },
                workspaceStrategy: { type: "root" },
                initialMessage: { messageId: "first", text: prompt, attachments: [] },
              });
              await until(
                () =>
                  db
                    .prepare(
                      "SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=? AND status='completed'",
                    )
                    .get(threadId),
                "finished conversation",
              );
              await until(
                () =>
                  db
                    .prepare(
                      "SELECT 1 FROM orchestration_v2_projection_threads WHERE thread_id=? AND title=?",
                    )
                    .get(threadId, generated),
                "first message title",
              );
              assert.equal(
                (await rpc("orchestration.getThreadProjection", { threadId })).thread.title,
                generated,
              );
              await rpc("orchestration.dispatchCommand", {
                threadId,
                commandId: "browser-rename",
                type: "thread.metadata.update",
                title: "Browser title",
              });
              const listTitles = await tool("t3_thread_list", { projectId: "p" });
              assert.equal(
                listTitles.threads.find((t) => t.threadId === threadId).title,
                "Browser title",
              );
              const rename = {
                threadId,
                action: "rename",
                title: "Manual review",
                clientRequestId: "manual",
              };
              const renamed = await tool("t3_thread_update", rename);
              assert.equal(renamed.title, rename.title);
              assert.deepEqual(await tool("t3_thread_update", rename), renamed);
              const timeline = client.stream("orchestration.subscribeThread", { threadId });
              await until(() => timeline.list.length > 0, "subscribed");
              const request = await tool("t3_thread_update", {
                threadId,
                action: "regenerate_title",
                clientRequestId: "generate",
              });
              assert.equal(request.titleRegeneration.requestId, request.commandId);
              const event = await until(
                () =>
                  timeline.list.find(
                    (x) => x.event?.payload.lastTitleRegeneration?.requestId === request.commandId,
                  )?.event.payload,
                "generated title",
              );
              assert.equal(
                event.lastTitleRegeneration.status,
                "renamed",
                JSON.stringify(event.lastTitleRegeneration),
              );
              assert.equal(event.title, generated);
              const history = (await readFile(env.T3GO_FIXTURE_LOG, "utf8"))
                .trim()
                .split("\n")
                .map(JSON.parse);
              const prompts = history.filter(([name]) => name === "title").map(([, text]) => text);
              assert.ok(prompts.some((text) => text.includes("User message:\n" + prompt)));
              const text = prompts.find((text) => text.includes("Thread contents:\n"));
              assert.ok(
                text.includes("USER:\n" + prompt) &&
                  text.includes("ASSISTANT:\nReview complete.") &&
                  text.includes(rename.title),
              );
            }
            const sidebar = await firstFrame(auth, "orchestration.subscribeShell", {});
            assert.equal(sidebar.snapshot.threads.find((t) => t.id === threadId)?.title, generated);
            assert.equal(
              (await rpc("orchestration.getThreadProjection", { threadId })).thread.title,
              generated,
            );
            assert.equal(
              (await tool("t3_thread_list", { projectId: "p" })).threads.find(
                (t) => t.threadId === threadId,
              ).title,
              generated,
            );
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
for (const path of process.argv.slice(2)) {
  await exercise(resolve(path));
  console.log("Manual rename, generated title and restart passed:", path);
}
