// Delegate a real child from the parent provider and deliver its final message.
import assert from "node:assert/strict";

import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { mkdtemp, realpath, rm, writeFile } from "node:fs/promises";

import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";

async function createTopLevelThreads(call, rpc, db, task) {
  const checkout = (await rpc("orchestration.getThreadProjection", { threadId: "agent" })).thread;
  assert.equal(checkout.branch, "review");
  assert.ok(checkout.worktreePath);
  const args = {
    clientRequestId: "batch",
    threads: [{ title: "API review", prompt: "API: " + task }, { prompt: "CLI: " + task }],
  };
  const { threads } = await call("create_threads", args);
  assert.equal(threads.length, 2);
  assert.notEqual(threads[0].threadId, threads[1].threadId);
  const listed = await call("t3_thread_list", { projectId: "p" });
  for (const [i, entry] of threads.entries()) {
    assert.ok(listed.threads.some((t) => t.threadId === entry.threadId));
    assert.equal(entry.title, args.threads[i].title ?? args.threads[i].prompt);
    assert.equal(entry.createdBy, "agent");
    assert.equal(entry.creationSource, "mcp");
    assert.ok(
      entry.link.includes(encodeURIComponent(entry.threadId)) ||
        entry.link.includes(entry.threadId),
    );
    await until(
      () =>
        db
          .prepare(
            "SELECT 1 FROM orchestration_v2_projection_runs WHERE run_id=? AND status='completed'",
          )
          .get(entry.runId),
      "independent thread reply",
    );
    const state = await rpc("orchestration.getThreadProjection", { threadId: entry.threadId });
    for (const k of ["projectId", "branch", "worktreePath", "modelSelection"])
      assert.deepEqual(state.thread[k], checkout[k]);
    assert.equal(state.thread.lineage.parentThreadId, null);
    assert.deepEqual(
      state.messages.map((m) => m.text),
      [args.threads[i].prompt, "Review complete."],
    );
    assert.equal(state.messages[0].senderThreadId, "agent");
  }
  const retry = await call("create_threads", args);
  assert.deepEqual(
    retry.threads.map((v) => v.runId),
    threads.map((v) => v.runId),
  );
  const parent = await rpc("orchestration.getThreadProjection", { threadId: "agent" });
  const cards = parent.turnItems.filter((t) => t.type === "thread_created");
  assert.deepEqual(
    cards.map((t) => t.targetThreadId),
    threads.map((v) => v.threadId),
  );
  assert.deepEqual(
    cards.map((t) => t.targetRunId),
    threads.map((v) => v.runId),
  );
  const idle = { clientRequestId: "draft", threads: [{}] };
  const {
    threads: [draft],
  } = await call("create_threads", idle);
  assert.equal(draft.status, "idle");
  assert.equal(draft.runId, null);
  assert.equal(draft.title, checkout.title + " thread 1");
  const {
    threads: [started],
  } = await call("create_threads", { ...idle, threads: [{ prompt: task }] });
  assert.equal(started.threadId, draft.threadId);
  assert.ok(started.runId);
  await until(
    () =>
      db
        .prepare(
          "SELECT 1 FROM orchestration_v2_projection_runs WHERE run_id=? AND status='completed'",
        )
        .get(started.runId),
    "first reply in a draft",
  );
  const state = await rpc("orchestration.getThreadProjection", { threadId: draft.threadId });
  assert.deepEqual(
    state.messages.map((m) => m.text),
    [task, "Review complete."],
  );
  const record = {
    type: "thread.created.record", commandId: "record-started-draft",
    parentThreadId: "agent", parentRunId: parent.runs[0].id, parentNodeId: parent.runs[0].rootNodeId,
    targetThreadId: draft.threadId, targetRunId: started.runId,
  };
  const receipt = await rpc("orchestration.dispatchCommand", record);
  assert.deepEqual(await rpc("orchestration.dispatchCommand", record), receipt);
  const updated = await rpc("orchestration.getThreadProjection", { threadId: "agent" });
  const recorded = updated.turnItems.filter((t) => t.type === "thread_created" && t.targetThreadId === draft.threadId);
  assert.deepEqual(recorded.map((t) => t.targetRunId), [null, started.runId]);
  assert.equal(recorded[1].nodeId, record.parentNodeId);
}

