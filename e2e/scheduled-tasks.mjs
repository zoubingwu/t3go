import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { tmpdir } from "node:os";
import {
  connect,
  firstFrame,
  normalizeMissingTableStage,
  until,
  withServer,
} from "./server-fixture.mjs";

import { thread } from "./thread-fixture.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
const goVersion = (await readFile(new URL("../VERSION", import.meta.url), "utf8")).trim();
const apiVersion = (await readFile(new URL("../UPSTREAM_VERSION", import.meta.url), "utf8")).trim();
const [official, native] = process.argv.slice(2);
const list = "scheduledTasks.subscribe",
  remove = "scheduledTasks.delete",
  rotate = "scheduledTasks.rotateWebhookToken";
const hook = "task:\u4e8b\u4ef6/!a",
  clock = "2026-01-01T00:00:00.000Z";

function seed(db) {
  const add =
    db.prepare(`INSERT INTO scheduled_tasks (task_id,title,prompt,enabled,schedule_json,
    project_id,workspace_strategy_json,model_selection_json,runtime_mode,interaction_mode,created_by,
    creation_source,created_at,updated_at,last_run_status,run_count,webhook_token,webhook_secret)
    VALUES (?, 'Build','Start job',0,?,'project','{"type":"root"}','{"instanceId":"codex","model":"gpt-5.4"}',
    'full-access','default','user','web',?,?,'never',0,?,?)`);
  add.run(
    hook,
    '{"type":"webhook","signature":null}',
    clock,
    clock,
    "old-token",
    "secret",
  );
  add.run(
    "interval",
    '{"type":"interval","everyMs":3600000}',
    clock,
    clock,
    null,
    null,
  );
  add.run(
    "newest",
    '{"type":"once","runAt":"2033-04-03T12:00:00.000Z"}',
    clock.replace("01-01", "01-02"),
    clock,
    null,
    null,
  );
  db.prepare(
    `INSERT INTO scheduled_task_webhook_deliveries VALUES ('d',?,?,'POST','','{}','',0,0,'accepted',0,'[]',NULL,NULL)`,
  ).run(hook, clock);
  db.prepare(
    `INSERT INTO scheduled_task_webhook_pending VALUES ('d',?,'k',32503680000000,'pending','{}','{}','[]')`,
  ).run(hook);
  db.prepare(
    `INSERT INTO scheduled_task_webhook_replay_keys (task_id,replay_key,delivery_id,expires_at) VALUES (?,'k','d',32503680000000)`,
  ).run(hook);
}

const toggle = "scheduledTasks.setEnabled";

async function checkToggles(db, frame, result) {
  const id = "interval";
  const set = (enabled) => frame(toggle, { id, enabled });
  const prepare = db.prepare(
    "UPDATE scheduled_tasks SET schedule_json=?,enabled=0,next_run_at=NULL,updated_at=? WHERE task_id=?",
  );
  for (const [i, schedule] of [
    { type: "interval", everyMs: 5 },
    { type: "interval", everyMs: 7200000 },
    { type: "once", runAt: "2033-12-31T23:12:13.12345+07:00" },
    { type: "once", runAt: "2020-12-31T13:15Z" },
    { type: "fixed_time", timeOfDay: "9:17", weekdays: [2, 4] },
    { type: "webhook", signature: null },
  ].entries()) {
    prepare.run(JSON.stringify(schedule), clock, id);
    const before = await set(false);
    assert.equal(before.value.task.updatedAt, clock);
    const reply = await set(true);
    if (i === 3) {
      assert.equal(reply._tag, "Failure");
      result["past-once"] = reply;
      continue;
    }
    assert.equal(reply._tag, "Success", JSON.stringify(reply));
    const task = reply.value.task;
    const stored = db
      .prepare(
        "SELECT enabled,next_run_at,updated_at FROM scheduled_tasks WHERE task_id=?",
      )
      .get(id);
    assert.equal(stored.enabled, 1);
    assert.equal(stored.next_run_at, task.nextRunAt);
    assert.equal(stored.updated_at, task.updatedAt);
    assert.deepEqual(await set(true), reply);
    const { updatedAt, nextRunAt, ...stable } = task;
    const next =
      schedule.type === "interval"
        ? Date.parse(nextRunAt) - Date.parse(updatedAt)
        : nextRunAt;
    result["enabled-" + i] = { ...stable, next };
    const off = await set(false);
    assert.equal(off.value.task.enabled, false);
    assert.equal(off.value.task.nextRunAt, null);
  }
  prepare.run('{"type":"interval","everyMs":3600000}', clock, id);
  for (const [i, input] of [
    { id, enabled: null },
    { id },
    { id, enabled: "true" },
    { id: "missing", enabled: true },
    {},
  ].entries())
    result["toggle-invalid-" + i] = await frame(toggle, input);
}

