// Exercise the workflow scripting API through MCP and a local GitHub API socket.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { mkdir, mkdtemp, realpath, rm, symlink, writeFile } from "node:fs/promises";
import http from "node:http";
import { DatabaseSync } from "node:sqlite";
import { join, resolve } from "node:path";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { firstFrame, until, withServer } from "./server-fixture.mjs";
import { reviewFixture } from "./github-review-cases.mjs";
import { actionFixture } from "./github-action-cases.mjs";
import { listResponse } from "./github-list-cases.mjs";

const [official, go] = process.argv.slice(2).map((p) => resolve(p));
const root = await realpath(await mkdtemp("/tmp/t3-wf-pr-"));
const repo = join(root, "repo");
await mkdir(repo);
execFileSync("git", ["init", "-q", repo]);
execFileSync("git", ["-C", repo, "remote", "add", "origin", "https://github.com/Org/Repo.git"]);
await symlink(process.execPath, join(root, "node"));
const env = {
  PATH: root + ":/usr/bin:/bin",
  GH_CONFIG_DIR: root,
  GH_TOKEN: "personal",
  GITHUB_TOKEN: "",
  GIT_CONFIG_GLOBAL: "/dev/null",
  GIT_CONFIG_NOSYSTEM: "1",
  SHELL: join(root, "shell"),
};
await writeFile(
  env.SHELL,
  '#!/bin/sh\necho __T3CODE_ENV_PATH_START__; echo "' +
    env.PATH +
    '"; echo __T3CODE_ENV_PATH_END__\n',
  { mode: 0o755 },
);
await writeFile(
  join(root, "gh"),
  '#!/bin/sh\nif [ "$1 $2" = "config get" ]; then echo "' + root + '/gh.sock"; else exit 1; fi\n',
  { mode: 0o755 },
);
let newAtCursor = false;
const review = reviewFixture(),
  actions = actionFixture(),
  writes = [];
