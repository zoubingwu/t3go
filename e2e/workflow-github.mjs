// Exercise the workflow scripting API through MCP and a local GitHub API socket.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { mkdir, mkdtemp, realpath, rm, symlink, writeFile } from "node:fs/promises";
import http from "node:http";
import { setTimeout as delay } from "node:timers/promises";
import { DatabaseSync } from "node:sqlite";
import { join, resolve } from "node:path";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { firstFrame, until, withServer } from "./server-fixture.mjs";
import { reviewFixture } from "./github-review-cases.mjs";
import { actionFixture } from "./github-action-cases.mjs";
import { listResponse } from "./github-list-cases.mjs";

import { issueFixture, issueListCases } from "./github-issue-list-cases.mjs";

import { issueWriteResponse } from "./github-issue-write-cases.mjs";

import { issueMcpCases } from "./github-issue-mcp-cases.mjs";

const issues = issueFixture();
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
  GH_HOST: "github.enterprise.invalid",
  GH_ENTERPRISE_TOKEN: "enterprise",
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
let closeWaits = false;
const watches = [
  [801, "checks", "passing"],
  [802, "checks", "failing"],
  [803, "checks", "pending"],
  [804, "checks", "none"],
  [805, "merged", "passing"],
  [806, "closed", "passing"],
  [807, "checks", "none"],
];
function watchDetail(repo) {
  const pr = repo.pullRequest;
  if (!pr || !watches.some(([number]) => number === pr.number)) return;
  pr.state = pr.number === 807 || closeWaits ? "CLOSED" : "OPEN";
  let states = [];
  if ([801, 805, 806].includes(pr.number))
    states = [
      ["SUCCESS", true],
      ["PENDING", false],
    ];
  if (pr.number === 802)
    states = [
      ["FAILURE", true],
      ["SUCCESS", false],
    ];
  if (pr.number === 803)
    states = [
      ["FAILURE", true],
      ["PENDING", true],
    ];
  const nodes = states.map(([state, isRequired], i) => ({
    __typename: "StatusContext",
    context: "job" + i,
    state,
    isRequired,
    targetUrl: null,
    createdAt: "2025-01-03T12:00:00Z",
    description: null,
  }));
  pr.commits = {
    nodes: [
      {
        commit: {
          statusCheckRollup: {
            contexts: { nodes, pageInfo: { hasNextPage: false, endCursor: null } },
          },
        },
      },
    ],
  };
}
const api = http.createServer(async (req, res) => {
  let raw = "";
  for await (const b of req) raw += b;
  if (issueWriteResponse(req, res, raw && JSON.parse(raw), issues.calls)) return;
  let reply;
  if (req.url === "/user") reply = { login: "personal", id: 1 };
  else if (req.url === "/graphql" || req.url === "/api/graphql") {
    const json = JSON.parse(raw),
      { operationName, variables } = json;
    if (["AddComment", "ClosePullRequest"].includes(operationName))
      writes.push([operationName, variables]);
    if (
      issues.respond(req, res, json) ||
      actions.respond(res, json, req.url, req.headers) ||
      review.respond(req, res, json, watchDetail)
    )
      return;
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
T3.workflow("issue-steps",{version:1,payload:Schema.String},mode=>Effect.gen(function*(){
 const direct={projectId:"local",tracker:"github",scope:"Org/Repo",key:"70"};
 const url={project:"local",url:"https://github.com/oRg/REPO/issues/070#fragment"};
 const step=(id,fx)=>T3.step(id,{returns:Schema.Json},fx.pipe(Effect.catchTag("WorkflowForgeError",e=>Effect.succeed({error:e.reason}))));
 if(mode==="wrong link")return yield* step("bad link",T3.issues.read({...url,url:"https://github.com/Org/Repo/pull/3"}));
 if(mode==="missing host")return yield* step("missing",T3.issues.read({...url,url:"https://github.elsewhere.invalid/Org/Repo/issues/3"}));
 if(mode==="foreign")return yield* step("foreign",T3.issues.comment({...url,url:"https://github.com/Other/Org/issues/2"},"test"));
 if(mode==="missing project")return yield* step("create",T3.issues.create({project:"missing",title:"Bug"}));
 const created=yield* step("file",T3.issues.create({project:"local",title:"New issue"}));
 const read=yield* step("inspect",T3.issues.read(url));
 const comment=yield* step("discuss",T3.issues.comment(direct,"from workflow").pipe(Effect.map(v=>v===undefined)));
 const changed=yield* step("close",T3.issues.setState({...direct,host:"github.com",title:"Closed by workflow"},"Completed").pipe(Effect.map(v=>v===undefined)));
 return {created,read,comment,changed};
}));
T3.workflow("issue-list",{version:1,payload:Schema.Json},q=>T3.step("issues",{returns:Schema.Json},
 T3.issues.list(q).pipe(Effect.catchTag("WorkflowForgeError",e=>Effect.succeed({error:e.reason})))));
T3.workflow("new-issue",{version:1,payload:Schema.Struct({key:Schema.String,state:Schema.Json}),triggers:[T3.issues.opened({project:"local",labels:["z","a"],query:"trigger-filter"})]},issue=>Effect.succeed(issue));
T3.workflow("pr-watch",{version:1,payload:Schema.Json},({number,until})=>Effect.map(T3.pullRequests.wait("review",{...ref,number},{until}),Option.getOrThrow));
T3.workflow("new-pr",{version:1,payload:Schema.Struct({number:Schema.Literals([901,903,904,905]),url:Schema.String}),triggers:[T3.pullRequests.opened({project:"local"})]},pr=>Effect.succeed(pr.number));
T3.workflow("pr-list",{version:1,payload:Schema.Json},q=>T3.step("list",{returns:Schema.Json},
 T3.pullRequests.list(q).pipe(Effect.map(rows=>rows.map(({observedAt,...row})=>({...row,observed:typeof observedAt==="number"}))),
 Effect.catchTag("WorkflowForgeError",e=>Effect.succeed({error:e.reason})))));
`;
async function exercise(binary, restart, dir) {
  newAtCursor = false;
  closeWaits = false;
  const watching = new Map();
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
      for (const [label, input] of Object.entries({
        default: { project: "local" },
        path: { project: repo + "/", state: "all", sort: "created", labels: ["bug"] },
        denied: { project: "local", query: "denied" },
        missing: { project: "unknown" },
      })) {
        const { run } = await tool({
          action: "start",
          workflow: "issue-list",
          idempotencyKey: label,
          input,
        });
        await until(
          () =>
            db
              .prepare("SELECT 1 FROM workflow_runs WHERE run_id=? AND ended_at IS NOT NULL")
              .get(run.runId),
          "issue list " + label,
        );
        seen["issue list " + label] = (await tool({ action: "read", runId: run.runId })).run.result;
      }
      assert.equal(seen["issue list default"].length, 2);
      assert.ok(seen["issue list denied"].error);
      for (const mode of ["all", "wrong link", "missing host", "foreign", "missing project"]) {
        const { run } = await tool({
          action: "start",
          workflow: "issue-steps",
          idempotencyKey: mode,
          input: mode,
        });
        await until(() => {
          const row = db
            .prepare("SELECT status,detail FROM workflow_runs WHERE run_id=?")
            .get(run.runId);
          assert.notEqual(row.status, "paused", row.detail);
          return row.status === "completed";
        }, "issue steps " + mode);
        const detail = (await firstFrame(auth, "workflows.get", { runId: run.runId })).value;
        if (mode === "all") {
          assert.equal(detail.run.result.created.key, "42", JSON.stringify(detail.run.result));
          assert.equal(detail.run.result.read.title, "Detail 70");
          assert.equal(detail.run.result.comment, true);
          assert.equal(detail.run.result.changed, true);
        } else assert.ok(detail.run.result.error);
        seen["issue steps " + mode] = [detail.run.result, detail.references];
      }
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
      for (const [number, untilState] of watches) {
        const { run } = await tool({
          action: "start",
          workflow: "pr-watch",
          idempotencyKey: String(number),
          input: { number, until: untilState },
        });
        watching.set(number, run.runId);
        await until(
          () =>
            db
              .prepare(
                "SELECT 1 FROM workflow_waits WHERE run_id=? UNION ALL SELECT 1 FROM workflow_runs WHERE run_id=? AND ended_at IS NOT NULL",
              )
              .get(run.runId, run.runId),
          "register watch " + number,
        );
      }
      seen.issueTrigger = (
        await until(
          () =>
            db
              .prepare(
                "SELECT trigger_id FROM workflow_triggers WHERE trigger_id LIKE 'new-issue/%'",
              )
              .get(),
          "issue trigger",
        )
      ).trigger_id;
      assert.equal(
        db.prepare("SELECT count(*) n FROM workflow_runs WHERE workflow='new-issue'").get().n,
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
  db.prepare("UPDATE workflow_triggers SET next_at=? WHERE trigger_id=?").run(
    "2025-01-03T01:00:00.000Z",
    seen.issueTrigger,
  );
  db.close();
  for (const [server, n, label] of [
    [restart, 2, "resume"],
    [binary, 3, "same timestamp"],
  ]) {
    newAtCursor = n === 3;
    closeWaits = n === 3;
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
        for (const [number, , checks] of watches) {
          const id = watching.get(number);
          const done = closeWaits || [801, 802, 807].includes(number);
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM workflow_runs r JOIN workflow_run_references f USING(run_id) WHERE r.run_id=? AND r.status=? AND f.state=?",
                )
                .get(
                  id,
                  done ? "completed" : "waiting",
                  (closeWaits && ![801, 802].includes(number)) || number === 807
                    ? "closed"
                    : "open",
                ),
            "read watch " + number + " " + label,
          ).catch(async (e) => {
            console.error(
              server,
              (await firstFrame(auth, "workflows.get", { runId: id })).value,
              db.prepare("SELECT watch_json FROM workflow_waits WHERE run_id=?").get(id),
            );
            throw e;
          });
          const detail = (await firstFrame(auth, "workflows.get", { runId: id })).value;
          if (done) assert.equal(detail.run.result.checks, checks);
          seen[label + " watch " + number] = [
            detail.run.status,
            detail.run.result,
            detail.references,
          ];
        }
        await until(
          () =>
            db
              .prepare(
                "SELECT count(*) n FROM workflow_runs WHERE workflow='new-issue' AND status='completed'",
              )
              .get().n === 1,
          "opened issue",
        );
        const issue = db
          .prepare("SELECT run_id,idempotency_key FROM workflow_runs WHERE workflow='new-issue'")
          .get();
        const detail = (await firstFrame(auth, "workflows.get", { runId: issue.run_id })).value;
        assert.equal(detail.references[0].kind, "issue");
        assert.equal(detail.run.result.key, "14");
        const triggerQuery = issues.calls.findLast(
          ([op, vars]) => op === "IssueSearchWithStatus" && vars.q.includes("trigger-filter"),
        )?.[1];
        assert.ok(triggerQuery?.q.includes('label:"z" label:"a"'), JSON.stringify(triggerQuery));
        seen[label + " opened issue"] = [
          detail.run.result,
          detail.references,
          issue.idempotency_key,
          issue.run_id,
          triggerQuery,
        ];
        seen[label + " cursor"] = db
          .prepare("SELECT next_at FROM workflow_triggers WHERE trigger_id=?")
          .get(seen.initial).next_at;
      },
      env,
    );
  }
  return seen;
}
async function grace(binary, dir) {
  await mkdir(join(dir, "workflows"), { recursive: true });
  await mkdir(join(dir, "userdata"));
  await writeFile(join(dir, "userdata/settings.json"), '{"workflowsEnabled":true}');
  await writeFile(join(dir, "workflows/watch.mjs"), source);
  return withServer(
    binary,
    dir,
    async (db, _, auth) => {
      const now = new Date().toISOString();
      db.prepare(
        "INSERT INTO projection_projects(project_id,title,workspace_root,scripts_json,tracked_folders_json,created_at,updated_at) VALUES('local','Demo',?,'[]','[]',?,?)",
      ).run(repo, now, now);
      const token = await mcpClient(auth, "full-access");
      const r = await outsideCall(auth.base, token, "t3_workflow", {
        action: "start",
        workflow: "pr-watch",
        idempotencyKey: "grace",
        input: { number: 804, until: "checks" },
      });
      const id = r.structuredContent.run.runId;
      const first = await until(
        () =>
          db.prepare("SELECT noted_at FROM workflow_run_references WHERE run_id=?").get(id)
            ?.noted_at,
        "first empty check list",
      );
      const started = Date.parse(first);
      for (;;) {
        const row = db
          .prepare("SELECT ended_at,status,detail FROM workflow_runs WHERE run_id=?")
          .get(id);
        assert.notEqual(row.status, "paused", row.detail);
        if (row.ended_at) {
          const elapsed = Date.parse(row.ended_at) - started;
          // The sweep takes its time before the host read which recorded first.
          assert.ok(elapsed >= 118000 && elapsed < 180000, "no checks for " + elapsed + "ms");
          return (await firstFrame(auth, "workflows.get", { runId: id })).value.run.result;
        }
        assert.ok(Date.now() - started < 180000, "wait for empty checks did not end");
        await delay(200);
      }
    },
    env,
  );
}
try {
  if (process.argv.includes("--issue-mcp")) {
    const reference = await issueMcpCases(
      official,
      join(root, "official"),
      repo,
      env,
      issues.calls,
    );
    const native = await issueMcpCases(go, join(root, "go"), repo, env, issues.calls);
    for (const key of Object.keys(reference)) assert.deepEqual(native[key], reference[key], key);
    console.log(Object.keys(reference).length + " GitHub Issue MCP comparisons passed");
  } else if (process.argv.includes("--issues")) {
    async function list(binary, dir) {
      await mkdir(dir);
      return withServer(
        binary,
        dir,
        (db, _, auth) => issueListCases(db, auth, repo, issues.calls),
        env,
      );
    }
    const reference = await list(official, join(root, "official"));
    const native = await list(go, join(root, "go"));
    for (const key of Object.keys(reference)) assert.deepEqual(native[key], reference[key], key);
    console.log(Object.keys(reference).length + " GitHub Issue RPC comparisons passed");
  } else if (process.argv.includes("--grace")) {
    const [release, rewritten] = await Promise.all([
      grace(official, join(root, "official")),
      grace(go, join(root, "go")),
    ]);
    assert.equal(release.checks, "none");
    assert.deepEqual(rewritten, release);
    console.log("Two-minute empty-check wait matched");
  } else {
    const reference = await exercise(official, official, join(root, "reference"));
    assert.deepEqual(await exercise(go, go, join(root, "go")), reference);
    assert.deepEqual(await exercise(official, go, join(root, "takeover")), reference);
    console.log(Object.keys(reference).length + " GitHub workflow comparisons passed");
  }
} finally {
  api.close();
  await once(api, "close");
  await rm(root, { force: true, recursive: true });
}