async function checkGateAccess(db, frame, base) {
  const id = "gate-access";
  const save = (fields) => frame("scheduledTasks.upsert", { ...base, id, ...fields });
  const { scopes } = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get();
  const access = db.prepare("UPDATE auth_sessions SET scopes=?");
  const limited = JSON.stringify(["orchestration:read", "orchestration:operate"]);
  const denied = (reply) => {
    assert.equal(reply._tag, "Failure");
    assert.match(reply.cause[0].error.message, /terminal access/);
  };
  try {
    access.run(limited);
    denied(await save({ gateScript: "exit 0" }));
    assert.equal((await save({}))._tag, "Success");
    access.run(scopes);
    assert.equal((await save({ gateScript: "exit 0" }))._tag, "Success");
    access.run(limited);
    denied(await save({ enabled: true }));
    denied(await save({ gateScript: null }));
    denied(await frame(toggle, { id, enabled: true }));
    assert.deepEqual(
      { ...db.prepare("SELECT enabled,gate_script FROM scheduled_tasks WHERE task_id=?").get(id) },
      { enabled: 0, gate_script: "exit 0" },
    );
  } finally {
    access.run(scopes);
    await frame(remove, { id });
  }
}

async function checkSaves(db, frame, home, result, checkAccess) {
  const upsert = "scheduledTasks.upsert";
  const cmd = "save-command",
    projectId = "save-project",
    id = "scheduled-task:" + cmd;
  const base = {
    commandId: cmd,
    title: " Build ",
    prompt: " Start ",
    enabled: false,
    schedule: { type: "interval", everyMs: 60000 },
    projectId,
    workspaceStrategy: { type: "root" },
    modelSelection: { instanceId: "codex", model: "local" },
    runtimeMode: "full-access",
    interactionMode: "default",
  };
  const save = (changes) => frame(upsert, { ...base, ...changes });
  const tokens = new Map();
  function stable(reply) {
    if (reply._tag !== "Success") return reply;
    const { createdAt, updatedAt, ...task } = reply.value.task;
    assert.ok(
      Number.isFinite(Date.parse(createdAt)) &&
        Date.parse(updatedAt) >= Date.parse(createdAt),
    );
    if (task.webhook) {
      const token = task.webhook.path.split("/").at(-1);
      assert.match(token, /^[\w-]{43}$/);
      if (!tokens.has(token)) tokens.set(token, "token-" + tokens.size);
      task.webhook = {
        ...task.webhook,
        path: task.webhook.path.replace(token, tokens.get(token)),
        url: task.webhook.url?.replace(token, tokens.get(token)) ?? null,
      };
    }
    return task;
  }
  if (checkAccess) await checkGateAccess(db, frame, base);
  const initial = await save({});
  assert.equal(initial.value?.task.id, id, JSON.stringify(initial));
  result.save = stable(initial);
  const createdAt = initial.value.task.createdAt;
  db.prepare(
    "UPDATE scheduled_tasks SET last_run_status='succeeded',run_count=2,last_run_at=? WHERE task_id=?",
  ).run(clock, id);
  for (const r of await Promise.all(
    Array.from({ length: 4 }, () => save({ title: "Replay" })),
  )) {
    assert.equal(r.value.task.createdAt, createdAt);
    assert.equal(r.value.task.runCount, 2);
    result.replay = stable(r);
  }
  const sig = { header: "X-Signature", encoding: "hex", prefix: "sha256=" };
  const filters = [{ path: "headers.x-event", op: "equals", value: "build" }];
  result.withoutSigningSecret = await save({
    schedule: { type: "webhook", signature: sig },
  });
  result.signed = stable(
    await save({
      schedule: {
        type: "webhook",
        signature: { ...sig, secret: "test value" },
        filters,
        dedupe: { coalesceWindowSeconds: 15 },
      },
    }),
  );
  result.legacyEdit = stable(
    await save({ schedule: { type: "webhook", signature: sig } }),
  );
  result.clearFilters = stable(
    await save({ schedule: { type: "webhook", signature: null, filters: [] } }),
  );
  const file = join(
    home,
    "userdata",
    "secrets",
    "secret-request-" + "a".repeat(32) + ".bin",
  );
  const ref = "secret-ref:" + "a".repeat(32);
  const fromRef = (changes = {}) =>
    save({
      schedule: {
        type: "webhook",
        signature: { ...sig, secretRef: ref, secret: "ignored" },
      },
      ...changes,
    });
  result.missingSecret = await fromRef();
  await writeFile(
    file,
    JSON.stringify({
      value: "local",
      projectId: "different",
      savedAt: Date.now(),
    }),
  );
  result.wrongSecretProject = await fromRef();
  await writeFile(
    file,
    JSON.stringify({ value: "local", projectId, savedAt: 0 }),
  );
  result.expiredSecret = await fromRef();
  await writeFile(
    file,
    JSON.stringify({ value: "local", projectId, savedAt: Date.now() }),
  );
  result.consumeSecret = stable(await fromRef());
  result.replaySecret = stable(await fromRef());
  const saved = db
    .prepare(
      "SELECT webhook_secret AS value FROM scheduled_tasks WHERE task_id=?",
    )
    .get(id);
  assert.equal(saved.value, "local");
  result.missingThread = await save({ threadId: "missing" });
  result.ignoreThread = stable(
    await save({ threadMode: "new_thread", threadId: "missing" }),
  );
  result.requireExisting = await save({ id: "absent", requireExisting: true });
  result.pastSave = await save({
    enabled: true,
    schedule: { type: "once", runAt: "2020-01-01T00:00Z" },
  });
  result.invalidDate = await save({
    schedule: { type: "once", runAt: "2030-02-30T00:00Z" },
  });
  result.tooFrequent = await save({
    schedule: { type: "interval", everyMs: 6000 },
  });
  result.futureOnce = stable(
    await save({
      enabled: true,
      schedule: { type: "once", runAt: "2033-12-31T23:11:22.12345+05:00" },
    }),
  );
  const next = "2034-01-01T09:09:00.000Z";
  db.prepare("UPDATE scheduled_tasks SET next_run_at=? WHERE task_id=?").run(
    next,
    id,
  );
  result.keepClock = stable(
    await save({
      title: "Edited",
      enabled: true,
      schedule: { type: "once", runAt: "2033-12-31T18:11:22.123Z" },
    }),
  );
  assert.equal(result.keepClock.nextRunAt, next);
  thread(db, "bound");
  result.wrongThreadProject = await save({ threadId: "bound" });
  result.bind = stable(await save({ projectId: "p", threadId: "bound" }));
  assert.equal(result.bind.threadMode, "continue");
  result.keepThread = stable(
    await save({ projectId: "p", threadId: null, threadMode: "fresh_session" }),
  );
  assert.equal(result.keepThread.threadId, "bound");
  result.moveOff = stable(await save({ projectId }));
  assert.equal(result.moveOff.threadId, null);
  await save({ projectId: "p", threadId: "bound" });
  result.unbind = stable(await save({ projectId: "p", unbindThread: true }));
  const patchThread = (field) =>
    db
      .prepare(
        "UPDATE orchestration_v2_projection_threads SET " +
          field +
          "_at=?,payload_json=json_set(payload_json,?,?) WHERE thread_id='bound'",
      )
      .run(clock, "$." + field + "At", clock);
  patchThread("archived");
  result.archivedThread = await save({ projectId: "p", threadId: "bound" });
  patchThread("deleted");
  result.deletedThread = await save({ projectId: "p", threadId: "bound" });
  const scratch = await frame("projects.ensureScratch", {});
  assert.equal(scratch._tag, "Success");
  const scratchSave = await save({
    projectId: scratch.value.projectId,
    workspaceStrategy: { type: "worktree", baseRef: "main" },
  });
  assert.equal(scratchSave._tag, "Success", JSON.stringify(scratchSave));
  result.scratchWorkspace = scratchSave.value.task.workspaceStrategy;
  result.unknownWorkspace = stable(
    await save({ workspaceStrategy: { type: "worktree", baseRef: "main" } }),
  );
  for (const [key, input] of [
    [
      "optionalWebhook",
      {
        schedule: {
          type: "webhook",
          signature: null,
          filters: null,
          dedupe: null,
        },
      },
    ],
    [
      "optionalWorkspace",
      { workspaceStrategy: { type: "root", branch: null } },
    ],
    [
      "optionalModel",
      {
        modelSelection: { instanceId: "codex", model: "local", options: null },
      },
    ],
  ])
    result[key] = stable(await save(input));
  const generated = await save({ commandId: null });
  assert.match(
    generated.value?.task.id ?? "",
    /^scheduled-task:[0-9a-f-]{36}$/,
  );
  await frame(remove, { id: generated.value.task.id });
  await frame(remove, { id });
}

