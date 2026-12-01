// Exercise the MCP URL and credential actually delivered to a running Codex thread.
import { linkToolNames, threadPullLinkCases } from "./github-mcp-link-tools.mjs";
import { threadPullPages } from "./github-mcp-thread-pulls.mjs";
import { mcpReviewCases } from "./github-mcp-review.mjs";
import { mcpRespondCases } from "./github-mcp-respond.mjs";
import { mcpUpdateCases } from "./github-mcp-update.mjs";
import { mcpReadCases } from "./github-mcp-read.mjs";
import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { mkdir, readFile, rename, writeFile } from "node:fs/promises";
import { setTimeout as delay } from "node:timers/promises";
import { firstFrame, until, withServer } from "./server-fixture.mjs";

export async function threadMergeCases(binary, root, repo, env, actions, calls, seen, setReadScenario, fault, createPull) {
  const base = root + "/merge-server",
    log = root + "/mcp-frames",
    gate = root + "/finish-turn";
  await mkdir(base);
  await writeFile(
    root + "/codex",
    "#!" +
      process.execPath +
      "\n" +
      (await readFile(new URL("./fixtures/codex-attachments.mjs", import.meta.url), "utf8")),
    { mode: 0o755 },
  );
  const environment = {
    ...env,
    GIT_ALLOW_PROTOCOL: "file",
    GIT_TERMINAL_PROMPT: "0",
    CODEX_HOME: base + "/codex",
    T3GO_FIXTURE_PARAMS: "1",
    T3GO_FIXTURE_REJECT_THREAD: "failed-attach",
    T3GO_FIXTURE_MCP_CONFIG: JSON.stringify({
      example: { command: "nothing" },
      "dotted.server": { command: "excluded" },
      remote: { url: "http://localhost" },
    }),
    T3GO_FIXTURE_LOG: log,
    T3GO_FIXTURE_GATE: gate,
    T3GO_FIXTURE_NEXT_GATE: gate + "-second",
  };
  const ns = "io.modelcontextprotocol/";
  let credential;
  const request = async (name, args, options = {}) => {
    const method = name ? "tools/call" : "tools/list";
    const resp = await fetch(credential.url, {
      method: "POST",
      headers: {
        ...credential.http_headers,
        "content-type": "application/json",
        accept: "application/json, text/event-stream",
        "mcp-protocol-version": "2026-07-28",
        "mcp-method": method,
        ...(name ? { "mcp-name": name } : {}),
      },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        method,
        params: {
          ...(name ? { name, arguments: args } : {}),
          ...(options.requestState ? {requestState:options.requestState,inputResponses:options.inputResponses}:{}),
          _meta: { [ns + "protocolVersion"]: "2026-07-28", [ns + "clientCapabilities"]: options.capabilities ?? {} },
        },
      }),
    });
    const data = await resp.json();
    if (resp.status !== 200) return { status: resp.status, data };
    delete data.result?._meta;
    return data.result ?? { error: data.error };
  };
  try {
    await withServer(
      binary,
      base,
      async (db, _get, session) => {
        const project = await firstFrame(session, "projects.mutate", {
          type: "project.create",
          projectId: "work",
          commandId: "make",
          title: "PR",
          workspaceRoot: repo,
        });
        assert.equal(project._tag, "Success");
        const launch = await firstFrame(session, "orchestration.launchThread", {
          commandId: "start",
          threadId: "agent",
          projectId: "work",
          title: "Merge",
          modelSelection: { instanceId: "codex", model: "fixture" },
          runtimeMode: "auto",
          interactionMode: "default",
          workspaceStrategy: { type: "root" },
          initialMessage: { text: "work", messageId: "first", attachments: [] },
        });
        assert.equal(launch._tag, "Success", JSON.stringify(launch));
        const config = await until(() => {
          if (!existsSync(log)) return;
          const frames = readFileSync(log, "utf8")
            .trim()
            .split("\n")
            .filter(Boolean)
            .map((x) => JSON.parse(x));
          if (frames.some(([method]) => method === "turn/start"))
            return frames.find(([m]) => m === "thread/start")?.[1];
        }, "Codex active");
        credential = config.config?.["mcp_servers.t3-code"];
        assert.ok(credential, "server must pass its thread-bound MCP configuration");
        assert.equal(credential.url, session.base + "/mcp");
        assert.match(credential.http_headers.Authorization, /^Bearer [\w-]{43}$/);
        const direct = config.config["mcp_servers.t3-code-direct"];
        assert.equal(direct.http_headers.Authorization, credential.http_headers.Authorization);
        seen["mcp agent registration"] = [
          credential.tool_timeout_sec,
          credential.disabled_tools,
          direct.enabled_tools,
          direct.omit_tools_from,
          config.config["shell_environment_policy.set.T3CODE_THREAD_ID"],
          ...["example", "dotted.server", "remote"].map(
            (k) => config.config["mcp_servers." + k + ".env.T3CODE_THREAD_ID"] ?? null,
          ),
        ];
        seen["mcp agent discover"] = (await request()).tools.filter(
          (t) => [...linkToolNames, "list_thread_pull_requests", "pull_request_read", "pull_request_list", "pull_request_create", "pull_request_update", "pull_request_respond", "pull_request_review", "pull_request_merge"].includes(t.name),
        );
        await mcpReadCases(request, seen, setReadScenario, fault);
        await mcpUpdateCases(request, actions, calls, seen);
        await mcpRespondCases(request, actions, calls, seen, fault);
        await mcpReviewCases(request, actions, calls, seen);
        const list = async (label, args) => {
          const result = await request("pull_request_list", args);
          seen["mcp PR list " + label] = result;
          return result;
        };
        const page = await list("first page", { limit: 2 });
        assert.equal(page.structuredContent.pullRequests.length, 2);
        assert.equal(page.structuredContent.truncated, true);
        await list("next page", { limit: 2, cursor: page.structuredContent.nextCursor });
        await list("defaults", {});
        await list("filters", { query: "empty", involvement: "reviewing" });
        await list("provider refusal", { query: "denied" });
        await list("bad cursor", { cursor: "not a cursor" });
        await list("typed cursor failure", {
          cursor: Buffer.from(JSON.stringify({ "github.com org/repo": "bad" })).toString("base64url"),
        });
        await list("empty continuation", { cursor: "e30=" });
        await list("unlinked target", { environmentId: "missing" });
        const merge = async (label, fields, overrides = {}) => {
          actions.setState({
            permission: "WRITE",
            auto: true,
            update: true,
            status: "BLOCKED",
            queue: false,
            confirmed: true,
            ...overrides,
          });
          const at = calls.length;
          const result = await request("pull_request_merge", {
            expectedHeadSha: "abcdef1",
            ...fields,
          });
          // The upstream thread sync independently polls its branch while this request is running.
          seen["mcp agent " + label] = {
            result,
            calls: calls.slice(at).filter(([op, , payload]) => {
              if (op === "PullRequestsByHead") return false;
              if (op !== "PullRequestSummary") return true;
              const targets = Object.entries(payload.variables).filter(([key]) => key.endsWith("_number"));
              return targets.some(([, number]) => number === 709 || number === 710);
            }),
          };
          return result;
        };
        await merge("no branch PR", {});
        await merge("bad repository", { number: 710, repository: "a/b/c" });
        await merge("wrong pin", { number: 710, expectedHeadSha: "7654321" });
        await merge("read permission", { number: 710 }, { permission: "READ" });
        const merged = await merge("merge", { number: 710 });
        assert.equal(merged.structuredContent?.state, "merged", JSON.stringify(merged));
        await merge("auto", { number: 710, method: "squash", auto: true }, { confirmed: false });
        const unavailable = await merge(
          "summary failed after merge",
          { number: 710 },
          { error: "PullRequestSummary" },
        );
        assert.equal(unavailable.isError, true);
        const layers = [
          { number: 709, head: { ref: "lower", sha: "abcdef0" } },
          {
            number: 710,
            head: { ref: "current", sha: "abcdef1234567890abcdef1234567890abcdef12" },
          },
        ];
        await merge("stack", { number: 710, stack: true }, { stack: true, layers });
        await merge(
          "stack auto",
          { number: 710, stack: true, auto: true },
          { stack: true, layers, confirmed: false },
        );
        for (const k of ["first", "second"]) {
          const result = await merge(
            "stack validator " + k,
            { number: 710, stack: true },
            { stack: true, layers, etag: '"revision"' },
          );
          assert.equal(result.structuredContent?.state, "merged");
        }
        await merge(
          "stack absent",
          { number: 710, stack: true },
          { stack: true, layers, noStack: true },
        );
        await merge(
          "stack missing base pin",
          { number: 710, stack: true },
          {
            stack: true,
            layers,
            detail: { pull_requests: [{ number: 709, head: { ref: "old" } }, layers[1]] },
          },
        );
        await merge(
          "stack read missing",
          { number: 710, stack: true },
          { stack: true, layers, http: 404 },
        );
        await merge(
          "stack malformed",
          { number: 710, stack: true },
          { stack: true, layers, raw: [{}] },
        );
        await merge(
          "stack transport error",
          { number: 710, stack: true },
          { stack: true, layers, http: 503 },
        );
        await merge("repository punctuation", { number: 710, repository: ".. /repo" });
        await merge("repository dot", { number: 710, repository: "org/.." });
        await merge("different branch", { repository: "Org/Repo" });
        const original = db
          .prepare(
            "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='agent'",
          )
          .get().payload_json;
        const change = db.prepare(
          "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id='agent'",
        );
        const replace = (extra) =>
          change.run(JSON.stringify({ ...JSON.parse(original), ...extra }));
        const identity = {
          projectId: "work",
          number: 710,
          host: "github.com",
          repository: "Org/Repo",
          url: "https://github.com/Org/Repo/pull/710",
        };
        try {
          replace({
            branchPullRequest: {
              number: 710,
              repository: "Org/Repo",
              url: "https://github.com/Org/Repo/pull/710",
            },
          });
          await merge("damaged stored link", { number: 710 });
          replace({ branchPullRequest: identity });
          await merge("branch default", {});
          setReadScenario("rich");
          try {
            const read = await request("pull_request_read", {});
            assert.equal(read.structuredContent.number, identity.number);
            seen["mcp PR read branch default"] = read;
          } finally {
            setReadScenario("");
          }
          replace({ archivedAt: "2026-01-01T00:00:00Z" });
          await merge("archived", { number: 710 });
          await list("archived thread", {});
          replace({deletedAt:"2026-01-01T00:00:00Z"});
          await list("deleted thread", {});
          seen["mcp PR read deleted thread"] = await request("pull_request_read", {});
          change.run("{}");
          await list("damaged thread", {});
          seen["mcp PR read damaged thread"] = await request("pull_request_read", {});
          replace({
            linkOrigin: { sessionId: "remote", label: "Team", access: "approval-required" },
          });
          seen["mcp PR linked list fenced"] = await request("list_thread_pull_requests", {});
          seen["mcp PR create fenced"] = await request("pull_request_create", { title: "title", body: "body" });
          seen["mcp PR review fenced"] = await request("pull_request_review", { verdict: "comment", body: "blocked" });
          seen["mcp PR respond fenced"] = await request("pull_request_respond", { body: "blocked" });
          seen["mcp PR update fenced"] = await request("pull_request_update", { title: "blocked" });
          await merge("fenced", { number: 710 });
          await list("read in fenced thread", {});
          seen["mcp PR read in fenced thread"] = await request("pull_request_read", {});
        } finally {
          change.run(original);
        }
        actions.setState({ missing: true });
        try {
          await threadPullLinkCases(request, db, seen);
        } finally {
          actions.setState({});
        }
        await threadPullPages(request, db, seen);
        await createPull({ request, credential, db, root, base, env, seen, session, calls, gate, actions });
        await writeFile(gate, "done");
        await until(
          () =>
            db
              .prepare(
                "SELECT status FROM orchestration_v2_projection_runs WHERE thread_id='agent'",
              )
              .get()?.status === "completed",
          "settled MCP caller",
        );
        seen["mcp PR linked list after run"] = await request("list_thread_pull_requests", {});
        seen["mcp PR link after run"] = await request("link_pull_requests", { urls: ["garbage"] });
        seen["mcp PR create after run"] = await request("pull_request_create", { title: "title", body: "body" });
        seen["mcp PR review after run"] = await request("pull_request_review", { verdict: "approve" });
        seen["mcp PR respond after run"] = await request("pull_request_respond", { body: "blocked" });
        seen["mcp PR update after run"] = await request("pull_request_update", { ready: true });
        await merge("after run", { number: 710 });
        await list("settled thread", {});
        seen["mcp PR read settled thread"] = await request("pull_request_read", {});
        if (process.env.T3GO_SLOW_MCP_IDLE) {
          const started = Date.now();
          let response;
          do {
            await delay(3000);
            response = await request("pull_request_merge", {
              number: 710,
              expectedHeadSha: "abcdef1",
            });
          } while (!response.status && Date.now() - started < 150000);
          assert.equal(response.status, 401, "idle MCP credential should be revoked");
          seen["mcp idle expiry"] = [response.status, response.data.error];
        } else {
          const second = await firstFrame(session, "orchestration.dispatchCommand", {
            type: "message.dispatch",
            threadId: "agent",
            commandId: "second",
            messageId: "msg2",
            createdBy: "user",
            creationSource: "web",
            text: "second prompt",
            attachments: [],
            dispatchMode: { type: "start_immediately" },
          });
          assert.equal(second._tag, "Success");
          await until(
            () =>
              readFileSync(log, "utf8")
                .trim()
                .split("\n")
                .filter(Boolean)
                .map((x) => JSON.parse(x))
                .filter(([method]) => method === "turn/start").length === 2,
            "next Codex turn",
          );
          try {
            const next = await merge("same credential on next run", { number: 710 });
            assert.equal(next.structuredContent?.state, "merged");
          } finally {
            await writeFile(gate + "-second", "done");
          }
        }
        const plain = root + "/plain";
        await mkdir(plain);
        const plainProject = await firstFrame(session, "projects.mutate", {
          type: "project.create",
          commandId: "plain-project",
          projectId: "plain",
          title: "Plain",
          workspaceRoot: plain,
        });
        assert.equal(plainProject._tag, "Success");
        await rename(gate, gate + "-first-done");
        const plainLaunch = await firstFrame(session, "orchestration.launchThread", {
          commandId: "plain-start",
          threadId: "without-forge",
          projectId: "plain",
          title: "Plain",
          modelSelection: { instanceId: "codex", model: "fixture" },
          runtimeMode: "auto",
          interactionMode: "default",
          workspaceStrategy: { type: "root" },
          initialMessage: { text: "plain", messageId: "plain-msg", attachments: [] },
        });
        assert.equal(plainLaunch._tag, "Success");
        const other = await until(
          () =>
            readFileSync(log, "utf8")
              .trim()
              .split("\n")
              .filter(Boolean)
              .map((x) => JSON.parse(x))
              .find(
                ([method, params]) =>
                  method === "thread/start" &&
                  params.config?.["shell_environment_policy.set.T3CODE_THREAD_ID"] ===
                    "without-forge",
              )?.[1].config["mcp_servers.t3-code"],
          "second thread credential",
        );
        assert.notEqual(other.http_headers.Authorization, credential.http_headers.Authorization);
        credential = other;
        seen["mcp no forge discovery"] = (await request()).tools.some(
          (t) => t.name === "pull_request_merge",
        );
        seen["mcp no forge call"] = await request("pull_request_merge", {
          number: 710,
          expectedHeadSha: "abcdef1",
        });
        seen["mcp no forge PR linked list in catalogue"] = (await request()).tools.some(t=>t.name === "list_thread_pull_requests");
        seen["mcp no forge PR linked list"] = await request("list_thread_pull_requests", {});
        seen["mcp no forge link catalogue"] = (await request()).tools.filter(t => linkToolNames.includes(t.name)).map(t => t.name);
        seen["mcp no forge implicit host"] = await request("link_pull_request", { repository: "org/repo", number: 99 });
        seen["mcp no forge explicit host"] = await request("link_pull_request", { repository: "org/repo", number: 99, host: "github.com" });
        seen["mcp no forge unlink"] = await request("unlink_pull_request", { url: "https://github.com/org/repo/pull/99" });
        seen["mcp no forge PR create"] = await request("pull_request_create", { title: "title", body: "body" });
        seen["mcp no forge PR review"] = await request("pull_request_review", {});
        seen["mcp no forge PR respond"] = await request("pull_request_respond", {});
        seen["mcp no forge PR update"] = await request("pull_request_update", {});
        seen["mcp no forge PR read"] = await request("pull_request_read", {});
        seen["mcp no forge PR list"] = await request("pull_request_list", {});
        await writeFile(gate, "done");
        const accepted = await firstFrame(session, "orchestration.launchThread", {
          commandId: "fail-open",
          threadId: "failed-attach",
          projectId: "work",
          title: "Fail",
          modelSelection: { instanceId: "codex", model: "fixture" },
          runtimeMode: "auto",
          interactionMode: "default",
          workspaceStrategy: { type: "root" },
          initialMessage: { text: "fail", messageId: "failed-msg", attachments: [] },
        });
        assert.equal(accepted._tag, "Success");
        await until(
          () =>
            db
              .prepare(
                "SELECT status FROM orchestration_v2_projection_runs WHERE thread_id='failed-attach'",
              )
              .get()?.status === "failed",
          "failed provider attach",
        );
        const rejected = readFileSync(log, "utf8")
          .trim()
          .split("\n")
          .map((l) => JSON.parse(l))
          .find(
            ([m, p]) =>
              m === "thread/start" &&
              p.config?.["shell_environment_policy.set.T3CODE_THREAD_ID"] === "failed-attach",
          )[1];
        const previous = credential;
        credential = rejected.config["mcp_servers.t3-code"];
        const postFailure = await request("pull_request_merge", {
          number: 710,
          expectedHeadSha: "abcdef1",
        });
        seen["mcp credential after failed attach"] = postFailure;
        credential = previous;
      },
      environment,
    );
    await withServer(
      binary,
      base,
      async (_db, _get, session) => {
        credential = { ...credential, url: session.base + "/mcp" };
        const result = await request("pull_request_merge", {
          number: 710,
          expectedHeadSha: "abcdef1",
        });
        seen["mcp credential after restart"] = [result.status, result.data?.error];
        assert.equal(result.status, 401);
      },
      environment,
    );
  } finally {
    actions.setState(undefined);
  }
}
