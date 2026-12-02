// Exercise the workflow scripting API through MCP and a local GitHub API socket.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { mkdir, mkdtemp, realpath, rm, symlink, writeFile } from "node:fs/promises";
import http from "node:http";
import { join, resolve } from "node:path";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { until, withServer } from "./server-fixture.mjs";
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
const api = http.createServer(async (req, res) => {
  let raw = "";
  for await (const b of req) raw += b;
  let reply;
  if (req.url === "/user") reply = { login: "personal", id: 1 };
  else if (req.url === "/graphql") {
    const { operationName, variables } = JSON.parse(raw);
    if (
      ["PullRequestSearch", "PullRequestList", "PullRequestStackMembership"].includes(operationName)
    )
      reply = listResponse(operationName, variables, "", res);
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
T3.workflow("pr-list",{version:1,payload:Schema.Json},q=>T3.step("list",{returns:Schema.Json},
 T3.pullRequests.list(q).pipe(Effect.map(rows=>rows.map(({observedAt,...row})=>({...row,observed:typeof observedAt==="number"}))),
 Effect.catchTag("WorkflowForgeError",e=>Effect.succeed({error:e.reason})))));
`;
async function exercise(binary, dir) {
  await mkdir(join(dir, "workflows"), { recursive: true });
  await mkdir(join(dir, "userdata"));
  await writeFile(join(dir, "userdata/settings.json"), '{"workflowsEnabled":true}');
  await writeFile(join(dir, "workflows/pr-list.mjs"), source);
  return withServer(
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
      return seen;
    },
    env,
  );
}
try {
  const reference = await exercise(official, join(root, "reference"));
  assert.deepEqual(await exercise(go, join(root, "go")), reference);
  console.log(Object.keys(reference).length + " workflow GitHub PR listing comparisons passed");
} finally {
  api.close();
  await once(api, "close");
  await rm(root, { force: true, recursive: true });
}
