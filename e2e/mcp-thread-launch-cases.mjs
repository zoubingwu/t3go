import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";

export async function threadLaunchCases(db, auth, repo) {
  const full = await mcpClient(auth, "full-access"),
    read = await mcpClient(auth, "read-only");
  const model = { instanceId: "codex", model: "fixture" },
    base = { projectId: "p", title: "Launch", modelSelection: model };
  const seen = {};
  async function call(label, args, fail = false, token = full) {
    const reply = await outsideCall(auth.base, token, "t3_thread_launch", args);
    assert.equal(reply?.isError, fail, label + " " + JSON.stringify(reply));
    if (fail) {
      seen[label] = reply.content[0].text.replaceAll(repo, "<repo>");
      return;
    }
    const r = reply.structuredContent;
    assert(r.threadId.startsWith("mcp:"));
    assert.equal(typeof r.link, "string");
    const t = JSON.parse(
      db
        .prepare("SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?")
        .get(r.threadId).payload_json,
    );
    if (args.scratch) {
      assert.match(r.projectId, /^[a-f0-9-]{36}$/);
      assert.equal(
        db.prepare("SELECT title FROM projection_projects WHERE project_id=?").get(r.projectId)
          .title,
        "No project",
      );
    }
    assert.equal(t.projectId, r.projectId);
    seen[label] = [
      Object.keys(r),
      args.scratch ? "scratch" : r.projectId,
      r.modelSelection,
      !!r.runId,
      t.createdBy,
      t.creationSource,
      t.title,
      t.titleRenamed ?? null,
      t.runtimeMode,
      t.interactionMode,
      t.linkOrigin ?? null,
      t.delegatedFrom ?? null,
      t.workflowRun ?? null,
    ];
    return r;
  }
  await call("read only", base, true, read);
  await call("project required", { title: "x" }, true);
  await call("unknown project", { ...base, projectId: "missing" }, true);
  await call("no selected model", { projectId: "p", title: "x" }, true);
  await call("empty model catalogue", {
    ...base,
    modelSelection: { ...model, model: "not-in-catalogue" },
  });
  await call(
    "duplicate options",
    {
      ...base,
      modelSelection: {
        ...model,
        options: [
          { id: "x", value: "1" },
          { id: "x", value: "2" },
        ],
      },
    },
    true,
  );
  const limited = await mcpClient(auth, "approval-required");
  await call("child mode ceiling", { ...base, runtimeMode: "auto" }, true, limited);
  await call(
    "agent mode option ceiling",
    { ...base, modelSelection: { ...model, options: [{ id: "_t3/session-mode", value: "x" }] } },
    true,
    limited,
  );
  await call("scratch conflict", { ...base, scratch: true }, true);
  await call("title needs seed", { ...base, generateTitle: true }, true);
  await call("schema needs prompt", { ...base, outputSchema: { type: "object" } }, true);
  await call(
    "unusable schema",
    { ...base, message: "result", outputSchema: { pattern: "^a$" } },
    true,
  );
  await call(
    "worktree outside project",
    { ...base, workspaceStrategy: { type: "existing_worktree", worktreePath: repo + "/other" } },
    true,
  );
  await call(
    "worktree on plain folder",
    { ...base, workspaceStrategy: { type: "worktree", baseRef: "main" } },
    true,
  );
  const seed = { ...base, clientRequestId: "\u5e42\u7b49", runtimeMode: "auto", interactionMode: "plan" };
  const a = await call("seed", seed);
  const session = JSON.parse(Buffer.from(full.split(".")[0], "base64url")).sid;
  const digest = createHash("sha256")
    .update(JSON.stringify(["client:" + session, seed.clientRequestId]))
    .digest("hex");
  assert.equal(a.threadId, "mcp:launch:" + digest);
  const b = await call("replay", {
    ...seed,
    title: "Renamed",
    modelSelection: { ...model, model: "not-in-catalogue" },
  });
  assert.equal(b.threadId, a.threadId);
  await call("key wrong project", { ...seed, projectId: "missing" }, true);
  const [one, two] = await Promise.all([
    call("concurrent one", { ...base, clientRequestId: "race" }),
    call("concurrent two", { ...base, clientRequestId: "race" }),
  ]);
  assert.equal(one.threadId, two.threadId);
  await call("ignored origins", {
    ...base,
    delegatedFrom: { environmentId: "foreign", threadId: "parent", title: "peer" },
  });
  await call("scratch", { title: "Scratch", scratch: true, modelSelection: model });
  const update = await outsideCall(auth.base, full, "t3_project_update", {
    projectId: "p",
    defaultModelSelection: model,
  });
  assert.equal(update.isError, false, update.content[0].text);
  const inherited = await call("saved project default", { projectId: "p", title: "Default" });
  assert.deepEqual(inherited.modelSelection, model);
  const other = await call(
    "separate caller retry namespace",
    seed,
    false,
    await mcpClient(auth, "full-access"),
  );
  assert.notEqual(other.threadId, a.threadId);
  const schema = { type: "object", properties: { ok: { type: "boolean" } } };
  const initial = await call("structured initial prompt", {
    ...base,
    message: "return report",
    outputSchema: schema,
  });
  assert(initial.runId);
  const row = (table, column, value) =>
    JSON.parse(
      db
        .prepare(
          "SELECT payload_json FROM orchestration_v2_projection_" +
            table +
            " WHERE " +
            column +
            "=?",
        )
        .get(value).payload_json,
    );
  assert.deepEqual(row("runs", "run_id", initial.runId).outputSchema, schema);
  const message = row("messages", "message_id", initial.threadId);
  seen["initial message origin"] = [
    message.text,
    message.createdBy,
    message.creationSource,
    message.senderThreadId ?? null,
  ];
  return seen;
}