async function discoverTools(config, call) {
  const listTools = async (extra = {}) =>
    fetch(config.url, {
      method: "POST",
      headers: {
        ...config.http_headers,
        ...extra,
        accept: "application/json, text/event-stream",
        "content-type": "application/json",
        "mcp-method": "tools/list",
        "mcp-protocol-version": "2026-07-28",
      },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        method: "tools/list",
        params: {
          _meta: {
            "io.modelcontextprotocol/protocolVersion": "2026-07-28",
            "io.modelcontextprotocol/clientCapabilities": {},
          },
        },
      }),
    }).then((r) => r.json());
  const list = await listTools();
  const deferred = { "t3-tool-exposure": "deferred" };
  const visible = async () => (await listTools(deferred)).result.tools;
  const initial = await visible();
  assert.deepEqual(
    initial.map((t) => t.name),
    [
      "orchestrator_capabilities",
      "delegate_task",
      "task_status",
      "tool_search",
    ],
  );
  assert.ok(!list.result.tools.some((t) => t.name === "tool_search"));
  const legacyHeaders = {
    ...config.http_headers,
    ...deferred,
    accept: "application/json, text/event-stream",
    "content-type": "application/json",
  };
  const legacyRequest = (method, params) =>
    fetch(config.url, {
      method: "POST",
      headers: legacyHeaders,
      body: JSON.stringify({ jsonrpc: "2.0", id: 2, method, params }),
    });
  const init = await legacyRequest("initialize", {
    protocolVersion: "2025-06-18",
    capabilities: {},
    clientInfo: { name: "fixture", version: "1" },
  });
  legacyHeaders["mcp-session-id"] = init.headers.get("mcp-session-id");
  legacyHeaders["mcp-protocol-version"] = "2025-06-18";
  const loaded = await legacyRequest("tools/call", {
    name: "tool_search",
    arguments: { query: "create_threads" },
  });
  const frames = (await loaded.text())
    .split("\n")
    .filter((line) => line.startsWith("data: "))
    .map((line) => JSON.parse(line.slice(6)));
  assert.equal(frames[0].method, "notifications/tools/list_changed");
  assert.equal(
    frames.at(-1).result.structuredContent.tools[0].name,
    "create_threads",
  );
  assert.ok((await visible()).some((t) => t.name === "create_threads"));
  const found = await call("tool_search", { query: "T3_PROJECT_READ" });
  assert.deepEqual(found.tools[0], {
    name: "t3_project_read",
    description: list.result.tools.find((t) => t.name === "t3_project_read")
      .description,
  });
  const exposed = await visible();
  assert.deepEqual(
    exposed.map((t) => t.name),
    [
      "orchestrator_capabilities",
      "delegate_task",
      "task_status",
      "create_threads",
      "t3_project_read",
      "tool_search",
    ],
  );
  const worktrees = await call("tool_search", { query: "worktree" });
  assert.deepEqual(
    worktrees.tools.map((t) => t.name),
    [
      "t3_worktree_handoff",
      "t3_worktree_status",
      "t3_worktree_list",
      "delegate_task",
      "create_threads",
    ],
  );
  assert.deepEqual(
    await call("tool_search", { query: "nonexistent_fixture_993" }),
    { tools: [] },
  );
  assert.equal((await call("t3_project_read", { projectId: "p" })).id, "p");
  return list.result.tools;
}

