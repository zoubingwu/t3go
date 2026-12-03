// Shared with the OAuth differential so every transport request uses a genuinely issued token.
import { linkToolNames } from "./github-mcp-link-tools.mjs";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { binaryRelease, firstFrame } from "./server-fixture.mjs";
import { at, thread, runRow, item } from "./thread-fixture.mjs";
import { mkdir } from "node:fs/promises";

const legacy = "2025-06-18",
  modern = "2026-07-28";
let previousSession;
const ns = "io.modelcontextprotocol/";
export async function transportChecks({ binary, base, cookie, token, home, db }) {
  const { version } = binaryRelease(binary);
  const records = [];
  const headers = {
    authorization: "Bearer " + token,
    accept: "application/json, text/event-stream",
    "content-type": "application/json",
  };
  const rpc = (method, params, id = 1) => ({
    jsonrpc: "2.0",
    id,
    method,
    params,
  });
  let sid;
  async function call(label, method, msg, extra = {}) {
    const r = await fetch(base + "/mcp", {
      method,
      headers: { ...headers, ...extra },
      ...(msg === undefined ? {} : { body: typeof msg === "string" ? msg : JSON.stringify(msg) }),
    });
    const raw = await r.text(),
      data = raw ? JSON.parse(raw) : null;
    const h = {};
    for (const k of [
      "allow",
      "content-type",
      "content-encoding",
      "vary",
      "cache-control",
      "mcp-protocol-version",
      "www-authenticate",
      "access-control-allow-origin",
    ])
      if (r.headers.has(k)) h[k] = r.headers.get(k).replaceAll(base, "<base>");
    if (r.headers.has("mcp-session-id")) {
      sid = r.headers.get("mcp-session-id");
      assert.match(sid, /^[a-f\d-]{36}$/);
      h.session = "<new>";
    }
    if (data?.result?.tools) {
      const included = [
        "t3_project_read",
        "t3_project_list",
        "t3_project_clone",
        "t3_project_create",
        "t3_project_update",
        "t3_project_delete",
        "t3_thread_list",
        "t3_thread_read",
        "t3_thread_search",
        "t3_attachment_prepare_upload",
        "t3_attachment_discard",
        "t3_thread_send_attachments",
        "t3_thread_send",
        "t3_thread_wait",
        "t3_thread_interrupt",
        "t3_pending_request",
        "t3_thread_configure",
        "t3_thread_transfer",
        "t3_thread_launch",
        "t3_worktree_list",
        "t3_environment_read",
        "t3_environment_preferences_update",
        "t3_theme_read",
        "t3_theme_set",
        "t3_queue",
        "t3_workflow",
        ...linkToolNames,
        "list_issues", "read_issue", "create_issue", "comment_on_issue", "set_issue_state",
        "link_issue", "unlink_issue", "list_thread_issues",
        "list_thread_pull_requests",
        "pull_request_read",
        "pull_request_list",
        "pull_request_create",
        "pull_request_update",
        "pull_request_respond",
        "pull_request_review",
        "pull_request_merge",
      ];
      data.result.tools = data.result.tools.filter((t) => included.includes(t.name));
      assert.equal(data.result.tools.length, included.length);
    }
    for (const info of [data?.result?.serverInfo, data?.result?._meta?.[ns + "serverInfo"]]) {
      if (info) {
        assert.equal(info.version, version, label);
        info.version = "<server version>";
      }
    }
    records.push([label, r.status, h, data]);
    return data;
  }
  for (const method of ["GET", "POST", "DELETE", "OPTIONS", "HEAD", "PATCH"]) {
    await call("no credential " + method, method, undefined, {
      authorization: "",
      cookie,
    });
    await call("browser " + method, method, undefined, {
      origin: "http://localhost",
    });
    await call("verb " + method, method);
  }
  for (const auth of ["Basic Zm9v", "Bearer opaque", "Bearer malformed.signed"])
    await call(auth, "GET", undefined, { authorization: auth });
  for (const v of [
    "",
    "approval-required/plan",
    "full-access/default",
    "full-access /default",
    "other/default",
  ])
    await call("mode " + v, "GET", undefined, { "t3-mode-limit": v });
  for (const [key, values] of [
    [
      "accept",
      [
        "application/json",
        "*/*",
        "application/json;q=0,text/event-stream",
        "APPLICATION/JSON;q=0.2,text/event-stream",
      ],
    ],
    ["content-type", ["text/plain", "application/json;q=0", "APPLICATION/JSON; charset=utf-8"]],
  ])
    for (const value of values) await call(key + value, "POST", "{", { [key]: value });
  for (const msg of [
    "",
    null,
    {},
    [],
    [rpc("ping")],
    { jsonrpc: "2.0", method: "ping", id: null },
    rpc("ping"),
    rpc("initialize", {}),
  ])
    await call("invalid " + JSON.stringify(msg), "POST", msg);
  await call("unknown session", "POST", rpc("ping"), {
    "mcp-session-id": "expired",
  });
  await call("unsupported version", "POST", rpc("ping"), {
    "mcp-protocol-version": "unreleased",
  });
  const init = (version) =>
    rpc("initialize", {
      protocolVersion: version,
      capabilities: {},
      clientInfo: { name: "test", version: "1" },
    });
  for (const fields of [
    {
      clientInfo: {
        name: "demo",
        version: "1",
        icons: [{ src: "icon", sizes: [32] }],
      },
    },
    {
      clientInfo: {
        name: "demo",
        version: "1",
        icons: [{ src: "icon", sizes: ["32x32"], theme: "light" }],
      },
    },
    { capabilities: { roots: { listChanged: 3 } } },
    { capabilities: { experimental: { agent: {} } } },
    { capabilities: { extensions: { "my.vendor/feature": true } } },
    { capabilities: { extensions: { invalid: true } } },
    { capabilities: { sampling: { tools: null } } },
    { capabilities: { elicitation: { form: [] } } },
    { _meta: { progressToken: {} } },
    { _meta: { progressToken: "run" } },
  ]) {
    const msg = init(legacy);
    Object.assign(msg.params, fields);
    await call("initialize parameters " + JSON.stringify(fields), "POST", msg);
  }
  for (const version of [modern, "unreleased", legacy])
    await call("initialize " + version, "POST", init(version));
  if (previousSession) {
    const r = await fetch(base + "/mcp", {
      method: "POST",
      headers: { ...headers, "mcp-session-id": previousSession },
      body: JSON.stringify(rpc("ping")),
    });
    assert.equal(r.status, 404, "an initialized transport session ends on restart");
  }
  previousSession = sid;
  await call("second transport session", "POST", init(legacy));
  const session = { "mcp-session-id": sid };
  await call("double init", "POST", init(legacy), session);
  for (const method of [
    "ping",
    "unknown",
    "resources/list",
    "resources/templates/list",
    "prompts/list",
    "tools/list",
  ])
    await call("legacy " + method, "POST", rpc(method, {}, "str"), session);
  for (const coding of ["br", "deflate", "gzip", "identity"]) {
    await call("tool catalogue " + coding, "POST", rpc("tools/list", {}), {
      ...session,
      "accept-encoding": coding,
    });
    assert.equal(records.at(-1)[2]["content-encoding"], coding === "identity" ? undefined : coding);
  }
  await call(
    "initialized",
    "POST",
    { jsonrpc: "2.0", method: "notifications/initialized" },
    session,
  );
  await call("response", "POST", { jsonrpc: "2.0", id: 13, result: {} }, session);
  async function modernCall(method, params = {}, h = {}) {
    return await call(
      "stateless " + method + JSON.stringify([params, h]),
      "POST",
      rpc(method, {
        _meta: {
          [ns + "protocolVersion"]: modern,
          [ns + "clientCapabilities"]: {},
        },
        ...params,
      }),
      { "mcp-protocol-version": modern, "mcp-method": method, ...h },
    );
  }
  for (const method of ["server/discover", "ping", "resources/list", "prompts/list", "tools/list"])
    await modernCall(method);
  await modernCall("server/discover", { _meta: {} });
  await modernCall("server/discover", {
    _meta: { [ns + "protocolVersion"]: modern },
  });
  await modernCall("server/discover", {}, { "mcp-method": "tools/list" });
  await call(
    "unused notification",
    "POST",
    { jsonrpc: "2.0", method: "notifications/roots/list_changed" },
    {
      "mcp-protocol-version": modern,
      "mcp-method": "notifications/roots/list_changed",
    },
  );
  await call(
    "unused notification before media checks",
    "POST",
    { jsonrpc: "2.0", method: "notifications/roots/list_changed" },
    {
      "mcp-protocol-version": modern,
      "mcp-method": "notifications/roots/list_changed",
      accept: "text/plain",
      "content-type": "text/plain",
    },
  );
  const project = (name, args = {}) =>
    call(
      name + JSON.stringify(args),
      "POST",
      rpc("tools/call", { name, arguments: args }),
      session,
    );
  for (const args of [
    {},
    { threadId: "missing" },
    { threadId: "", message: null },
    { threadId: "x", message: "  " },
    { threadId: "x", message: "ok", mode: "bad" },
    { threadId: "x", message: "ok", freshContext: "yes", outputSchema: 1 },
    { threadId: "missing", message: "hello" },
    { threadId: "missing", message: "hello", clientRequestId: "\ud800" },
    { threadId: "missing", message: "hello", clientRequestId: "\ufffd" },
    { threadId: "missing", message: "hello", clientRequestId: "\\udc00" },
    { threadId: "missing", message: "ok", clientRequestId: "x".repeat(257) },
  ])
    await project("t3_thread_send", args);
  for (const args of [
    { action: "list" },
    { action: "list", threadId: "missing" },
    { action: "cancel" },
    { action: "unknown" },
  ])
    await project("t3_queue", args);
  for (const args of [
    {},
    { number: -1 },
    { repository: 7 },
    { expectedHeadSha: null },
    { expectedHeadSha: " " },
    { expectedHeadSha: "abc", method: "unknown" },
    { expectedHeadSha: "abc", method: false },
    { expectedHeadSha: "abc", stack: "yes" },
    { expectedHeadSha: "abc", auto: 43 },
    { expectedHeadSha: "abc", auto: null, repository: null },
    { number: 0, wrong: true },
    { z: null, a: 2, b: false },
    { expectedHeadSha: "abc", threadId: "other" },
    { expectedHeadSha: "abc", environmentId: "other" },
  ]) {
    await project("pull_request_merge", args);
    await modernCall(
      "tools/call",
      { name: "pull_request_merge", arguments: args },
      { "mcp-name": "pull_request_merge" },
    );
  }
  for (const args of [
    {}, { limit: 0, state: "wrong", involvement: false, query: " ", cursor: 2 },
    { limit: 101, query: "q".repeat(201) }, { extra: true }, { state: " open " },
    { state: null, limit: null, cursor: null },
  ]) {
    await project("pull_request_list", args);
    await modernCall("tools/call", { name: "pull_request_list", arguments: args }, { "mcp-name": "pull_request_list" });
  }
  for (const args of [
    {},
    { cursor: "bad" },
    { include: [4, "bad"], number: -1, repository: " " },
    { extra: true },
    { include: null, includeResolved: null },
  ]) {
    await project("pull_request_read", args);
    await modernCall("tools/call", { name: "pull_request_read", arguments: args }, { "mcp-name": "pull_request_read" });
  }
  for (const name of linkToolNames) {
    const valid = name === "link_pull_requests" ? { urls: [" url "] }
      : name === "unlink_pull_requests" ? { states: ["open"] }
      : { repository: "org/repo", number: 1 };
    for (const args of [{}, { extra: true }, { ...valid, threadId: "missing" },
      { number: null, urls: null, states: null }, { ...valid, threadId: 4 }]) {
      await project(name, args);
      await modernCall("tools/call", { name, arguments: args }, { "mcp-name": name });
    }
  }
  for (const args of [{}, {threadId:"missing"}, {cursor:" "}, {states:["merged",2],cursor:1}, {unknown:true}]) {
    await project("list_thread_pull_requests", args);
    await modernCall("tools/call", {name:"list_thread_pull_requests", arguments:args}, {"mcp-name":"list_thread_pull_requests"});
  }
  for (const args of [{}, { title: " sample ", body: "" }, { title: 2, body: null, private: 1 }, { extra: true }]) {
    await project("pull_request_create", args);
    await modernCall("tools/call", { name: "pull_request_create", arguments: args }, { "mcp-name": "pull_request_create" });
  }
  for (const args of [{}, { title: "sample" }, { body: "  " }, { extra: true }, { state: "merged", addLabels: [] }]) {
    await project("pull_request_update", args);
    await modernCall("tools/call", { name: "pull_request_update", arguments: args }, { "mcp-name": "pull_request_update" });
  }
  for (const args of [{}, { body: " reply " }, { resolved: true }, { body: " ", reviewThreadId: 5 }, { extra: true }]) {
    await project("pull_request_respond", args);
    await modernCall("tools/call", { name: "pull_request_respond", arguments: args }, { "mcp-name": "pull_request_respond" });
  }
  for (const args of [
    {},
    { verdict: "approve" },
    { verdict: "comment", body: " " },
    { verdict: "comment", comments: [{ path: 2, line: 0, side: 1, body: " " }] },
    { unknown: 1 },
  ]) {
    await project("pull_request_review", args);
    await modernCall("tools/call", { name: "pull_request_review", arguments: args }, { "mcp-name": "pull_request_review" });
  }
  await project("absent");
  for (const args of [
    { cursor: -1 },
    { limit: 0 },
    { limit: 1.3 },
    { limit: "2" },
    { unknown: true },
    { z: 1, a: 2, c: 3, d: 4, e: 5, f: 6 },
    { ["a".repeat(63) + "🙂🙃"]: false },
    { environmentId: " " },
    { environmentId: "other" },
  ])
    await project("t3_project_list", args);
  await project("t3_project_read", {});
  await project("t3_project_read", { projectId: "missing" });
  for (const args of [{}, { destinationPath: 4 }, { destinationPath: " " }, { destinationPath: ".", protocol: "bad", provider: "A" },
    { destinationPath: ".", protocol: null, remoteUrl: null }, { unknown: 1 }]) {
    await project("t3_project_clone", args);
    await modernCall("tools/call", { name: "t3_project_clone", arguments: args }, { "mcp-name": "t3_project_clone" });
  }
  for (const [name, args] of [
    ["t3_project_create", {}],
    ["t3_project_create", { title: "test", extra: 1 }],
    ["t3_project_update", { projectId: 5, title: 4, defaultModelSelection: 3, scripts: 4 }],
    ["t3_project_update", { projectId: "id", projectIcon: "x", scripts: [{}, { id: 2 }], defaultModelSelection: {} }],
    ["t3_project_update", { projectId: "id", projectIcon: { kind: "bad" }, defaultThreadEnvMode: "bad", trackedFolders: [{ path: "  ", name: 1 }] }],
    ["t3_project_delete", { projectId: "id", force: null }],
  ]) {
    await project(name, args);
    await modernCall("tools/call", { name, arguments: args }, { "mcp-name": name });
  }
  const root = home + "/mcp-projects";
  await mkdir(root, { recursive: true });
  const fixtureIDs = ["mcp-a", "mcp-b", "mcp-c"];
  const remove = () =>
    db
      .prepare("DELETE FROM projection_projects WHERE project_id IN ('mcp-a','mcp-b','mcp-c')")
      .run();
  remove();
  try {
    for (const id of fixtureIDs) {
      const path = root + "/" + id;
      await mkdir(path, { recursive: true });
      execFileSync("git", ["init", "-q", path]);
      execFileSync("git", [
        "-C",
        path,
        "config",
        "remote.origin.url",
        "https://github.com/example/" + id + ".git",
      ]);
      db.prepare(
        "INSERT INTO projection_projects(project_id,title,workspace_root,created_at,updated_at,scripts_json) VALUES (?,?,?,'2025-01-01T00:00:00.000Z','2025-01-01T00:00:00.000Z','[]')",
      ).run(id, id, path);
    }
    db.prepare("UPDATE projection_projects SET project_icon_json=? WHERE project_id='mcp-a'").run(
      JSON.stringify({ kind: "emoji", emoji: "🍊" }),
    );
    const list = (args) => project("t3_thread_list", args);
    for (const args of [
      {},
      { projectId: "missing" },
      { environmentId: "remote" },
      { statuses: [1, "invalid"] },
      { statuses: {} },
      { statuses: Array(11).fill("idle") },
      { titleContains: "x".repeat(257), settled: 1 },
      { extra: true },
    ])
      await list(args);
    const pull = (number, source = "manual") => ({
      host: "github.com",
      repository: "Example/Repo",
      number,
      source,
      linkedAt: at,
      url: "https://github.com/Example/Repo/pull/" + number,
      snapshot: null,
      stack: null,
    });
    const fixtures = [
      ["list.A()", { pinnedAt: at, snoozedAt: at, snoozedUntil: "2099-01-01T00:00:00.000Z" }],
      [
        "list-b",
        {
          settledOverride: "settled",
          settledAt: at,
          pullRequests: [
            ...Array.from({ length: 6 }, (_, i) => pull(i + 1)),
            pull(7, "stack-dismissed"),
          ],
          linkedPullRequest: {
            projectId: "mcp-a",
            repository: "Example/Repo",
            number: 1,
            url: pull(1).url,
          },
        },
      ],
      [
        "list-child",
        {
          lineage: {
            rootThreadId: "list-b",
            parentThreadId: "list-b",
            relationshipToParent: "subagent",
          },
        },
      ],
      [
        "list-side",
        {
          lineage: {
            rootThreadId: "list-b",
            parentThreadId: "list-b",
            relationshipToParent: "fork",
            sideChat: true,
          },
        },
      ],
      ["list-archived", { archivedAt: at }],
      ["list-deleted", { deletedAt: at }],
    ];
    try {
      for (const [id, patch] of fixtures) {
        thread(db, id);
        db.prepare(
          `UPDATE orchestration_v2_projection_threads SET project_id='mcp-a',
          payload_json=json_patch(payload_json,?), archived_at=?, deleted_at=? WHERE thread_id=?`,
        ).run(
          JSON.stringify({ projectId: "mcp-a", ...patch }),
          patch.archivedAt ?? null,
          patch.deletedAt ?? null,
          id,
        );
      }
      runRow(db, "list-b", "list-completed", 1, "completed", at, at);
      const read = (input = {}) => project("t3_thread_read", { threadId: "list-b", ...input });
      for (const input of [
        {},
        { view: "bad", runLimit: 0 },
        { threadId: "missing" },
        { threadId: "list-archived" },
        { threadId: "list-deleted" },
      ])
        await read(input);
      for (const link of [
        "t3-thread://v1/list-b",
        "[Thread](t3-thread://v1/list-b)",
        "<t3-thread://v1/list%2Db>",
        "t3-thread://v2/elsewhere/list-b",
        "`<t3-thread://v1/list-b>`",
      ]) {
        await read({ threadId: link });
        await project("t3_queue", { action: "list", threadId: link });
      }
      await project("t3_thread_read", {});
      for (const [i, type, fields] of [
        [1, "assistant_message", { messageId: "a", text: "😀\u4e2d\u6587ABC", streaming: false }],
        [2, "system_notice", { message: "https://host/api/hooks/name/test-token" }],
        [
          3,
          "dynamic_tool",
          {
            toolName: "schedule_task",
            input: { z: 1, schedule: { signature: { name: "x", secret: "fixture-secret" } } },
            output: { z: 1, a: 2 },
          },
        ],
        [4, "proposed_plan", { planId: "plan", markdown: "Step 1", streaming: false }],
        [5, "assistant_message", { messageId: "b", streaming: false, text: "\u4e2d\u6587".repeat(6000) }],
      ])
        item(db, "list-b", "entry-" + i, i, type, fields, "list-completed");
      for (const input of [
        {},
        { view: "activity" },
        { afterPosition: -1, limit: 1 },
        { beforePosition: 3, limit: 1 },
        { afterPosition: 2, beforePosition: 4 },
        { itemId: "entry-3", beforePosition: 1 },
        { itemId: "entry-1", maxCharsPerItem: 1 },
        { itemId: "entry-1", maxCharsPerItem: 1, textOffset: 1 },
        { itemId: "entry-1", textOffset: 100 },
        { itemId: "absent" },
        { itemId: "entry-5", maxCharsPerItem: 20000 },
        { view: "activity", maxCharsPerItem: 20000, afterPosition: -1 },
      ]) {
        const result = (await read(input)).result;
        assert.equal(result.isError, false);
        assert.deepEqual(result.structuredContent, JSON.parse(result.content[0].text));
        assert(!result.content[0].text.includes("fixture-secret"));
      }
      item(
        db,
        "list-b",
        "malformed",
        6,
        "error",
        { failure: { class: "unknown", message: "broken" } },
        "list-completed",
      );
      const malformed = (await read({ itemId: "malformed" })).result;
      assert.equal(malformed.isError, true);
      assert.equal((await read({ itemId: "entry-1" })).result.isError, false);
      db.prepare(
        "DELETE FROM orchestration_v2_projection_turn_items WHERE turn_item_id='malformed'",
      ).run();
      const page = await list({ projectId: " mcp-a ", limit: 1 });
      assert.equal(page.result.structuredContent.total, 3);
      assert.equal(page.result.structuredContent.nextCursor, 1);
      for (const args of [
        { cursor: 1 },
        { cursor: 8 },
        { statuses: ["idle"], includeSubagents: false },
        { statuses: ["completed"], settled: true },
        { allProjects: true, projectId: "missing", titleContains: " LIST." },
        { snoozed: true },
        { snoozed: false, statuses: [] },
        { cursor: null, limit: 400 },
      ])
        await list({ projectId: "mcp-a", ...args });
    } finally {
      db.prepare(
        "DELETE FROM orchestration_v2_projection_turn_items WHERE thread_id='list-b'",
      ).run();
      db.prepare(
        "DELETE FROM orchestration_v2_projection_runs WHERE run_id='list-completed'",
      ).run();
      for (const [id] of fixtures)
        db.prepare("DELETE FROM orchestration_v2_projection_threads WHERE thread_id=?").run(id);
    }
    const first = await project("t3_project_list", { limit: 1 });
    assert.equal(first.result.structuredContent.nextCursor, 1);
    assert(first.result.structuredContent.projects[0].repositoryIdentity);
    await project("t3_project_read", { projectId: "mcp-a" });
    const saved = {
      id: "serve",
      name: "Serve",
      command: "echo ok",
      icon: "play",
      runOnWorktreeCreate: false,
    };
    const patch = async (overrides) => {
      const r = await firstFrame({ base, cookie }, "server.updateSettings", {
        patch: { projectSettingsOverrides: { "mcp-a": overrides } },
      });
      assert.equal(r._tag, "Success", JSON.stringify(r));
    };
    await patch({
      defaultProjectScripts: [saved],
      defaultModelSelection: { instanceId: "codex", model: "gpt-5" },
    });
    const configured = await project("t3_project_read", {
      projectId: " mcp-a ",
    });
    assert.deepEqual(configured.result.structuredContent.scripts, [saved]);
    assert.equal(configured.result.structuredContent.defaultModelSelection.model, "gpt-5");
    db.prepare("UPDATE projection_projects SET project_icon_json=? WHERE project_id='mcp-a'").run(
      JSON.stringify({
        kind: "lucide",
        name: "box",
        color: "red",
        monogramText: "T",
      }),
    );
    await patch({
      providerInstances: { codex: { enabled: false } },
      defaultModelSelection: { instanceId: "codex", model: "gpt-5" },
    });
    const disabled = await project("t3_project_read", { projectId: "mcp-a" });
    assert.equal(disabled.result.structuredContent.defaultModelSelection, null);
    assert.equal(disabled.result.structuredContent.projectIcon.kind, "monogram");
    await patch(null);
    db.prepare(
      "UPDATE projection_projects SET deleted_at=updated_at WHERE project_id='mcp-a'",
    ).run();
    await project("t3_project_read", { projectId: "mcp-a" });
    const shifted = await project("t3_project_list", { cursor: 1, limit: 1 });
    assert.deepEqual(
      shifted.result.structuredContent.projects.map((p) => p.id),
      ["mcp-c"],
    );
    for (const args of [{ limit: 400 }, { cursor: 600 }, { limit: null }])
      await project("t3_project_list", args);
    await modernCall(
      "tools/call",
      { name: "t3_project_list", arguments: { limit: 1 } },
      { "mcp-name": "t3_project_list" },
    );
    await modernCall("tools/call", { name: "t3_project_list" });
  } finally {
    remove();
  }
  const endings = await Promise.all(
    Array.from({ length: 4 }, () =>
      fetch(base + "/mcp", {
        method: "DELETE",
        headers: { ...headers, ...session },
      }).then((r) => r.status),
    ),
  );
  assert.deepEqual(endings.sort(), [204, 404, 404, 404]);
  await call("terminated session", "POST", rpc("ping"), session);
  return records;
}

export async function outsideCall(base, token, name, args, extra = {}) {
  const ns = "io.modelcontextprotocol/";
  const reply = await fetch(base + "/mcp", {
    method: "POST",
    headers: {
      authorization: "Bearer " + token,
      accept: "application/json, text/event-stream",
      "content-type": "application/json",
      "mcp-protocol-version": modern,
      "mcp-method": "tools/call",
      "mcp-name": name,
      ...extra,
    },
    body: JSON.stringify({
      jsonrpc: "2.0",
      id: 1,
      method: "tools/call",
      params: {
        name,
        arguments: args,
        _meta: { [ns + "protocolVersion"]: modern, [ns + "clientCapabilities"]: {} },
      },
    }),
  });
  return (await reply.json()).result;
}

export async function outsideMerge(base, token, fields = {}, extra = {}) {
  const result = await outsideCall(base, token, "pull_request_merge", { expectedHeadSha: "abc1234", ...fields }, extra);
  assert.equal(result.isError, true);
  assert.equal(result.content.length, 1);
  return result.content[0].text;
}
