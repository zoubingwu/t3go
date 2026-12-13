import { linkToolNames } from "./github-mcp-link-tools.mjs";
import {
  linkRequestChecks,
  pairFromCard,
} from "./peer-link-request-checks.mjs";
import { readFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { mkdir, writeFile, readFile } from "node:fs/promises";
import { join, dirname } from "node:path";
import assert from "node:assert/strict";
import { createHash, randomBytes } from "node:crypto";
import { createServer } from "node:http";
import { once } from "node:events";
import { outsideCall } from "./mcp-transport.mjs";
import { firstFrame, until } from "./server-fixture.mjs";

export async function peerProvider(dir) {
  const bin = join(dir, "bin");
  await mkdir(bin);
  const script = await readFile(
    new URL("./fixtures/codex-attachments.mjs", import.meta.url),
    "utf8",
  );
  await writeFile(join(bin, "codex"), "#!" + process.execPath + "\n" + script, {
    mode: 0o755,
  });
  return {
    PATH: bin + ":" + process.env.PATH,
    T3GO_FIXTURE_LOG: join(dir, "provider.log"),
    T3GO_FIXTURE_GATE: join(dir, "provider-gate"),
    T3GO_FIXTURE_PARAMS: "1",
  };
}
export async function mcpClient(auth, access) {
  const redirect = "http://127.0.0.1/example",
    resource = auth.base + "/mcp";
  async function post(path, payload, cookie = false) {
    const response = await fetch(auth.base + path, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        ...(cookie && { cookie: auth.cookie }),
      },
      body: JSON.stringify(payload),
    });
    assert(response.ok, path);
    return response.json();
  }
  const registration = await post("/oauth/mcp/register", {
    client_name: "Forwarding test",
    redirect_uris: [redirect],
  });
  const { credential } = await post(
    "/api/auth/pairing-token",
    { access },
    true,
  );
  const verifier = randomBytes(32).toString("base64url"),
    challenge = createHash("sha256").update(verifier).digest("base64url");
  const { redirectTo } = await post("/oauth/mcp/decision", {
    authorization: {
      client_id: registration.client_id,
      response_type: "code",
      redirect_uri: redirect,
      resource,
      code_challenge: challenge,
      code_challenge_method: "S256",
    },
    decision: { _tag: "pairing-code", code: credential, access },
  });
  const token = await fetch(auth.base + "/oauth/mcp/token", {
    method: "POST",
    body: new URLSearchParams({
      client_id: registration.client_id,
      grant_type: "authorization_code",
      resource,
      redirect_uri: redirect,
      code_verifier: verifier,
      code: new URL(redirectTo).searchParams.get("code"),
    }),
  });
  assert.equal(token.status, 200);
  return (await token.json()).access_token;
}

async function checkLaunchNotices(auth, db, bearer, caller, peer, gate, observations) {
  const pending = [];
  for (const environmentId of [undefined, peer]) {
    const where = environmentId ?? "here";
    const launch = () => outsideCall(auth.base, bearer, "t3_thread_launch", {
      environmentId, projectId: "target", title: "Completion probe",
      modelSelection: { instanceId: "codex", model: "fixture" },
      clientRequestId: "notice-" + where, notifyOnCompletion: true,
      message: "launch completion probe",
    });
    const reply = await launch();
    assert.equal(reply.isError, false, reply.content[0].text);
    const { threadId, runId, link } = reply.structuredContent;
    assert(runId);
    assert.equal((await launch()).structuredContent?.runId, runId);
    const key = where + ":" + threadId + ":" + runId;
    const notice = () => db.prepare(
      "SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND message_id=?",
    ).get(caller, "message:launch-notice:" + key);
    assert.equal(notice(), undefined);
    pending.push({ environmentId, threadId, link, key, notice });
  }
  await writeFile(gate, "");
  for (const { environmentId, threadId, link, key, notice } of pending) {
    const scope = environmentId ? "linked" : "local";
    const msg = JSON.parse((await until(notice, scope + " completion notice")).payload_json);
    const suffix = environmentId ? " environmentId " + environmentId : "";
    assert.equal(msg.text, "The thread you launched, " + (link ?? threadId) +
      ", ended: completed. Read it with t3_thread_read threadId " + threadId + suffix + ".");
    assert.equal(msg.createdBy, "agent");
    assert.equal(msg.creationSource, "server");
    assert.equal(db.prepare(
      "SELECT count(*) AS n FROM orchestration_command_receipts WHERE command_id=? AND status='accepted'",
    ).get("server:launch-notice:" + key).n, 1);
    assert.deepEqual(msg.notification, {
      source: { kind: "system" }, outcome: "completed", summary: "Launched thread completed",
    });
    observations[scope + " launch notice after retry"] = msg.notification;
  }
}