actions.setState({ permission: "WRITE", auto: true, update: true, queue: false, status: "CLEAN" });
const api = http.createServer(async (req, res) => {
  let raw = "";
  for await (const b of req) raw += b;
  let reply;
  if (req.url === "/user") reply = { login: "personal", id: 1 };
  else if (req.url === "/graphql") {
    const json = JSON.parse(raw),
      { operationName, variables } = json;
    if (["AddComment", "ClosePullRequest"].includes(operationName))
      writes.push([operationName, variables]);
    if (actions.respond(res, json, req.url, req.headers) || review.respond(req, res, json)) return;
    if (operationName === "PullRequestNodeId")
      reply = { data: { repository: { pullRequest: { id: "node-" + variables.number } } } };
    if (operationName === "AddComment")
      reply = { data: { addComment: { clientMutationId: null } } };
    if (
      ["PullRequestSearch", "PullRequestList", "PullRequestStackMembership"].includes(operationName)
    )
      reply = listResponse(operationName, variables, "", res);
  }
  const nodes = reply?.data?.search?.nodes ?? reply?.data?.repository?.pullRequests?.nodes;
  if (nodes) {
    for (const row of nodes) {
      if (row.number === 901) row.createdAt = "2025-01-02T12:00:00Z";
      if (row.number === 904) row.createdAt = "2025-01-04T12:00:00Z";
    }
    if (newAtCursor && nodes.length === 4) {
      const last = nodes.find((row) => row.number === 904);
      if (last) nodes.push({ ...last, number: 905, url: last.url.replace(/904$/, "905") });
    }
  }
  if (!reply) {
    res.statusCode = 404;
    reply = { message: "unused" };
  }
  res.setHeader(
    "content-type",
    req.url === "/graphql" ? "application/graphql-response+json" : "application/json",
  );
  res.end(JSON.stringify(reply));
});
api.listen(join(root, "gh.sock"));
await once(api, "listening");
const source = `
const ref={projectId:"local",host:"github.com",repository:"Org/Repo",number:710};
T3.workflow("pr-steps",{version:1,payload:Schema.String},mode=>Effect.gen(function*(){
 const address={project:"local",url:"https://github.com/Org/Repo/pull/710"};
 const step=(name,code)=>T3.step(name,{returns:Schema.Json},code.pipe(Effect.catchTag("WorkflowForgeError",e=>Effect.succeed({error:e.reason}))));
 if(mode==="bad url")return yield* step("bad",T3.pullRequests.read({...address,url:"https://github.com/Org/Repo/issues/22"}));
 if(mode==="missing folder")return yield* step("folder",T3.pullRequests.comment({...address,project:"/t3go-missing-project-702"},"unused"));
 if(mode==="denied")return yield* step("denied",T3.pullRequests.act(ref,"close"));
 yield* T3.subject(ref);
 const info=yield* step("read twice",Effect.gen(function*(){
   yield* T3.pullRequests.read(ref);
   const {observedAt,...read}=yield* T3.pullRequests.read(address);
   return {...read,observed:Number.isSafeInteger(observedAt)};
 }));
 const posted=yield* step("discuss",T3.pullRequests.comment(address,"workflow comment").pipe(Effect.map(v=>v===undefined)));
 const acted=yield* step("close",T3.pullRequests.act({...ref,title:"Reviewed"},"close").pipe(Effect.map(v=>v===undefined)));
 return {info,posted,acted};
}));
T3.workflow("new-pr",{version:1,payload:Schema.Struct({number:Schema.Literals([901,903,904,905]),url:Schema.String}),triggers:[T3.pullRequests.opened({project:"local"})]},pr=>Effect.succeed(pr.number));
T3.workflow("pr-list",{version:1,payload:Schema.Json},q=>T3.step("list",{returns:Schema.Json},
 T3.pullRequests.list(q).pipe(Effect.map(rows=>rows.map(({observedAt,...row})=>({...row,observed:typeof observedAt==="number"}))),
 Effect.catchTag("WorkflowForgeError",e=>Effect.succeed({error:e.reason})))));
`;
async function exercise(binary, restart, dir) {
  newAtCursor = false;
  await mkdir(join(dir, "workflows"), { recursive: true });
  await mkdir(join(dir, "userdata"));
  await writeFile(join(dir, "userdata/settings.json"), '{"workflowsEnabled":true}');
  await writeFile(join(dir, "workflows/pr-list.mjs"), source);
  const seen = await withServer(
    binary,
    dir,
    async (db, _, auth) => {
      const at = new Date().toISOString();
      db.prepare(
        "INSERT INTO projection_projects(project_id,title,workspace_root,scripts_json,tracked_folders_json,created_at,updated_at) VALUES('local','Demo',?,'[]','[]',?,?)",
      ).run(repo, at, at);
      const token = await mcpClient(auth, "full-access");
      async function tool(args) {
        const r = await outsideCall(auth.base, token, "t3_workflow", args);
        assert.ok(!r.isError, JSON.stringify(r));
        return r.structuredContent;
      }
      const seen = {};
      for (const [label, input] of Object.entries({
        byID: { project: "local", limit: 2 },
        byPath: { project: repo + "/", limit: 2 },
        empty: { project: "missing" },
        unregistered: { project: root },
        noDirectory: { project: root + "/absent" },
        filtered: { project: "local", query: "empty" },
        denied: { project: "local", query: "denied" },
      })) {
        const { run } = await tool({
          action: "start",
          workflow: "pr-list",
          idempotencyKey: label,
          input,
        });
        await until(() => {
          const r = db
            .prepare("SELECT status,detail FROM workflow_runs WHERE run_id=?")
            .get(run.runId);
          assert.notEqual(r?.status, "paused", r?.detail);
          return r?.status === "completed";
        }, label);
        seen[label] = (await tool({ action: "read", runId: run.runId })).run.result;
      }
      assert.equal(seen.byID.length, 2, JSON.stringify(seen));
      assert.deepEqual(seen.byID, seen.byPath);
      for (const mode of ["bad url", "missing folder", "success", "denied"]) {
        actions.setState({
          permission: mode === "denied" ? "READ" : "WRITE",
          auto: true,
          update: mode !== "denied",
          queue: false,
          status: "CLEAN",
        });
        writes.length = 0;
        const { run } = await tool({
          action: "start",
          workflow: "pr-steps",
          idempotencyKey: mode,
          input: mode,
        });
        await until(() => {
          const r = db
            .prepare("SELECT status,detail FROM workflow_runs WHERE run_id=?")
            .get(run.runId);
          assert.notEqual(r.status, "paused", r.detail);
          return r.status === "completed";
        }, mode);
        const r = (await firstFrame(auth, "workflows.get", { runId: run.runId })).value;
        if (mode === "success") {
          assert.equal(r.run.result.info.title, "Change", JSON.stringify(r.run.result));
          assert.deepEqual([r.run.result.posted, r.run.result.acted], [true, true]);
          assert.deepEqual(r.references[0].steps, ["read twice", "discuss", "close"]);
          assert.deepEqual(
            writes.map(([op]) => op),
            ["AddComment", "ClosePullRequest"],
          );
        }
        seen["steps " + mode] = [r.run.result, r.run.subject, r.references, [...writes]];
      }
      const mark = await until(
        () =>
          db
            .prepare(
              "SELECT trigger_id,next_at FROM workflow_triggers WHERE trigger_id LIKE 'new-pr/%'",
            )
            .get(),
        "initial PR cursor",
      );
      assert.ok(Math.abs(Date.parse(mark.next_at) - Date.now()) < 30000);
      assert.equal(
        db.prepare("SELECT count(*) n FROM workflow_runs WHERE workflow='new-pr'").get().n,
        0,
      );
      seen.initial = mark.trigger_id;
      return seen;
    },
    env,
  );
  // Resume from a saved cursor at an item's creation instant.
  const db = new DatabaseSync(join(dir, "userdata/statev2.sqlite"));
  db.prepare("UPDATE workflow_triggers SET next_at=? WHERE trigger_id=?").run(
    "2025-01-03T12:00:00.000Z",
    seen.initial,
  );
  db.close();
  for (const [server, n, label] of [
    [restart, 2, "resume"],
    [binary, 3, "same timestamp"],
  ]) {
    newAtCursor = n === 3;
    await withServer(
      server,
      dir,
      async (db, _, auth) => {
        await until(
          () =>
            db
              .prepare(
                "SELECT count(*) n FROM workflow_runs WHERE workflow='new-pr' AND status='completed'",
              )
              .get().n === n,
          label,
        );
        const rows = db
          .prepare(
            "SELECT run_id,idempotency_key FROM workflow_runs WHERE workflow='new-pr' ORDER BY rowid",
          )
          .all();
        seen[label] = [];
        for (const row of rows) {
          const r = await firstFrame(auth, "workflows.get", { runId: row.run_id });
          assert.equal(r._tag, "Success", JSON.stringify(r));
          const { run, references } = r.value;
          assert.equal(references.length, 1);
          seen[label].push([run.result, run.runId, row.idempotency_key, references]);
        }
        seen[label + " cursor"] = db
          .prepare("SELECT next_at FROM workflow_triggers WHERE trigger_id=?")
          .get(seen.initial).next_at;
      },
      env,
    );
  }
  return seen;
}
try {
  const reference = await exercise(official, official, join(root, "reference"));
  assert.deepEqual(await exercise(go, go, join(root, "go")), reference);
  assert.deepEqual(await exercise(official, go, join(root, "takeover")), reference);
  console.log(
    Object.keys(reference).length + " workflow GitHub PR listing and trigger comparisons passed",
  );
} finally {
  api.close();
  await once(api, "close");
  await rm(root, { force: true, recursive: true });
}