async function exercise(binary) {
  const dir = await realpath(await mkdtemp(join(tmpdir(), "t3-mcp-delegate-")));
  const env = await peerProvider(dir);
  const task = "Review the current project";
  env.T3GO_FIXTURE_NEXT_TEXT = env.T3GO_FIXTURE_REPORT = task;
  env.T3GO_FIXTURE_NEXT_GATE = join(dir, "child-gate");
  try {
    const git = (...args) => execFileSync("git", ["-C", dir, ...args], { encoding: "utf8" }).trim();
    git("init", "-q", "-b", "main");
    git("-c", "user.name=T3", "-c", "user.email=t3@example.test", "commit", "-q", "--allow-empty", "-m", "Initial checkout");
    const base = git("rev-parse", "HEAD");
    const reviewCheckout = join(dir, "review-checkout");
    git("worktree", "add", "-q", "-b", "review", reviewCheckout, base);
    await withServer(
      binary,
      dir,
      async (db, _, auth) => {
        const c = await connect(auth);
        const rpc = async (tag, args) => {
          const r = await c.call(tag, args);
          assert.equal(r._tag, "Success", JSON.stringify(r));
          return r.value;
        };
        try {
          await rpc("projects.mutate", {
            type: "project.create",
            projectId: "p",
            commandId: "p",
            title: "Review",
            workspaceRoot: dir,
          });
          await rpc("orchestration.launchThread", {
            threadId: "agent",
            commandId: "launch",
            projectId: "p",
            title: "Review",
            modelSelection: { instanceId: "codex", model: "fixture" },
            runtimeMode: "full-access",
            interactionMode: "default",
            workspaceStrategy: { type: "existing_worktree", worktreePath: reviewCheckout, branch: "review" },
            initialMessage: {
              messageId: "first",
              text: "Coordinate a review",
              attachments: [],
            },
          });
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE status='running'",
                )
                .get(),
            "live agent",
          );
          const config = readFileSync(env.T3GO_FIXTURE_LOG, "utf8")
            .trim()
            .split("\n")
            .map(JSON.parse)
            .find(([m]) => m === "thread/start")[1].config[
            "mcp_servers.t3-code"
          ];
          const token = config.http_headers.Authorization.slice(7);
          const call = async (name, args = {}) => {
            const reply = await outsideCall(auth.base, token, name, args);
            assert.equal(reply.isError, false, JSON.stringify(reply.content));
            return reply.structuredContent;
          };
          const listed = await discoverTools(config, call);
          const names = ["orchestrator_capabilities", "delegate_task", "task_status", "task_cancel", "create_threads"];
          assert.deepEqual(listed.filter(t => names.includes(t.name)).map(t => t.name), names);
          const caps = await call("orchestrator_capabilities", { search: "fixture" });
          assert.equal(caps.parentThreadId, "agent");
          assert.equal(caps.inheritedModel, "fixture");
          assert.equal(caps.providers.find(p => p.providerInstanceId === "codex").canRunChildTask, true);
          const args = { task, title: "Project review", clientRequestId: "review" };
          const started = await call("delegate_task", args);
          const { taskId, childThreadId, childRunId } = started;
          assert.ok(taskId && childThreadId && childRunId);
          assert.equal(started.workState, "working");
          assert.equal(started.model, "fixture");
          assert.equal((await call("delegate_task", args)).taskId, taskId);
          assert.equal(db.prepare("SELECT count(*) AS n FROM orchestration_v2_projection_runs WHERE thread_id=?").get(childThreadId).n, 1);
          const events = db.prepare("SELECT event_type FROM orchestration_events WHERE command_id LIKE '%:delegate-task:review' ORDER BY sequence").all().map(e => e.event_type);
          assert.deepEqual(events.slice(0, 4), ["thread.created", "node.updated", "subagent.updated", "turn-item.updated"]);
          assert.equal(events.at(-1), "context-transfer.created");
          await writeFile(env.T3GO_FIXTURE_NEXT_GATE, "done");
          await until(() => db.prepare("SELECT 1 FROM orchestration_v2_projection_subagents WHERE subagent_id=? AND completion_delivery_state='delivered'").get(taskId), "child report delivered to parent");
          const messages = db.prepare(`SELECT m.payload_json FROM orchestration_v2_projection_messages m, json_each(m.payload_json,'$.delegatedCompletion.taskIds') t WHERE m.thread_id='agent' AND t.value=?`).all(taskId);
          assert.equal(messages.length, 1);
          assert.ok(JSON.parse(messages[0].payload_json).text.includes("Review complete."));
          const completed = await call("task_status", { taskId });
          assert.equal(completed.workState, "result_available");
          assert.equal(completed.latestTerminalRunId, childRunId);
          assert.equal(completed.latestTerminalStatus, "completed");
          assert.equal(completed.summary, "Review complete.");
          assert.ok(completed.resultContextTransferId);
          assert.deepEqual(await call("task_cancel", { taskId }), { taskId, status: "completed" });
          const waited = await call("delegate_task", { ...args, mode: "wait", clientRequestId: "wait" });
          assert.equal(waited.waitTimedOut, false);
          assert.equal(waited.summary, "Review complete.");

          const isolated = await call("delegate_task", {
            ...args, isolation: "worktree", mode: "wait", clientRequestId: "isolated",
          });
          assert.equal(isolated.summary, "Review complete.");
          const checkout = db.prepare("SELECT json_extract(payload_json,'$.worktreePath') AS path FROM orchestration_v2_projection_threads WHERE thread_id=?").get(isolated.childThreadId).path;
          assert.ok(checkout && checkout !== dir);
          assert.equal(git("-C", checkout, "rev-parse", "HEAD"), base);

          const parent = JSON.parse(db.prepare("SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id='agent' AND ordinal=1").get().payload_json);
          const command = {
            type: "delegated_task.request", commandId: "browser-review", parentThreadId: "agent",
            parentRunId: parent.id, parentNodeId: parent.rootNodeId, task, title: "Browser review",
            createdBy: "user", creationSource: "web", modelSelection: { instanceId: "codex", model: "fixture" },
            runtimeMode: "full-access", interactionMode: "default",
          };
          const receipt = await rpc("orchestration.dispatchCommand", command);
          assert.ok(receipt.sequence > 0);
          assert.deepEqual(await rpc("orchestration.dispatchCommand", command), receipt);
          await until(() => db.prepare("SELECT 1 FROM orchestration_v2_projection_subagents WHERE subagent_id='node:delegated-task:browser-review' AND status='completed'").get(), "browser-launched child completed");
          await createTopLevelThreads(call, rpc, db, task);
          const slow = await call("delegate_task", { task: "Check the build", clientRequestId: "stop" });
          await until(() => db.prepare("SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND status='running'").get(slow.childThreadId), "running child");
          assert.deepEqual(await call("task_cancel", { taskId: slow.taskId }), { taskId: slow.taskId, status: "cancel_requested" });
          await until(() => readFileSync(env.T3GO_FIXTURE_LOG, "utf8").split("\n").some(line => line && JSON.parse(line)[0] === "turn/interrupt"), "child interrupted");
          await writeFile(env.T3GO_FIXTURE_GATE, "done");
          await until(() => db.prepare("SELECT 1 FROM orchestration_v2_projection_runs WHERE run_id=? AND status='interrupted'").get(slow.childRunId), "cancelled child stopped");
          await until(() => readFileSync(env.T3GO_FIXTURE_LOG, "utf8").trim().split("\n").map(JSON.parse).some(([method, p]) => ["turn/steer", "turn/start"].includes(method) && p.input?.some(item => item.text?.includes("Review complete."))), "parent provider received child report");
          console.log("Delegation and independent batch conversations passed:", binary);
        } finally {
          c.close();
        }
      },
      env,
    );
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
for (const binary of process.argv.slice(2)) await exercise(resolve(binary));
