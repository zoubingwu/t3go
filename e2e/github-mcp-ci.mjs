// Follow a failing GitHub Actions check from a live thread through its rerun.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { readFileSync } from "node:fs";
import { mkdir, mkdtemp, realpath, rm, writeFile } from "node:fs/promises";
import { createServer } from "node:http";
import { join, resolve } from "node:path";
import { firstFrame, until, withServer } from "./server-fixture.mjs";
import { mcpClient, peerProvider } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { actionFixture } from "./github-action-cases.mjs";
import { reviewFixture } from "./github-review-cases.mjs";

function check(name, job, conclusion) {
  return {
    __typename: "CheckRun",
    name,
    conclusion,
    status: "COMPLETED",
    isRequired: false,
    startedAt: "2026-07-01T00:00:00Z",
    completedAt: "2026-07-01T00:01:00Z",
    detailsUrl: "https://github.com/Org/Repo/actions/runs/42/job/" + job,
    checkSuite: {
      workflowRun: { event: "pull_request", runNumber: 1, workflow: { id: "ci", name: "ci" } },
    },
  };
}

async function exercise(binary) {
  const dir = await realpath(await mkdtemp("/tmp/t3-ci-"));
  const repo = join(dir, "repo"),
    socket = join(dir, "gh.sock");
  const calls = [],
    review = reviewFixture();
  const actions = actionFixture();
  const api = createServer(async (req, res) => {
    let body = "";
    for await (const chunk of req) body += chunk;
    const graph = body && JSON.parse(body);
    if (graph?.operationName === "PullRequestHeads") {
      res.setHeader("content-type", "application/json");
      return res.end(
        JSON.stringify({
          data: {
            repository: {
              pullRequests: {
                nodes: [
                  {
                    number: 18,
                    headRefOid: "abcdef1234567890abcdef1234567890abcdef12",
                    isCrossRepository: false,
                    headRepositoryOwner: { __typename: "Organization", login: "Org" },
                  },
                ],
                pageInfo: { hasNextPage: false, endCursor: null },
              },
            },
          },
        }),
      );
    }
    if (
      graph?.operationName === "PullRequestSummary" &&
      actions.respond(res, graph, req.url, req.headers)
    )
      return;
    if (
      review.respond(req, res, graph, ({ pullRequest }) => {
        pullRequest.state = "OPEN";
        pullRequest.headRepositoryOwner = { __typename: "Organization", login: "Org" };
        pullRequest.commits.nodes = [
          {
            commit: {
              statusCheckRollup: {
                contexts: {
                  pageInfo: { hasNextPage: false, endCursor: null },
                  nodes:
                    pullRequest.number === 18
                      ? [check("unit", 103, "SUCCESS")]
                      : [
                          check("build", 101, "FAILURE"),
                          check("lint", 102, "CANCELLED"),
                          check("unit", 103, "SUCCESS"),
                        ],
                },
              },
            },
          },
        ];
      })
    )
      return;
    const path = req.url.toLowerCase();
    const reply = (data, status = 200) => {
      res.writeHead(status, { "content-type": "application/json" });
      res.end(JSON.stringify(data));
    };
    if (path.startsWith("/repos/org/repo/actions/")) {
      calls.push([req.method, path, req.headers.authorization]);
      if (path.endsWith("/logs")) return res.end("starting\ncompiling\nbuild failed\n");
      if (path.includes("/jobs?"))
        return reply({
          total_count: 3,
          jobs: [
            { id: 101, conclusion: "failure" },
            { id: 102, conclusion: "cancelled" },
            { id: 103, conclusion: "success" },
          ],
        });
      if (req.method === "POST") return reply({}, 201);
      if (path.includes("/jobs/")) return reply({ run_id: 42 });
    }
    if (path === "/repos/org/repo")
      return reply({
        full_name: "Org/Repo",
        default_branch: "main",
        owner: { login: "Org" },
        name: "Repo",
      });
    return reply({ data: { viewer: { login: "dev" }, user: { login: "dev" } } });
  });
  try {
    const env = await peerProvider(dir);
    await mkdir(repo);
    execFileSync("git", ["-C", repo, "init", "-q", "-b", "feature"]);
    execFileSync("git", ["-C", repo, "remote", "add", "origin", "https://github.com/Org/Repo.git"]);
    await writeFile(
      join(dir, "bin", "gh"),
      '#!/bin/sh\n[ "$1 $2" = "config get" ] || exit 1\necho "' + socket + '"\n',
      { mode: 0o755 },
    );
    Object.assign(env, {
      GH_TOKEN: "fixture",
      GITHUB_TOKEN: "",
      GH_CONFIG_DIR: dir,
      GIT_CONFIG_GLOBAL: "/dev/null",
      GIT_CONFIG_NOSYSTEM: "1",
      PATH: join(dir, "bin") + ":/usr/bin:/bin",
    });
    api.listen(socket);
    await once(api, "listening");
    await withServer(
      binary,
      dir,
      async (db, _, auth) => {
        async function rpc(tag, args) {
          const r = await firstFrame(auth, tag, args);
          assert.equal(r._tag, "Success", JSON.stringify(r));
          return r.value;
        }
        await rpc("projects.mutate", {
          type: "project.create",
          projectId: "p",
          commandId: "p",
          title: "CI",
          workspaceRoot: repo,
        });
        await rpc("orchestration.launchThread", {
          commandId: "start",
          threadId: "agent",
          projectId: "p",
          title: "CI",
          modelSelection: { instanceId: "codex", model: "fixture" },
          runtimeMode: "auto",
          interactionMode: "default",
          workspaceStrategy: { type: "root" },
          initialMessage: { text: "Check the PR", messageId: "first", attachments: [] },
        });
        await until(
          () =>
            db
              .prepare(
                "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE status='running'",
              )
              .get(),
          "active Codex turn",
        );
        const config = readFileSync(env.T3GO_FIXTURE_LOG, "utf8")
          .trim()
          .split("\n")
          .map(JSON.parse)
          .find(([method]) => method === "thread/start")[1].config["mcp_servers.t3-code"];
        const headers = {
          ...config.http_headers,
          accept: "application/json, text/event-stream",
          "content-type": "application/json",
          "mcp-method": "tools/list",
          "mcp-protocol-version": "2026-07-28",
        };
        const list = await fetch(config.url, {
          method: "POST",
          headers,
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
        const watchTools = list.result.tools.filter((t) =>
          ["watch_pull_request", "unwatch_pull_request"].includes(t.name),
        );
        assert.deepEqual(
          watchTools.map((t) => t.name),
          ["watch_pull_request", "unwatch_pull_request"],
        );
        const catalog = list.result.tools.filter((t) => ["ci_logs", "ci_rerun"].includes(t.name));
        assert.deepEqual(
          catalog.map((tool) => tool.name),
          ["ci_logs", "ci_rerun"],
        );
        const thread = JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='agent'",
            )
            .get().payload_json,
        );
        await rpc("orchestration.dispatchCommand", {
          type: "thread.pull-request.sync",
          commandId: "pr-discovered",
          threadId: "agent",
          projectId: "p",
          snapshotSequence: 0,
          expected: {
            workspaceRoot: repo,
            branch: thread.branch,
            worktreePath: thread.worktreePath,
            linkedPullRequest: thread.linkedPullRequest ?? null,
            branchPullRequest: thread.branchPullRequest ?? null,
          },
          branchPullRequest: {
            projectId: "p",
            number: 17,
            host: "github.com",
            repository: "Org/Repo",
            url: "https://github.com/Org/Repo/pull/17",
          },
        });
        const call = async (name, args = {}) => {
          const response = await outsideCall(
            auth.base,
            config.http_headers.Authorization.slice(7),
            name,
            args,
          );
          assert.equal(response.isError, false, JSON.stringify(response));
          return response.structuredContent;
        };
        const pr = { url: "https://github.com/Org/Repo/pull/17" };
        const watch = await call("watch_pull_request", { ...pr, until: "merged" });
        assert.equal(watch.watching, true);
        assert.equal(watch.wasWatching, false);
        assert.equal((await call("watch_pull_request", pr)).wasWatching, true);
        const unwatch = await call("unwatch_pull_request", pr);
        assert.equal(unwatch.wasWatching, true);
        assert.equal(unwatch.watching, false);
        const logs = await call("ci_logs", { tailLines: 2 });
        assert.equal(logs.number, 17);
        assert.deepEqual(
          logs.checks.map((c) => c.name),
          ["build", "lint"],
        );
        assert.ok(
          logs.checks.every(
            (c) => c.log === "compiling\nbuild failed" && c.truncated && c.detail === null,
          ),
        );
        const rerun = await call("ci_rerun");
        assert.deepEqual(
          rerun.checks,
          ["build", "lint"].map((name) => ({ name, rerun: true, detail: null })),
        );
        assert.deepEqual((await call("ci_rerun", { check: "Build" })).checks, [
          { name: "build", rerun: true, detail: null },
        ]);
        const reader = await mcpClient(auth, "read-only");
        const refused = await outsideCall(auth.base, reader, "ci_rerun", { number: 17 });
        assert.equal(refused.isError, true);
        assert.match(refused.content[0].text, /read-only/);
        assert.deepEqual(
          calls.filter(([method]) => method === "POST"),
          [
            ["POST", "/repos/org/repo/actions/runs/42/rerun-failed-jobs", "Bearer fixture"],
            ["POST", "/repos/org/repo/actions/jobs/101/rerun", "Bearer fixture"],
          ],
        );
        actions.setState({
          summaryFields: {
            commits: { nodes: [{ commit: { statusCheckRollup: { state: "PENDING" } } }] },
          },
        });
        const watched = await call("watch_pull_request", {
          url: "https://github.com/Org/Repo/pull/18",
        });
        assert.equal(watched.checksState, "pending");
        await writeFile(env.T3GO_FIXTURE_GATE, "done");
        const message = await until(
          () =>
            db
              .prepare(
                `SELECT payload_json FROM orchestration_v2_projection_messages
          WHERE thread_id='agent' AND json_extract(payload_json,'$.notification.summary')='#18: checks passed'`,
              )
              .get(),
          "passing CI woke the parent",
        );
        const notice = JSON.parse(message.payload_json);
        assert.equal(notice.notification.outcome, "completed");
        assert.equal(notice.notification.source.pullRequest.number, 18);
        assert.match(notice.text, /All 1 check passed/);

        await until(
          () =>
            readFileSync(env.T3GO_FIXTURE_LOG, "utf8")
              .trim()
              .split("\n")
              .map(JSON.parse)
              .some(
                ([m, p]) =>
                  m === "turn/start" &&
                  p.input?.some((i) => i.text?.includes("All 1 check passed")),
              ),
          "parent provider received CI result",
        );
        console.log("GitHub CI logs, reruns and watch notification matched:", binary);
      },
      env,
    );
  } finally {
    api.closeAllConnections();
    await new Promise((done) => api.close(done));
    await rm(dir, { recursive: true, force: true });
  }
}
for (const binary of process.argv.slice(2)) await exercise(resolve(binary));