async function checkMcp(db, client, result, home) {
  const read = await mcpClient(client, "read-only"),
    full = await mcpClient(client, "full-access");
  const list = "list_scheduled_tasks",
    del = "delete_scheduled_task";
  async function call(key, name, args, token = full, headers = {}) {
    const response = await outsideCall(client.base, token, name, args, headers);
    const info = response._meta["io.modelcontextprotocol/serverInfo"];
    assert.equal(info.name, "T3 Code");
    assert.ok([apiVersion, goVersion].includes(info.version));
    result["MCP " + key] = {
      ...response,
      _meta: {
        ...response._meta,
        "io.modelcontextprotocol/serverInfo": { ...info, version: "release" },
      },
    };
    return response;
  }
  const tools = await fetch(client.base + "/mcp", {
    method: "POST",
    headers: {
      authorization: "Bearer " + read,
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
  });
  const catalog = (await tools.json()).result.tools;
  result["MCP catalog"] = catalog.filter((t) =>
    [list, del, "schedule_task", "run_scheduled_task_now"].includes(t.name),
  );
  const page = await call("list", list, {}, read);
  assert.equal(page.structuredContent.tasks.length, 3);
  assert.equal(page.structuredContent.tasks.at(-1).webhookSignature, "set");
  assert.equal(page.structuredContent.tasks.at(-1).webhookUrl, undefined);
  for (const [key, args] of [
    ["filter", { scheduledTaskId: " " + hook + " " }],
    ["unknown", { projectId: "absent" }],
    ["project", { projectId: "project" }],
    ["null", { projectId: null }],
    ["bad field", { missing: true }],
    ["wrong type", { scheduledTaskId: 7 }],
    ["remote", { environmentId: "other" }],
  ])
    await call(key, list, args);
  await call("unauthorized delete", del, { scheduledTaskId: hook }, read);
  await call("mode ceiling", del, { scheduledTaskId: hook }, full, {
    "T3-Mode-Limit": "auto/default",
  });
  await call("plan ceiling", del, { scheduledTaskId: hook }, full, {
    "T3-Mode-Limit": "full-access/plan",
  });
  await call("missing id", del, {});
  await call("absent task", del, { scheduledTaskId: "absent" });
  const now = "run_scheduled_task_now";
  await call("run needs full access", now, { taskId: hook }, read);
  await call("run mode limit", now, { taskId: hook }, full, {
    "T3-Mode-Limit": "auto/default",
  });
  await call("run plan mode", now, { taskId: hook }, full, {
    "T3-Mode-Limit": "full-access/plan",
  });
  await call("run missing", now, { taskId: "absent" });
  await call("run webhook", now, { taskId: hook });
  await call("run bad args", now, { id: hook });
  const tool = "schedule_task";
  const projectId = "mcp-project";
  const repo = join(home, "git-checkout");
  const git = (...args) => execFileSync("git", ["-C", repo, ...args]);
  execFileSync("git", ["init", "-q", "-b", "master", repo]);
  git(
    "-c",
    "user.name=Test",
    "-c",
    "user.email=test@localhost",
    "commit",
    "-q",
    "--allow-empty",
    "-m",
    "initial",
  );
  db.prepare(
    `INSERT INTO projection_projects(project_id,title,workspace_root,default_model_selection_json,scripts_json,created_at,updated_at)
    VALUES(?, 'Test', ?, '{"instanceId":"codex","model":"example"}','[]',?,?)`,
  ).run(projectId, repo, clock, clock);
  const create = {
    projectId,
    prompt: "\u65e5".repeat(79) + "🌎 follow up\nMore",
    enabled: false,
    clientRequestId: "key/\u4e8b\u4ef6!",
    schedule: { type: "once", runAt: "2038-11-04T12:03:02Z" },
  };
  for (const [label, args, token] of [
    ["create needs access", {}, read],
    ["empty create", {}],
    ["create needs prompt", { schedule: create.schedule }],
    ["create needs project", { ...create, projectId: null }],
    ["project absent", { ...create, projectId: "absent" }],
    ["bind needs caller", { ...create, bindToCurrentThread: true }],
    [
      "invalid once",
      { ...create, schedule: { type: "once", runAt: "2038-02-30T12:00Z" } },
    ],
    ["invalid schedule JSON", { ...create, schedule: "{" }],
    ["unknown trigger", { ...create, schedule: { type: "absent" } }],
    ["wrong schedule type", { ...create, schedule: false }],
    ["wrong encoded type", { ...create, schedule: "[]" }],
    [
      "interval too short",
      { ...create, schedule: { type: "interval", everyMs: 10 } },
    ],
    ["edit missing", { scheduledTaskId: "absent" }],
    ["edit forbidden", { scheduledTaskId: hook }, read],
  ])
    await call(label, tool, args, token);

  const row = await call("created schedule", tool, create);
  const task = row.structuredContent;
  assert.ok(task, JSON.stringify(row));
  const id = task.scheduledTaskId;
  assert.match(
    id,
    /^scheduled-task:command:mcp:client%3A.+:schedule-task:key%2F%E4%BA%8B%E4%BB%B6!$/,
  );
  assert.equal(task.title, "\u65e5".repeat(79));
  const workspace = () =>
    JSON.parse(
      db
        .prepare(
          "SELECT workspace_strategy_json FROM scheduled_tasks WHERE task_id=?",
        )
        .get(id).workspace_strategy_json,
    );
  assert.deepEqual(workspace(), {
    type: "worktree",
    baseRef: "master",
    startFromOrigin: true,
  });
  git("remote", "add", "upstream", repo);
  git("update-ref", "refs/remotes/upstream/trunk", "HEAD");
  git(
    "symbolic-ref",
    "refs/remotes/upstream/HEAD",
    "refs/remotes/upstream/trunk",
  );
  const edit = { scheduledTaskId: id };
  const changed = await call("edit schedule", tool, {
    ...edit,
    title: "Changed",
    freshSession: true,
    projectId: "ignored",
    clientRequestId: "ignored",
  });
  assert.equal(changed.structuredContent.freshSession, true);
  const replay = await call("replayed schedule", tool, {
    ...create,
    title: "Replayed",
    schedule: JSON.stringify(create.schedule),
  });
  assert.equal(
    replay.structuredContent?.scheduledTaskId,
    id,
    JSON.stringify(replay),
  );
  assert.deepEqual(workspace(), {
    type: "worktree",
    baseRef: "upstream/trunk",
    startFromOrigin: true,
  });
  git("update-ref", "-d", "refs/remotes/upstream/trunk");
  git("update-ref", "refs/remotes/upstream/main", "HEAD");
  await call("stale remote default", tool, create);
  assert.equal(workspace().baseRef, "upstream/main");
  await call("cannot replay above ceiling", tool, create, full, {
    "T3-Mode-Limit": "auto/plan",
  });
  await call("cannot edit above ceiling", tool, edit, full, {
    "T3-Mode-Limit": "auto/default",
  });
  const hooked = await call("created webhook", tool, {
    ...create,
    schedule: { type: "webhook" },
  });
  const url = hooked.structuredContent?.webhookUrl;
  assert.ok(url, JSON.stringify(hooked));
  const edited = await call("edited webhook", tool, {
    ...edit,
    title: "New title",
  });
  assert.equal(edited.structuredContent.webhookUrl, undefined);
  const secret = "fixture signing value";
  const refKey = "b".repeat(32);
  await writeFile(
    join(home, "userdata", "secrets", "secret-request-" + refKey + ".bin"),
    JSON.stringify({ projectId, value: secret, savedAt: Date.now() }),
  );
  const signature = {
    header: "X-Signature",
    encoding: "hex",
    prefix: "sha256=",
    secretRef: "secret-ref:" + refKey,
  };
  const signedArgs = {
    ...create,
    schedule: {
      type: "webhook",
      signature,
      filters: [{ path: "body.event", op: "equals", value: "build" }],
      dedupe: { coalesceWindowSeconds: 12 },
    },
  };
  const signed = await call("signed webhook", tool, signedArgs);
  assert.equal(
    signed.structuredContent?.webhookSignature,
    "set",
    JSON.stringify(signed),
  );
  assert.equal(signed.structuredContent.webhookUrl, url);
  assert.ok(!JSON.stringify(signed).includes(secret));
  assert.equal(
    db
      .prepare("SELECT webhook_secret v FROM scheduled_tasks WHERE task_id=?")
      .get(id).v,
    secret,
  );
  const signedRetry = await call("signed webhook replay", tool, signedArgs);
  assert.deepEqual(signed.structuredContent, signedRetry.structuredContent);
  const keepSigning = await call("partial signed webhook edit", tool, {
    ...edit,
    enabled: false,
  });
  assert.equal(
    keepSigning.structuredContent?.webhookSignature,
    "set",
    JSON.stringify(keepSigning),
  );
  assert.equal(keepSigning.structuredContent.webhookUrl, undefined);
  const badRef = await call("edit with spent webhook secret", tool, {
    ...edit,
    schedule: signedArgs.schedule,
  });
  assert.equal(badRef.isError, true);
  const persisted = db
    .prepare(
      "SELECT project_id,thread_mode,runtime_mode,interaction_mode,created_by,creation_source FROM scheduled_tasks WHERE task_id=?",
    )
    .get(id);
  result["MCP persisted schedule"] = persisted;
  for (const key of Object.keys(result).filter((k) => k.startsWith("MCP "))) {
    const normalized = JSON.stringify(result[key])
      .replaceAll(url, "webhook-url")
      .replaceAll(id, "task-id");
    result[key] = JSON.parse(normalized);
  }
  await firstFrame(client, "scheduledTasks.delete", { id });
  const saved = await firstFrame(client, "scheduledTasks.upsert", {
    id: "disposable",
    title: "T",
    prompt: "P",
    enabled: false,
    schedule: { type: "interval", everyMs: 60000 },
    projectId: "p",
    workspaceStrategy: { type: "root" },
    modelSelection: { instanceId: "codex", model: "local" },
    runtimeMode: "auto",
    interactionMode: "plan",
  });
  assert.equal(saved._tag, "Success");
  const removed = await call(
    "delete",
    del,
    { scheduledTaskId: "disposable" },
    full,
    { "T3-Mode-Limit": "auto/plan" },
  );
  assert.equal(removed.structuredContent.deleted, true);
  assert.equal(
    db
      .prepare(
        "SELECT COUNT(*) n FROM scheduled_tasks WHERE task_id='disposable'",
      )
      .get().n,
    0,
  );
}
async function run(binary) {
  const home = await mkdtemp(join(tmpdir(), "t3-tasks-"));
  const result = {};
  try {
    await withServer(
      binary,
      home,
      async (db, _, client) => {
        const frame = (m, p = {}) => firstFrame(client, m, p);
        result.empty = await frame(list);
        await checkSaves(db, frame, home, result, binary === native);
        seed(db);
        result.sorted = await frame(list);
        assert.ok(result.sorted.tasks, JSON.stringify(result.sorted));
        assert.deepEqual(
          result.sorted.tasks.map((t) => t.id),
          ["newest", "interval", hook],
        );
        const secrets = join(home, "userdata", "secrets");
        await writeFile(
          join(secrets, "cloud-relay-url.bin"),
          "https://relay.example///",
        );
        const config = (tunnelName) =>
          writeFile(
            join(secrets, "cloud-endpoint-runtime-config.bin"),
            JSON.stringify({
              providerKind: "manual",
              connectorToken: "opaque",
              tunnelName,
            }),
          );
        await config("tunnel-not-a-key");
        result.badBase = (await frame(list)).tasks.at(-1).webhook;
        await config("tunnel-0123456789abcdef");
        result.relay = (await frame(list)).tasks.at(-1).webhook;
        await checkMcp(db, client, result, home);
        for (const method of [remove, rotate]) {
          for (const [i, input] of [
            { id: "" },
            {},
            { id: 42 },
            { id: "missing" },
          ].entries())
            result[method + i] = await frame(method, input);
        }
        await checkToggles(db, frame, result);
        result.ordinary = await frame(rotate, { id: "interval" });
        const read = await connect(client);
        try {
          const stream = read.stream(list, {});
          await until(() => stream.list[0], "task snapshot");
          const reply = await frame(rotate, { id: hook });
          assert.equal(reply._tag, "Success", JSON.stringify(reply));
          const row = db
            .prepare(
              "SELECT webhook_token,updated_at FROM scheduled_tasks WHERE task_id=?",
            )
            .get(hook);
          assert.match(row.webhook_token, /^[\w-]{43}$/);
          assert.notEqual(row.updated_at, clock);
          const rotated = reply.value.task;
          assert.ok(rotated.webhook.path.endsWith("/" + row.webhook_token));
          assert.equal(rotated.updatedAt, row.updated_at);
          await until(
            () =>
              stream.list.some(
                (it) => it.tasks.at(-1)?.updatedAt === row.updated_at,
              ),
            "rotation notification",
          );
          assert.deepEqual(stream.list.at(-1).tasks.at(-1), rotated);
          const { webhook, updatedAt, ...stable } = rotated;
          result.rotated = {
            ...stable,
            hasSecret: webhook.hasSecret,
            path: webhook.path.replace(row.webhook_token, "TOKEN"),
            url: webhook.url?.replace(row.webhook_token, "TOKEN"),
          };
          db.exec(
            "CREATE TRIGGER prevent_task_delete BEFORE DELETE ON scheduled_tasks BEGIN SELECT RAISE(ABORT,'task is busy'); END",
          );
          result.rollback = await frame(remove, { id: hook });
          assert.equal(
            db
              .prepare(
                "SELECT COUNT(*) AS n FROM scheduled_task_webhook_deliveries WHERE task_id=?",
              )
              .get(hook).n,
            1,
          );
          db.exec("DROP TRIGGER prevent_task_delete");
          result.deleted = await frame(remove, { id: hook });
          await until(
            () => stream.list.some((it) => it.tasks.length === 2),
            "delete notification",
          );
          result.afterDelete = stream.list.at(-1);
          for (const name of ["deliveries", "pending", "replay_keys"])
            assert.equal(
              db
                .prepare(
                  "SELECT COUNT(*) AS n FROM scheduled_task_webhook_" +
                    name +
                    " WHERE task_id=?",
                )
                .get(hook).n,
              0,
            );
          result.again = await frame(remove, { id: hook });
          stream.stop();
          const slow = read.stream(list, {}, false);
          await until(() => slow.list.length, "manual subscription");
          await frame(remove, { id: "nonexistent" });
          await frame(remove, { id: "nonexistent" });
          assert.equal(slow.chunks(), 1);
          slow.ack();
          result.manualAck = await until(() => slow.list[1], "queued snapshot");
          slow.stop();
        } finally {
          read.close();
        }
        const scopes = db
          .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
          .get().scopes;
        db.exec(`UPDATE auth_sessions SET scopes='["orchestration:read"]'`);
        result.deniedToggle = await frame(toggle, {
          id: "interval",
          enabled: true,
        });
        for (const m of [remove, rotate])
          result["denied-" + m] = await frame(m, { id: "interval" });
        db.exec(`UPDATE auth_sessions SET scopes='["orchestration:operate"]'`);
        result.deniedRead = await frame(list);
        db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
        db.exec(
          "UPDATE scheduled_tasks SET schedule_json='[' WHERE task_id='interval'",
        );
        result.corruptGet = await frame(rotate, { id: "interval" });
        result.corruptList = await frame(list);
        db.exec(
          `UPDATE scheduled_tasks SET schedule_json='{"type":"interval","everyMs":3600000}' WHERE task_id='interval'`,
        );
        db.exec("ALTER TABLE scheduled_tasks RENAME TO hidden_tasks");
        try {
          result.brokenList = await frame(list);
          result.brokenGet = await frame(rotate, { id: "interval" });
        } finally {
          db.exec("ALTER TABLE hidden_tasks RENAME TO scheduled_tasks");
        }
      },
      { TZ: "Asia/Shanghai" },
    );
    await withServer(
      binary,
      home,
      async (_, __, client) =>
        (result.restarted = await firstFrame(client, list, {})),
      { TZ: "UTC" },
    );
    return result;
  } finally {
    await rm(home, { recursive: true, force: true });
  }
}
async function restricted(binary) {
  const home = await mkdtemp(join(tmpdir(), "task-policy-"));
  try {
    return await withServer(binary, home, async (db, _, client) => {
      const frame = (m, p) => firstFrame(client, m, p);
      seed(db);
      const base = {
        projectId: "p",
        schedule: { type: "webhook" },
        title: "test",
        prompt: "run",
        enabled: true,
        workspaceStrategy: { type: "root" },
        modelSelection: { instanceId: "codex", model: "local" },
        runtimeMode: "full-access",
        interactionMode: "default",
      };
      const block = (await frame(list, {})).tasks.find(
        (t) => t.id === hook,
      ).blockedByPolicy;
      assert.equal(block, "Task Lab's policy does not allow webhook tasks.");
      const responses = [
        await frame(toggle, { id: hook, enabled: true }),
        await frame("scheduledTasks.upsert", base),
        await frame("scheduledTasks.upsert", { ...base, id: "explicit" }),
      ];
      for (const reply of responses) assert.equal(reply._tag, "Failure");
      const saved = await frame("scheduledTasks.upsert", {
        ...base,
        id: "disabled",
        enabled: false,
      });
      assert.equal(saved.value.task.blockedByPolicy, block);
      for (const name of ["wf-unknown", hook, "missing"]) {
        const response = await fetch(
          client.base + "/api/hooks/" + encodeURIComponent(name) + "/any",
          { method: "POST" },
        );
        assert.equal(response.status, 403);
        assert.deepEqual(await response.json(), { error: "blocked_by_policy" });
      }
      return responses;
    });
  } finally {
    await rm(home, { recursive: true, force: true });
  }
}

if (process.env.T3GO_SCHEDULE_POLICY === "1") {
  assert.deepEqual(await restricted(native), await restricted(official));
  console.log(
    "Scheduled task policy refusals, HTTP hooks and disabled edits matched.",
  );
  process.exit(0);
}
const want = await run(official),
  got = await run(native);
for (const label of ["brokenList", "brokenGet"]) {
  normalizeMissingTableStage(want[label]);
  normalizeMissingTableStage(got[label]);
}
for (const key in want) assert.deepEqual(got[key], want[key], key);
console.log(
  Object.keys(want).length + " scheduled task RPC comparisons matched.",
);