export async function peerMcpChecks(
  auth,
  peer,
  db,
  remoteDB,
  id,
  peerToken,
  noticeGate,
  observations,
) {
  const account = await mcpClient(auth, "full-access");
  const reader = await mcpClient(auth, "read-only");
  const history = [],
    original = db
      .prepare(
        "SELECT urls_json FROM peer_environment_links WHERE environment_id=?",
      )
      .get(id).urls_json;
  let mode = "";
  const proxy = createServer(async (req, res) => {
    try {
      const chunks = [];
      for await (const c of req) chunks.push(c);
      const payload = chunks.length ? Buffer.concat(chunks) : undefined;
      const msg = payload ? JSON.parse(payload) : {};
      if (req.url === "/mcp") {
        history.push({
          method: msg.method,
          name: msg.params?.name,
          args: msg.params?.arguments,
          mode: req.headers["t3-mode-limit"],
          session: req.headers["mcp-session-id"],
        });
        if (msg.method === "tools/call" && mode === "restart") {
          mode = "";
          res.writeHead(404);
          res.end();
          return;
        }
        if (
          msg.method === "tools/call" &&
          mode === "old reader" &&
          "beforePosition" in msg.params.arguments
        ) {
          res.setHeader("content-type", "application/json");
          res.end(
            JSON.stringify({
              jsonrpc: "2.0",
              id: 1,
              error: {
                code: -32602,
                message:
                  "Invalid parameters for tool 't3_thread_read': Unknown argument \"beforePosition\". Accepted arguments: threadId.",
              },
            }),
          );
          return;
        }
        if (msg.method === "tools/call" && mode === "bad result") {
          res.end(
            JSON.stringify({
              result: {
                content: [{ type: "text", text: '{"unrelated":true}' }],
              },
            }),
          );
          return;
        }
      }
      const headers = { ...req.headers };
      delete headers.host;
      delete headers.connection;
      delete headers["content-length"];
      const reply = await fetch(peer.base + req.url, {
        method: req.method,
        headers,
        body: payload,
      });
      const outgoing = Object.fromEntries(reply.headers);
      delete outgoing["transfer-encoding"];
      delete outgoing["content-encoding"];
      delete outgoing["content-length"];
      res.writeHead(reply.status, outgoing);
      res.end(Buffer.from(await reply.arrayBuffer()));
    } catch {
      res.writeHead(502);
      res.end();
    }
  }).listen(0, "127.0.0.1");
  await once(proxy, "listening");
  const setUrls = db.prepare(
    "UPDATE peer_environment_links SET urls_json=? WHERE environment_id=?",
  );
  setUrls.run(JSON.stringify(["http://127.0.0.1:" + proxy.address().port]), id);
  try {
    const call = async (
      label,
      name,
      args = {},
      token = account,
      headers = {},
    ) => {
      const reply = await outsideCall(
        auth.base,
        token,
        name,
        { environmentId: id, ...args },
        headers,
      );
      assert(reply, label);
      const value = reply.content[0].text;
      const parsed =
        [...linkToolNames, "list_thread_pull_requests", "pull_request_create", "pull_request_review", "pull_request_respond", "pull_request_update", "pull_request_read", "pull_request_merge", "pull_request_list"].includes(name) && reply.isError
          ? value
          : JSON.parse(value);
      if (!reply.isError)
        assert.deepEqual(reply.structuredContent, parsed, label);
      observations[label] = JSON.parse(
        JSON.stringify({ error: reply.isError, value: parsed }).replaceAll(
          id,
          "<peer>",
        ),
      );
      return reply;
    };
    assert.equal(
      (await call("forward project list", "t3_project_list", {}, reader))
        .isError,
      false,
    );
    assert.deepEqual(
      history.map((v) => v.method),
      ["initialize", "notifications/initialized", "tools/call"],
    );
    assert.equal(history.at(-1).mode, "approval-required/default");
    assert.deepEqual(history.at(-1).args, {});
    const initial = history.at(-1).session;
    assert.equal(
      (
        await call(
          "forward read-only client write",
          "t3_thread_send",
          { threadId: "absent", message: "x" },
          reader,
        )
      ).isError,
      true,
    );
    assert.equal(history.length, 3);
    assert.equal(
      (
        await call("forward missing project", "t3_project_read", {
          projectId: "absent",
        })
      ).isError,
      true,
    );
    assert.equal(history.at(-1).session, initial);
    assert.equal(
      db
        .prepare(
          "SELECT last_error FROM peer_environment_links WHERE environment_id=?",
        )
        .get(id).last_error,
      null,
    );
    await call(
      "forward queue list",
      "t3_queue",
      { action: "list", threadId: "peer-thread" },
      account,
      { "T3-Mode-Limit": "auto/plan" },
    );
    assert.equal(history.at(-1).mode, "auto/plan");
    await call("forward missing environment", "t3_queue", {
      action: "list",
      environmentId: "other",
    });
    await call("forward unknown thread", "t3_thread_read", {
      threadId: "absent",
    });
    assert.equal(history.at(-1).args.beforePosition, Number.MAX_SAFE_INTEGER);
    await call("forward missing merge context", "pull_request_merge", {
      expectedHeadSha: "abc1234",
    });
    const createArgs = { title: "  title ", body: " body ", draft: true };
    await call("forward PR create", "pull_request_create", createArgs);
    assert.deepEqual(history.at(-1).args, { title: "title", body: " body ", draft: true });
    const updateArgs = { number: 5, title: "  title  ", body: " body  ", addLabels: [" label "] };
    await call("forward PR update", "pull_request_update", updateArgs);
    assert.deepEqual(history.at(-1).args, { number: 5, title: "title", body: " body  ", addLabels: ["label"] });
    await call("forward PR reply", "pull_request_respond", { body: "  reply ", resolved: true, reviewThreadId: " thread " });
    assert.deepEqual(history.at(-1).args, { body: "reply", resolved: true, reviewThreadId: "thread" });
    await call("forward PR review", "pull_request_review", {
      verdict: "comment",
      body: " text ",
      comments: [{ path: " a ", line: 2, body: " line ", side: null, extra: true }],
    });
    assert.deepEqual(history.at(-1).args, {
      verdict: "comment",
      body: " text ",
      comments: [{ path: "a", line: 2, body: "line" }],
    });
    const url = "https://github.com/Org/Repo/pull/8001";
    const linkCases = [
      ["link_pull_request", { url }],
      ["link_pull_requests", { urls: [" " + url + " ", "garbage"] }],
      ["unlink_pull_requests", { states: ["closed"] }],
      ["unlink_pull_request", { url }],
    ];
    const beforeDenied = history.length;
    await call("refuse read-only project clone", "t3_project_clone", { destinationPath: "." }, reader);
    await call("refuse limited project clone", "t3_project_clone", { destinationPath: "." }, account, { "T3-Mode-Limit": "auto/default" });
    await call("refuse read-only PR create", "pull_request_create", createArgs, reader);
    await call("refuse read-only PR update", "pull_request_update", updateArgs, reader);
    await call("refuse read-only PR reply", "pull_request_respond", { body: "reply" }, reader);
    await call("refuse read-only PR review", "pull_request_review", { verdict: "approve" }, reader);
    for (const [name, args] of linkCases) {
      const reply = await call("read-only " + name, name, args, reader);
      assert.equal(reply.isError, true);
    }
    assert.equal(history.length, beforeDenied);
    const cloneError = await call("forward project clone", "t3_project_clone", { destinationPath: " . " });
    assert.equal(cloneError.isError, true);
    assert.deepEqual(history.at(-1).args, { destinationPath: "." });
    await call("forward PR read from read-only client", "pull_request_read", { number: 5, include: ["body"] }, reader);
    assert.equal(history.at(-1).name, "pull_request_read");
    await call("forward linked PR page", "list_thread_pull_requests", {threadId:"missing",cursor:" same "}, reader);
    assert.deepEqual(history.at(-1).args,{threadId:"missing",cursor:" same "});
    await call("forward PR list from read-only client", "pull_request_list", { limit: 2 }, reader);
    assert.equal(history.at(-1).name, "pull_request_list");
    mode = "restart";
    await call("forward after lost transport session", "t3_project_list");
    assert.notEqual(history.at(-1).session, initial);
    assert.deepEqual(
      history.slice(-4).map((v) => v.method),
      ["tools/call", "initialize", "notifications/initialized", "tools/call"],
    );
    mode = "old reader";
    await call("forward legacy read fallback", "t3_thread_read", {
      threadId: "absent",
    });
    assert.equal(history.at(-2).args.beforePosition, Number.MAX_SAFE_INTEGER);
    assert.equal(history.at(-1).args.beforePosition, undefined);
    mode = "bad result";
    await call("forward invalid success shape", "t3_queue", { action: "list" });
    assert(
      db
        .prepare(
          "SELECT last_error FROM peer_environment_links WHERE environment_id=?",
        )
        .get(id).last_error,
    );
    mode = "";
    await call("forward send key", "t3_thread_send", {
      threadId: "absent",
      message: "hello",
      clientRequestId: " abc ",
    });
    const sid = JSON.parse(Buffer.from(account.split(".")[0], "base64url")).sid;
    assert.equal(
      history.at(-1).args.clientRequestId,
      "fwd:" +
        createHash("sha256")
          .update("client:" + sid + "\nabc")
          .digest("hex"),
    );
    for (const [tool, input] of [
      ["t3_thread_list", { allProjects: true }],
      ["t3_thread_search", { query: "peer" }],
      ["t3_thread_read", { threadId: "peer-thread" }],
      ["list_thread_pull_requests", { threadId: "peer-thread" }],
    ]) {
      const local = await outsideCall(peer.base, peerToken, tool, input);
      const relayed = await outsideCall(auth.base, account, tool, {
        environmentId: id,
        ...input,
      });
      assert.equal(
        relayed.isError,
        false,
        tool + " " + relayed.content[0].text,
      );
      assert.deepEqual(relayed.content, local.content);
      assert.deepEqual(relayed.structuredContent, local.structuredContent);
      observations["direct and relayed " + tool] = true;
    }
    for (const [name, args] of linkCases) {
      const result = await call("relayed " + name, name, { threadId: "peer-thread", ...args });
      assert.equal(result.isError, false, result.content[0].text);
      if (name === "link_pull_requests") assert.equal(history.at(-1).args.urls[0], url);
    }
    const tid = "forward-target",
      sourceId = "forward-source";
    for (const [label, mode] of [["runtime", "approval-required/default"], ["interaction", "full-access/plan"]]) {
      const reply = await call("linked PR " + label + " ceiling", "link_pull_request",
        { threadId: "peer-thread", url }, account, { "T3-Mode-Limit": mode });
      assert.equal(reply.isError, true, reply.content[0].text);
    }
    const root = join(
      dirname(dirname(remoteDB.prepare("PRAGMA database_list").get().file)),
      "test-project",
    );
    await mkdir(root);
    const sourceRepo = join(root, "clone-source.git");
    const checkout = join(root, "clone-destination");
    execFileSync("git", ["init", "--bare", "-q", sourceRepo]);
    const cloned = await outsideCall(auth.base, account, "t3_project_clone", {
      environmentId: id, remoteUrl: sourceRepo, destinationPath: checkout,
    });
    assert.equal(cloned.isError, false, cloned.content[0].text);
    assert.equal(cloned.structuredContent.remoteUrl, sourceRepo);
    assert.equal(execFileSync("git", ["-C", checkout, "config", "remote.origin.url"], { encoding: "utf8" }).trim(), sourceRepo);
    assert.equal(history.at(-1).name, "t3_project_clone");
    observations["relayed project clone created checkout"] = true;
    const projectCall = (op, args) =>
      outsideCall(auth.base, account, "t3_project_" + op, { environmentId: id, ...args });
    const created = await projectCall("create", { title: "Relayed", workspaceRoot: checkout });
    assert.equal(created.isError, false, created.content[0].text);
    const projectId = created.structuredContent.id;
    const exists = (database) => database.prepare(
      "SELECT title FROM projection_projects WHERE project_id=? AND deleted_at IS NULL",
    ).get(projectId)?.title;
    assert.equal(exists(db), undefined);
    assert.equal(exists(remoteDB), "Relayed");
    const changed = await projectCall("update", { projectId, title: "Changed", projectIcon: null });
    assert.equal(changed.isError, false, changed.content[0].text);
    assert.equal(history.at(-1).args.projectIcon, null);
    assert.equal(exists(remoteDB), "Changed");
    const deleted = await projectCall("delete", { projectId });
    assert.equal(deleted.isError, false, deleted.content[0].text);
    assert.equal(exists(remoteDB), undefined);
    observations["relayed project mutations"] = true;
    async function launch(which, database, threadId, title) {
      const create = await firstFrame(which, "projects.mutate", {
        type: "project.create",
        commandId: "forward-project",
        projectId: "target",
        title: "Target",
        workspaceRoot: root,
      });
      assert.equal(create._tag, "Success");
      const started = await firstFrame(which, "orchestration.launchThread", {
        commandId: "forward-thread",
        threadId,
        projectId: "target",
        title,
        runtimeMode: "auto",
        interactionMode: "default",
        modelSelection: { instanceId: "codex", model: "fixture" },
        workspaceStrategy: { type: "root" },
        initialMessage: {
          messageId: threadId + "-first",
          text: "test turn",
          attachments: [],
        },
      });
      assert.equal(started._tag, "Success");
      await until(
        () =>
          database
            .prepare(
              "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND status='running'",
            )
            .get(threadId),
        "test provider turn",
      );
    }
    await launch(peer, remoteDB, tid, "Peer queue");
    const project = await outsideCall(auth.base, account, "t3_project_read", {
      environmentId: id,
      projectId: "target",
    });
    assert.equal(project.structuredContent?.workspaceRoot, root);
    observations["forward project workspace"] = true;
    const launchArgs = { environmentId: id, projectId: "target", title: "Linked launch",
      clientRequestId: "retry", modelSelection: {instanceId: "codex", model: "fixture"},
      delegatedFrom: {environmentId: "caller", threadId: "parent", title: "Parent"},
      workflowRun: {environmentId: "caller", runId: "flow-1", workflow: "Build", step: "run"} };
    const linked = await outsideCall(auth.base, account, "t3_thread_launch", launchArgs);
    assert.equal(linked.isError, false, linked.content[0].text);
    const linkedId = linked.structuredContent.threadId;
    const launchedThread = JSON.parse(remoteDB.prepare(
      "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?",
    ).get(linkedId).payload_json);
    assert(launchedThread.linkOrigin.sessionId);
    assert.equal(launchedThread.linkOrigin.access, "full-access");
    assert.deepEqual(launchedThread.delegatedFrom, launchArgs.delegatedFrom);
    assert.deepEqual(launchedThread.workflowRun, launchArgs.workflowRun);
    assert.equal(db.prepare("SELECT 1 FROM orchestration_v2_projection_threads WHERE thread_id=?").get(linkedId), undefined);
    const retry = await outsideCall(auth.base, account, "t3_thread_launch", launchArgs);
    assert.deepEqual(retry.structuredContent, linked.structuredContent);
    observations["relayed launch and durable provenance"] = true;
    const waitArgs = {threadId: linkedId,timeoutMs:1};
    const localWait = await outsideCall(peer.base, peerToken,"t3_thread_wait",waitArgs);
    const linkedWait = await outsideCall(auth.base, reader,"t3_thread_wait",{...waitArgs,environmentId:id});
    assert.equal(linkedWait.isError,false, linkedWait.content[0].text);
    assert.deepEqual(linkedWait.structuredContent,localWait.structuredContent);
    observations["relayed wait on idle thread"] = true;
    const interrupt = (token, args) => outsideCall(auth.base, token, "t3_thread_interrupt", {
      threadId: linkedId, environmentId: id, ...args,
    });
    const deniedInterrupt = await interrupt(reader, {stop:true});
    assert.equal(deniedInterrupt.isError, true);
    observations["relayed interrupt read-only denial"] = deniedInterrupt.content;
    const stopped = await interrupt(account, {stop:true, reason:" preserve spaces ", clientRequestId:"stop replay"});
    assert.deepEqual(stopped.structuredContent, {threadId:linkedId,runId:null,status:"no_active_run"});
    assert.equal(history.at(-1).args.reason, " preserve spaces ");
    const forwardedKey = history.at(-1).args.clientRequestId;
    assert.match(forwardedKey, /^fwd:[a-f0-9]{64}$/);
    const repeated = await interrupt(account, {stop:true,clientRequestId:"stop replay"});
    assert.deepEqual(repeated.structuredContent, stopped.structuredContent);
    assert.equal(history.at(-1).args.clientRequestId, forwardedKey);
    observations["relayed idle stop and replay"] = true;
    const refArgs = {threadId: linkedId, refKind: "local", limit: 1};
    const directRefs = await outsideCall(peer.base, peerToken, "t3_worktree_list", refArgs);
    const relayedRefs = await outsideCall(auth.base, reader, "t3_worktree_list", {...refArgs, environmentId:id});
    assert.equal(relayedRefs.isError, false, relayedRefs.content[0].text);
    assert.deepEqual(relayedRefs.content, directRefs.content);
    observations["relayed workspace refs"] = true;
    const peerPrefs = async (name, args, token=account) =>
      outsideCall(auth.base, token, name, {...args,environmentId:id});
    const schedule = {
      projectId: "target",
      prompt: "Remote schedule",
      clientRequestId: "peer task",
      schedule: { type: "interval", everyMs: 3600000 },
      enabled: false,
    };
    const noModel = await peerPrefs("schedule_task", schedule);
    assert.equal(noModel.isError, true);
    observations["relayed schedule requires project default model"] =
      noModel.content;
    const configured = await projectCall("update", {
      projectId: "target",
      defaultModelSelection: { instanceId: "codex", model: "fixture" },
    });
    assert.equal(configured.isError, false, configured.content[0].text);
    const scheduled = await peerPrefs("schedule_task", schedule);
    assert.equal(scheduled.isError, false, scheduled.content[0].text);
    const taskId = scheduled.structuredContent.scheduledTaskId;
    assert.deepEqual(
      (await peerPrefs("schedule_task", schedule)).structuredContent,
      scheduled.structuredContent,
    );
    assert.equal(
      db.prepare("SELECT 1 FROM scheduled_tasks WHERE task_id=?").get(taskId),
      undefined,
    );
    const visible = await peerPrefs(
      "list_scheduled_tasks",
      { scheduledTaskId: taskId },
      reader,
    );
    assert.deepEqual(visible.structuredContent.tasks, [
      scheduled.structuredContent,
    ]);
    assert.equal(
      (
        await peerPrefs(
          "delete_scheduled_task",
          { scheduledTaskId: taskId },
          reader,
        )
      ).isError,
      true,
    );
    const editedTask = await peerPrefs("schedule_task", {
      scheduledTaskId: taskId,
      title: "Edited remotely",
    });
    assert.equal(editedTask.structuredContent.title, "Edited remotely");
    const firedTask = await peerPrefs("run_scheduled_task_now", { taskId });
    assert.equal(firedTask.isError, false, firedTask.content[0].text);
    assert.equal(
      firedTask.structuredContent.lastRunStatus,
      "succeeded",
      JSON.stringify(firedTask.structuredContent),
    );
    assert.equal(
      firedTask.structuredContent.link,
      "<t3-thread://v2/" + id + "/" + firedTask.structuredContent.threadId + ">",
    );
    const deletedTask = await peerPrefs("delete_scheduled_task", {
      scheduledTaskId: taskId,
    });
    assert.deepEqual(deletedTask.structuredContent, {
      scheduledTaskId: taskId,
      deleted: true,
    });
    assert.equal(
      remoteDB.prepare("SELECT 1 FROM scheduled_tasks WHERE task_id=?").get(taskId),
      undefined,
    );
    observations["relayed schedule create, retry, list, edit, run and delete"] =
      true;
    const envRead = await peerPrefs("t3_environment_read", {}, reader);
    assert.equal(envRead.structuredContent.environmentId,id);
    assert.equal(envRead.structuredContent.label,"Peer");
    const envWrite = await peerPrefs("t3_environment_preferences_update", {defaultThreadEnvMode:"worktree"});
    assert.equal(envWrite.isError,false,envWrite.content[0].text);
    assert.equal(envWrite.structuredContent.defaultThreadEnvMode,"worktree");
    const cleared = await peerPrefs("t3_environment_preferences_update", {defaultThreadEnvMode:null});
    assert.equal(cleared.isError,false,cleared.content[0].text);
    assert.equal(cleared.structuredContent.defaultThreadEnvMode,undefined);
    assert.equal((await peerPrefs("t3_environment_preferences_update",{},reader)).isError,true);
    observations["linked environment read and preference patch"] = true;

    const queued = async (client, key) =>
      outsideCall(auth.base, client, "t3_thread_send", {
        environmentId: id,
        threadId: tid,
        message: "forwarded message",
        mode: "queue",
        clientRequestId: key,
      });
    const sent = await queued(account, "same");
    assert.equal(sent.isError, false, sent.content[0].text);
    assert.equal(sent.structuredContent.delivery, "queued");
    const replay = await queued(account, "same");
    assert.deepEqual(replay.content, sent.content);
    const another = await mcpClient(auth, "full-access");
    const second = await queued(another, "same");
    assert.equal(second.isError, false, second.content[0].text);
    assert.notEqual(
      second.structuredContent.messageId,
      sent.structuredContent.messageId,
    );
    assert.equal(
      remoteDB
        .prepare(
          "SELECT COUNT(*) AS n FROM orchestration_v2_projection_runs WHERE thread_id=? AND status='queued'",
        )
        .get(tid).n,
      2,
    );
    assert.equal(
      db
        .prepare(
          "SELECT COUNT(*) AS n FROM orchestration_v2_projection_runs WHERE thread_id=?",
        )
        .get(tid).n,
      0,
    );
    observations["remote queue receipts isolated by caller"] = true;
    const edit = await outsideCall(auth.base, account, "t3_queue", {
      action: "edit",
      queuedRunId: sent.structuredContent.runId,
      threadId: tid,
      environmentId: id,
      text: "edited remotely",
    });
    assert.equal(edit.isError, false, edit.content[0].text);
    const detail = await outsideCall(auth.base, account, "t3_queue", {
      action: "read",
      queuedRunId: sent.structuredContent.runId,
      threadId: tid,
      environmentId: id,
    });
    assert.equal(detail.structuredContent.text, "edited remotely");
    observations["remote queue edit and read"] = true;
    const title = "Source / \u4ee3\u7406 🙂";
    await launch(auth, db, sourceId, title);
    const log = join(
      dirname(dirname(db.prepare("PRAGMA database_list").get().file)),
      "provider.log",
    );
    const frames = readFileSync(log, "utf8").trim().split("\n").map(JSON.parse);
    const config = frames.find(([op]) => op === "thread/start")[1].config[
      "mcp_servers.t3-code"
    ];
    const bearer = Object.entries(config.http_headers)
      .find(([k]) => k.toLowerCase() === "authorization")[1]
      .slice(7);
    const scheduleHere = (params) =>
      outsideCall(auth.base, bearer, "schedule_task", params);
    const threadTask = await scheduleHere({
      prompt: "Thread schedule",
      schedule: { type: "interval", everyMs: 60000 },
      enabled: false,
      clientRequestId: "bound",
    });
    assert.equal(threadTask.isError, false, threadTask.content[0].text);
    const boundId = threadTask.structuredContent.scheduledTaskId;
    assert.equal(threadTask.structuredContent.boundThreadId, sourceId);
    const binding = { scheduledTaskId: boundId };
    const freshTask = await scheduleHere({ ...binding, freshSession: true });
    assert.equal(freshTask.structuredContent.freshSession, true);
    const unbindBoth = await scheduleHere({
      ...binding,
      bindToCurrentThread: false,
      freshSession: true,
    });
    assert.equal(unbindBoth.isError, true);
    observations[
      "thread schedule cannot switch destination and request fresh sessions together"
    ] = unbindBoth.content;
    const unbound = await scheduleHere({ ...binding, bindToCurrentThread: false });
    assert.equal(unbound.structuredContent.boundThreadId, null);
    assert.equal(unbound.structuredContent.freshSession, false);
    const rebound = await scheduleHere({ ...binding, bindToCurrentThread: true });
    assert.equal(rebound.structuredContent.boundThreadId, sourceId);
    const clearedTask = await outsideCall(
      auth.base,
      bearer,
      "delete_scheduled_task",
      binding,
    );
    assert.equal(clearedTask.structuredContent.deleted, true);
    observations[
      "live provider scheduled task binding, fresh session and unbinding"
    ] = true;
    await checkWorktreeStatus(auth, db, sourceId, bearer, account, observations);
    const themeRead=await outsideCall(auth.base,bearer,"t3_theme_read",{});
    assert.equal(themeRead.isError,false,themeRead.content[0].text);
    const themeSet=await outsideCall(auth.base,bearer,"t3_theme_set",{appearance:"dark"});
    assert.equal(themeSet.isError,true,themeSet.content[0].text);
    observations["live provider theme access"] = themeSet.content[0].text;
    const implicitRefs = await outsideCall(auth.base, bearer, "t3_worktree_list", {});
    const explicitRefs = await outsideCall(auth.base, account, "t3_worktree_list", { threadId: sourceId });
    assert.equal(implicitRefs.isError, false, implicitRefs.content[0].text);
    assert.deepEqual(implicitRefs.content, explicitRefs.content);
    observations["provider reads refs in its own thread"] = true;
    const threadSent = await queued(bearer, "same");
    assert.equal(threadSent.isError, false, threadSent.content[0].text);
    const source = JSON.parse(
      remoteDB
        .prepare(
          "SELECT payload_json FROM orchestration_v2_projection_messages WHERE message_id=?",
        )
        .get(threadSent.structuredContent.messageId).payload_json,
    ).linkedSender;
    assert.equal(source.threadId, sourceId);
    assert.equal(source.title, title);
    assert.equal(
      source.environmentId,
      (await (await fetch(auth.base + "/.well-known/t3/environment")).json())
        .environmentId,
    );
    assert.equal(history.at(-1).mode, "auto/default");
    observations["forwarding thread identity persisted on peer"] = true;
    for (const [label, token, headers] of [
      ["read-only client", reader, {}],
      ["limited mode", account, { "T3-Mode-Limit": "auto/default" }],
      ["plan mode", account, { "T3-Mode-Limit": "full-access/plan" }],
      ["live auto thread", bearer, {}],
    ]) {
      const refusal = await outsideCall(
        auth.base,
        token,
        "t3_environment_unlink",
        { environmentId: id },
        headers,
      );
      assert.equal(refusal.isError, true, label);
      const error = JSON.parse(refusal.content[0].text);
      assert.equal(error.code, "capability_denied", label);
      observations["forget environment as " + label] = error;
    }
    const missing = await outsideCall(
      auth.base,
      account,
      "t3_environment_unlink",
      { environmentId: " missing " },
    );
    assert.deepEqual(missing.structuredContent, {
      environmentId: "missing",
      removed: false,
      endedThere: false,
    });
    observations["forget absent environment"] = missing.content;
    for (const args of [
      {},
      { environmentId: null },
      { environmentId: " " },
      { extra: 1 },
    ]) {
      const reply = await outsideCall(
        auth.base,
        reader,
        "t3_environment_unlink",
        args,
      );
      assert.equal(reply.isError, true);
      observations["forget environment arguments " + JSON.stringify(args)] =
        reply.content;
    }
    await checkLaunchNotices(auth, db, bearer, sourceId, id, noticeGate, observations);
    await pairFromCard(auth, peer, remoteDB, tid, observations);
    await linkRequestChecks(
      auth,
      db,
      sourceId,
      bearer,
      account,
      id,
      observations,
    );
    return account;
  } finally {
    setUrls.run(original, id);
    proxy.closeAllConnections();
    await new Promise((done) => proxy.close(done));
  }
}

