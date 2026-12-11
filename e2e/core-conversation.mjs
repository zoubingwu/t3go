// Exercise one conversation as the client sees it, including continuation after restart.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtemp, mkdir, readFile, rename, rm, writeFile } from "node:fs/promises";
import { existsSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { outsideCall } from "./mcp-transport.mjs";
import { mcpClient, peerProvider } from "./peer-mcp-checks.mjs";
import { connect, until, withServer } from "./server-fixture.mjs";

const threadId = "conversation";
const projectId = "project";
const prompts = ["What does this project do?", "Summarize that in one line."];
const replies = ["This project runs a server.", "It runs a server."];

function streamedReply(frames, nativeId) {
  let item;
  for (const frame of frames) {
    if (
      frame.event?.type === "turn-item.updated" &&
      frame.event.payload.nativeItemRef?.nativeId === nativeId
    ) {
      item = frame.event.payload;
    } else if (
      item && frame.kind === "text-delta" && frame.target === "turn-item" && frame.id === item.id
    ) {
      assert.equal(frame.offset, item.text.length);
      item = { ...item, text: item.text + frame.chunk, streaming: !frame.done };
    }
  }
  return item;
}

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

async function pendingQuestionClient(auth, requestId, question, answers) {
  const reader = await mcpClient(auth, "read-only");
  const owner = await mcpClient(auth, "full-access");
  const tool = async (token, args) => {
    const reply = await outsideCall(auth.base, token, "t3_pending_request", { threadId, ...args });
    assert.equal(reply.isError, false, JSON.stringify(reply.content));
    return reply.structuredContent;
  };
  const list = () => tool(reader, { action: "list" });
  assert.deepEqual(await list(), { requestIds: [requestId] });
  assert.deepEqual(await tool(reader, { action: "read", requestId }), {
    requestId,
    questions: [question],
  });
  const input = { action: "respond", requestId, answers };
  const denied = await outsideCall(auth.base, reader, "t3_pending_request", { threadId, ...input });
  assert.equal(JSON.parse(denied.content[0].text).code, "capability_denied");
  const receipt = await tool(owner, input);
  assert.deepEqual(await list(), { requestIds: [] });
  return receipt;
}

async function askQuestion(call, timeline, emit, itemId) {
  const from = timeline.list.length;
  const question = {
    id: "source",
    header: "Project",
    question: "Which project file should I summarize?",
    options: [{ label: "README.md", description: "Start from the project overview." }],
  };
  await emit({
    id: itemId.includes("dismiss") ? "fixture-dismiss" : "fixture-question",
    method: "item/tool/requestUserInput",
    params: {
      itemId,
      questions: [{ ...question, isOther: true, isSecret: false }],
      isBlocking: true,
      autoResolutionMs: null,
    },
  });
  const pending = await until(
    () =>
      timeline.list
        .slice(from)
        .find(
          (v) =>
            v.event?.type === "runtime-request.updated" &&
            v.event.payload.kind === "user_input" &&
            v.event.payload.status === "pending",
        )?.event.payload,
    "user input request",
  );
  const projection = () => call("orchestration.getThreadProjection", { threadId });
  const state = await projection();
  const card = state.turnItems.find((it) => it.requestId === pending.id);
  assert.deepEqual(card.questions, [question]);
  assert.equal(card.status, "waiting");
  assert.equal(card.type, "user_input_request");
  assert.equal(state.nodes.find((n) => n.id === card.nodeId).kind, "user_input_request");
  assert.equal(pending.responseCapability.type, "live");
  return { question, pending, card };
}

async function answerQuestion(call, timeline, emit, gate, mcpAuth) {
  await rm(gate + "-question-answer", { force: true });
  const { question, pending, card } = await askQuestion(
    call,
    timeline,
    emit,
    mcpAuth ? "choose-source-mcp" : "choose-source",
  );
  const answers = { source: "README.md" };
  const cmd = {
    type: "runtime-request.respond",
    commandId: "answer-question",
    threadId,
    requestId: pending.id,
    answers,
  };
  const receipt = mcpAuth
    ? await pendingQuestionClient(mcpAuth, pending.id, question, answers)
    : await call("orchestration.dispatchCommand", cmd);
  assert.ok(receipt.sequence > 0);
  await until(() => existsSync(gate + "-question-answer"), "answer delivered to model");
  const delivered = JSON.parse(await readFile(gate + "-question-answer", "utf8"));
  assert.deepEqual(delivered.result, { answers: { source: { answers: ["README.md"] } } });
  if (!mcpAuth) assert.deepEqual(await call("orchestration.dispatchCommand", cmd), receipt);
  const after = await call("orchestration.getThreadProjection", { threadId });
  const resolved = after.runtimeRequests.find((r) => r.id === pending.id);
  assert.equal(resolved.status, "resolved");
  assert.deepEqual(resolved.answers, answers);
  const answered = after.turnItems.find((it) => it.id === card.id);
  assert.equal(answered.status, "completed");
  assert.deepEqual(answered.questionAnswer, {
    requestId: pending.id,
    answers,
    attachmentsByQuestionId: {},
    questionTextById: { source: question.question },
  });
}

async function answerAfterRestart(client, call, unanswered, dismissible, gate, nativeThread) {
  const projection = () => call("orchestration.getThreadProjection", { threadId });
  const { pending, question, card } = unanswered;
  const before = await projection();
  assert.equal(
    before.runtimeRequests.find((r) => r.id === pending.id).responseCapability.type,
    "message",
  );
  const timeline = client.stream("orchestration.subscribeThread", { threadId });
  await until(() => timeline.list.length > 0, "resumed thread");
  const dismiss = {
    type: "thread.user-input.dismiss",
    commandId: "dismiss-restored",
    threadId,
    requestId: dismissible.pending.id,
  };
  const dismissed = await call("orchestration.dispatchCommand", dismiss);
  assert.deepEqual(await call("orchestration.dispatchCommand", dismiss), dismissed);
  const repeated = await client.call("orchestration.dispatchCommand", {
    ...dismiss,
    commandId: "dismiss-already-answered",
  });
  assert.equal(repeated._tag, "Failure");
  assert.match(JSON.stringify(repeated), /This question has already been answered/);
  const closed = await projection();
  const request = closed.runtimeRequests.find((r) => r.id === dismiss.requestId);
  assert.equal(request.status, "resolved");
  assert.equal(request.decision, "cancel");
  assert.equal(closed.turnItems.find((it) => it.id === dismissible.card.id).status, "cancelled");
  assert.equal(closed.runs.length, before.runs.length);
  assert.equal(closed.messages.length, before.messages.length);
  const text = question.question + "\nREADME.md";
  await writeFile(gate, "");
  const cmd = {
    type: "runtime-request.respond",
    threadId,
    commandId: "answer-after-restart",
    requestId: pending.id,
    answers: { source: "README.md" },
  };
  const receipt = await call("orchestration.dispatchCommand", cmd);
  assert.deepEqual(await call("orchestration.dispatchCommand", cmd), receipt);
  const mid = "async-answer:" + pending.id;
  await until(
    () =>
      timeline.list.some(
        (v) =>
          v.event?.type === "run.updated" &&
          v.event.payload.userMessageId === mid &&
          v.event.payload.status === "completed",
      ),
    "reply to restored question",
  );
  const state = await projection();
  assert.equal(state.runtimeRequests.find((r) => r.id === pending.id).status, "resolved");
  assert.deepEqual(
    state.turnItems.find((it) => it.id === card.id).questionAnswer.answers,
    cmd.answers,
  );
  const reply = state.messages.find((m) => m.id === mid);
  assert.equal(reply.text, text);
  assert.equal(reply.creationSource, "server");
  assert.equal(state.messages.at(-1).text, "Review complete.");
  assert.equal(state.providerThreads.at(-1).nativeThreadRef.nativeId, nativeThread);
}

async function forceStopAndContinue(client, call, gate, timeline) {
  const send = (id, text) =>
    call("orchestration.dispatchCommand", {
      type: "message.dispatch",
      commandId: id,
      messageId: id,
      threadId,
      text,
      createdBy: "user",
      creationSource: "web",
      attachments: [],
      dispatchMode: { type: "start_immediately" },
    });
  await rm(gate, { force: true });
  const from = timeline.list.length;
  await send("stuck", "Wait here.");
  const started = await until(
    () =>
      timeline.list
        .slice(from)
        .find(
          (v) =>
            v.event?.type === "provider-turn.started" ||
            (v.event?.type === "provider-turn.updated" && v.event.payload.status === "running"),
        ),
    "stuck turn running",
  );
  const projection = () => call("orchestration.getThreadProjection", { threadId });
  const running = await projection();
  const runId = running.runs.find((r) => r.userMessageId === "stuck").id;
  assert.equal(running.providerTurns.at(-1).id, started.event.payload.id);
  const stale = await client.call("orchestration.forceStopThread", { threadId, runId: "stale" });
  assert.equal(stale._tag, "Failure");
  assert.match(JSON.stringify(stale), /superseded/);

  const pid = Number(await readFile(gate + "-stuck-pid", "utf8"));
  process.kill(pid, 0);
  const result = await call("orchestration.forceStopThread", { threadId, runId });
  assert.deepEqual(result, { outcome: "released", sharedWithThreadIds: [] });
  await until(() => {
    try {
      process.kill(pid, 0);
      return false;
    } catch (e) {
      if (e.code !== "ESRCH") throw e;
      return true;
    }
  }, "provider process exited");
  const stopped = await projection();
  assert.equal(stopped.runs.find((r) => r.id === runId).status, "interrupted");
  assert.equal(stopped.providerSessions.at(-1).status, "stopped");
  assert.equal(stopped.nodes.at(-1).status, "interrupted");
  assert.equal(stopped.providerTurns.at(-1).status, "interrupted");
  assert.equal(
    stopped.turnItems.find((t) => t.runId === runId && t.type === "run_interrupt_result").message,
    "Force stopped by user",
  );
  await writeFile(gate, "");
  await send("after-stop", "Continue after stop.");
  await until(
    () =>
      timeline.list.some(
        (v) =>
          v.event?.type === "run.updated" &&
          v.event.payload.userMessageId === "after-stop" &&
          v.event.payload.status === "completed",
      ),
    "new turn after force stop",
  );
  const resumed = await projection();
  assert.equal(resumed.messages.at(-1).text, "Review complete.");
  assert.deepEqual(
    resumed.providerThreads.at(-1).nativeThreadRef,
    running.providerThreads.at(-1).nativeThreadRef,
  );
  await rm(gate, { force: true });
  const sharedFrom = timeline.list.length;
  await send("keep-going", "Continue working.");
  await until(
    () =>
      timeline.list
        .slice(sharedFrom)
        .some(
          (v) => v.event?.type === "provider-turn.updated" && v.event.payload.status === "running",
        ),
    "first conversation active on the shared session",
  );
  const sibling = "parallel-conversation";
  await call("orchestration.launchThread", {
    projectId,
    threadId: sibling,
    commandId: "parallel-start",
    title: "Parallel work",
    runtimeMode: "auto",
    interactionMode: "default",
    modelSelection: { instanceId: "codex", model: "fixture" },
    workspaceStrategy: { type: "root" },
    initialMessage: { messageId: "parallel", text: "Work in parallel.", attachments: [] },
  });
  const siblingStream = client.stream("orchestration.subscribeThread", {
    threadId: sibling,
    requestCompletionMarker: true,
    acceptBoundedSnapshot: true,
  });
  await until(
    () =>
      siblingStream.list.some(
        (v) =>
          (v.event?.type === "provider-turn.updated" && v.event.payload.status === "running") ||
          v.projection?.providerTurns?.some((t) => t.status === "running"),
      ),
    "parallel turn running",
  );
  const shared = await call("orchestration.forceStopThread", { threadId: sibling });
  assert.deepEqual(shared, { outcome: "shared", sharedWithThreadIds: [threadId] });
  assert.equal((await projection()).runs.at(-1).status, "running");
  await writeFile(gate, "");
  await until(
    () =>
      timeline.list.some(
        (v) =>
          v.event?.type === "run.updated" &&
          v.event.payload.userMessageId === "keep-going" &&
          v.event.payload.status === "completed",
      ),
    "other conversation completed",
  );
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
    env.T3GO_FIXTURE_REPORT_PID_TEXT = "Wait here.";
    env.T3GO_FIXTURE_REPORT = "Continue after stop.";
    const gate = env.T3GO_FIXTURE_GATE;
    async function emit(...messages) {
      await writeFile(gate + "-tmp", JSON.stringify(messages));
      await rename(gate + "-tmp", gate + "-notifications");
    }
    let nativeThread, unanswered, dismissible;
    for (const [i, prompt] of [...prompts, null].entries()) {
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
            if (prompt === null) {
              await answerAfterRestart(client, call, unanswered, dismissible, gate, nativeThread);
              return;
            }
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
              acceptDeferredWork: true,
              acceptDeferredTurns: true,
              acceptCompactTurnItems: true,
              acceptCompactIds: true,
              acceptPrunedOffWindowMessages: true,
              acceptDedupedBodies: true,
              acceptTextDeltas: true,
              acceptCompactItemBodies: true,
            });
            await until(
              () => timeline.list.some((v) => v.kind === "synchronized"),
              "thread subscription",
            );
            await answerQuestion(call, timeline, emit, gate, i === 1 ? auth : undefined);
            const id = "answer-" + i;
            const item = { id, type: "agentMessage", phase: "final_answer", text: "" };
            const partial = replies[i].split(" ").slice(0, 2).join(" ");
            const delta = (text) => ({
              method: "item/agentMessage/delta",
              params: { itemId: id, delta: text },
            });
            // Hold completion until the client has received the whole burst.
            await emit(
              { method: "item/started", params: { startedAtMs: Date.now(), item } },
              delta(partial.slice(0, 1)),
              delta(partial.slice(1, 2)),
              delta(partial.slice(2)),
            );
            const live = await until(() => {
              const reply = streamedReply(timeline.list, id);
              return reply?.text === partial && reply;
            }, "all reply chunks while the provider is idle");
            assert.equal(live.streaming, true);
            assert.equal(live.phase, "final_answer");
            assert.equal(live.nativeItemRef.nativeId, id);
            assert.ok(live.providerTurnId);
            await emit(
              delta(" draft"),
              delta(" ending"),
              {
                method: "item/completed",
                params: { completedAtMs: Date.now(), item: { ...item, text: replies[i] } },
              },
            );
            await until(
              () => streamedReply(timeline.list, id)?.streaming === false,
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
            const settled = state.turnItems.find((row) => row.id === live.id);
            assert.equal(settled.text, replies[i]);
            assert.equal(settled.streaming, false);
            assert.equal(state.messages.at(-1).id, live.messageId);
            assert.equal(state.messages.at(-1).nodeId, live.nodeId);
            assert.equal(state.providerThreads.length, 1);
            const ref = state.providerThreads[0].nativeThreadRef.nativeId;
            if (i) assert.equal(ref, nativeThread);
            nativeThread = ref;
            if (i === 1) {
              await reviewFromTerminal(client, call, workspaceRoot);
              await forceStopAndContinue(client, call, gate, timeline);
              await rm(gate, { force: true });
              await call("orchestration.dispatchCommand", {
                type: "message.dispatch",
                commandId: "ask-before-restart",
                messageId: "before-restart",
                threadId,
                text: "Which file?",
                attachments: [],
                createdBy: "user",
                creationSource: "web",
                dispatchMode: { type: "start_immediately" },
              });
              unanswered = await askQuestion(call, timeline, emit, "choose-source-before-restart");
              dismissible = await askQuestion(call, timeline, emit, "dismiss-before-restart");
              const liveDismiss = await client.call("orchestration.dispatchCommand", {
                type: "thread.user-input.dismiss",
                commandId: "dismiss-live",
                threadId,
                requestId: dismissible.pending.id,
              });
              assert.equal(liveDismiss._tag, "Failure");
              assert.match(JSON.stringify(liveDismiss), /This question needs an answer/);
              env.T3GO_FIXTURE_REPORT = unanswered.question.question + "\nREADME.md";
            }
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
      " passed login, project creation, live reply, restart, history, follow-up, terminal, working-tree diff, force stop and answering and dismissing pending questions after restart.",
  );
}
