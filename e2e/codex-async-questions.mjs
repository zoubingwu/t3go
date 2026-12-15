import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { mkdtemp, mkdir, rename, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { connect, until, withServer } from "./server-fixture.mjs";

const threadId = "async-question",
  projectId = "project",
  title = "Which branch?";
const options = ["main", "dev"];
for (const binary of process.argv.slice(2)) {
  await checkQuestion(resolve(binary), true);
  await checkQuestion(resolve(binary), false);
}

async function checkQuestion(binary, answerWhileRunning) {
  const dir = await mkdtemp(join(tmpdir(), "t3-async-question-"));
  try {
    const workspaceRoot = join(dir, "workspace");
    await mkdir(workspaceRoot);
    const env = await peerProvider(dir);
    const answer = title + "\nmain";
    env.T3GO_FIXTURE_REPORT = answer;
    const gate = env.T3GO_FIXTURE_GATE;
    let requestId;
    for (const restart of answerWhileRunning ? [false] : [false, true]) {
      await rm(gate, { force: true });
      await withServer(
        binary,
        dir,
        async (_, _get, auth) => {
          const client = await connect(auth);
          const call = async (method, payload) => {
            const result = await client.call(method, payload);
            assert.equal(result._tag, "Success", JSON.stringify(result));
            return result.value;
          };
          const respond = () =>
            call("orchestration.dispatchCommand", {
              type: "runtime-request.respond",
              commandId: "answer",
              threadId,
              requestId,
              answers: { 0: "main" },
            });
          const projection = () => call("orchestration.getThreadProjection", { threadId });
          try {
            if (restart) {
              const before = await projection();
              assert.equal(
                before.runtimeRequests.find((r) => r.id === requestId)?.status,
                "pending",
              );
              const timeline = client.stream("orchestration.subscribeThread", { threadId });
              await until(() => timeline.list.length, "resumed thread");
              await writeFile(gate, "");
              await respond();
              const messageId = "async-answer:" + requestId;
              await until(
                () =>
                  timeline.list.some(
                    (v) =>
                      v.event?.type === "run.updated" &&
                      v.event.payload.userMessageId === messageId &&
                      v.event.payload.status === "completed",
                  ),
                "Codex responds to the answer",
              );
              const after = await projection();
              assert.equal(
                after.runtimeRequests.find((r) => r.id === requestId)?.status,
                "resolved",
              );
              assert.equal(after.messages.find((m) => m.id === messageId)?.text, answer);
              assert.equal(after.messages.at(-1).text, "Review complete.");
              return;
            }
            await call("projects.mutate", {
              type: "project.create",
              commandId: "create",
              projectId,
              workspaceRoot,
              title: "Example",
            });
            await call("orchestration.launchThread", {
              projectId,
              threadId,
              commandId: "launch",
              title: "Question",
              runtimeMode: "auto",
              interactionMode: "default",
              modelSelection: { instanceId: "codex", model: "fixture" },
              workspaceStrategy: { type: "root" },
              initialMessage: { messageId: "first", text: "Ask a question.", attachments: [] },
            });
            const timeline = client.stream("orchestration.subscribeThread", {
              threadId,
              requestCompletionMarker: true,
              acceptBoundedSnapshot: true,
            });
            await until(
              () => timeline.list.some((v) => v.kind === "synchronized"),
              "thread subscription",
            );
            await writeFile(
              gate + "-tmp",
              JSON.stringify([
                {
                  method: "item/completed",
                  params: {
                    completedAtMs: Date.now(),
                    item: {
                      type: "agentMessage",
                      id: "choose-branch",
                      phase: "final_answer",
                      delivery: "async",
                      text: title,
                      questions: [{ title, options }],
                    },
                  },
                },
              ]),
            );
            await rename(gate + "-tmp", gate + "-notifications");
            const card = await until(
              () =>
                timeline.list.find(
                  (v) =>
                    v.event?.type === "turn-item.updated" &&
                    v.event.payload.nativeItemRef?.nativeId === "choose-branch",
                )?.event.payload,
              "projected question",
            );
            assert.equal(card.type, "user_input_request");
            assert.equal(card.status, "waiting");
            assert.equal(card.responseMode, "message");
            assert.deepEqual(card.questions, [
              {
                id: "0",
                header: "Question",
                question: title,
                options: options.map((label) => ({ label, description: label })),
              },
            ]);
            requestId = card.requestId;
            if (answerWhileRunning) {
              await respond();
              await until(
                () =>
                  readFileSync(env.T3GO_FIXTURE_LOG, "utf8")
                    .trim()
                    .split("\n")
                    .map(JSON.parse)
                    .some(
                      ([method, params]) =>
                        method === "turn/steer" &&
                        params.input.some((item) => item.text === answer),
                    ),
                "Codex receives the answer during the active turn",
              );
            }
            await writeFile(gate, "");
            await until(
              () =>
                timeline.list.some(
                  (v) =>
                    v.event?.type === "run.updated" &&
                    v.event.payload.id === card.runId &&
                    v.event.payload.status === "completed",
                ),
              "original turn completes",
            );
            const after = await projection();
            if (answerWhileRunning) {
              await until(
                () =>
                  timeline.list.some(
                    (v) =>
                      v.event?.type === "run.updated" &&
                      v.event.payload.id === card.runId &&
                      v.event.payload.checkpointId,
                  ),
                "checkpoint after the live answer",
              );
              return;
            }
            const request = after.runtimeRequests.find((r) => r.id === requestId);
            assert.equal(request?.status, "pending");
            assert.deepEqual(request?.responseCapability, { type: "message" });
            assert.equal(request.nativeRequestRef.nativeId, "async:choose-branch");
            assert.ok(!after.messages.some((m) => m.role === "assistant" && m.text === title));
          } finally {
            client.close();
          }
        },
        env,
      );
    }
    console.log(
      binary +
        " accepts a Codex asynchronous answer " +
        (answerWhileRunning ? "during a turn" : "after restart"),
    );
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