async function checkWorktreeStatus(auth, db, id, bearer, account, observations) {
  const name = "t3_worktree_status";
  const path = (await outsideCall(auth.base, account, "t3_project_read", { projectId: "target" }))
    .structuredContent.workspaceRoot;
  const call = async (label, args = {}, token = bearer) => {
    const result = await outsideCall(auth.base, token, name, args);
    observations["worktree status " + label] = result
      ? { error: result.isError, text: result.content[0].text.replaceAll(path, "<root>") }
      : null;
    return result;
  };
  const version = "2026-07-28";
  const list = async (token) => {
    const response = await fetch(auth.base + "/mcp", {
      method: "POST",
      headers: {
        authorization: "Bearer " + token,
        accept: "application/json, text/event-stream",
        "content-type": "application/json",
        "mcp-method": "tools/list",
        "mcp-protocol-version": version,
      },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        method: "tools/list",
        params: {
          _meta: {
            "io.modelcontextprotocol/protocolVersion": version,
            "io.modelcontextprotocol/clientCapabilities": {},
          },
        },
      }),
    });
    return (await response.json()).result.tools;
  };
  const catalog = await list(bearer);
  const index = catalog.findIndex((t) => t.name === name);
  assert(index >= 0);
  assert.equal(catalog[index + 1].name, "t3_worktree_list");
  assert.equal(
    (await list(account)).some((t) => t.name === name),
    false,
  );
  observations["worktree status discovery"] = catalog[index];
  const initial = await call("root");
  assert.equal(initial.isError, false, initial.content[0].text);
  assert.equal(initial.structuredContent.projectWorkspaceRoot, path);
  assert.equal(initial.structuredContent.attached, false);
  await call("outside", {}, account);
  await call("unknown argument", { environmentId: "there" });
  const settings = await firstFrame(auth, "server.updateSettings", {
    patch: {
      newWorktreesStartFromOrigin: true,
      projectSettingsOverrides: { target: { newWorktreesStartFromOrigin: false } },
    },
  });
  assert.equal(settings._tag, "Success");
  const read = db.prepare(
    "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?",
  );
  const original = JSON.parse(read.get(id).payload_json);
  const update = db.prepare(
    "UPDATE orchestration_v2_projection_threads SET payload_json=json_set(payload_json,'$.worktreePath',?,'$.branch',?) WHERE thread_id=?",
  );
  try {
    update.run(path + "/retired", "retired", id);
    const attached = await call("cleaned but attached");
    assert.equal(attached.structuredContent.attached, true);
    assert.equal(attached.structuredContent.defaultStartFromOrigin, false);
  } finally {
    update.run(original.worktreePath, original.branch, id);
  }
  const project = db.prepare("UPDATE projection_projects SET deleted_at=? WHERE project_id=?");
  try {
    project.run(new Date().toISOString(), original.projectId);
    assert.equal((await call("removed project")).isError, true);
  } finally {
    project.run(null, original.projectId);
  }
  const deleted = db.prepare(
    "UPDATE orchestration_v2_projection_threads SET payload_json=json_set(payload_json,'$.deletedAt',?),deleted_at=? WHERE thread_id=?",
  );
  try {
    const at = new Date().toISOString();
    deleted.run(at, at, id);
    assert.equal((await call("removed thread")).isError, true);
  } finally {
    deleted.run(null, null, id);
  }
}
