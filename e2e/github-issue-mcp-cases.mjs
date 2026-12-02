import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync } from "node:fs";
import { mkdir, readFile, writeFile } from "node:fs/promises";
import { firstFrame, until, withServer } from "./server-fixture.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { thread } from "./thread-fixture.mjs";
import { outsideCall } from "./mcp-transport.mjs";

const url = "https://github.com/oRg/REPO/issues/070#fragment";
const examples = {
  list_issues: {},
  read_issue: { key: "70" },
  create_issue: { title: "From MCP" },
  comment_on_issue: { key: "70", body: "from MCP" },
  set_issue_state: { key: "70", state: "Completed" },
  link_issue: { key: "70" },
  unlink_issue: { key: "70" },
  list_thread_issues: {},
};

export async function issueMcpCases(binary, dir, repo, env, calls) {
  const log = dir + "/agent-frames",
    gate = dir + "/finish";
  await mkdir(dir);
  const codex = await readFile(
    new URL("./fixtures/codex-attachments.mjs", import.meta.url),
    "utf8",
  );
  await writeFile(dir + "/codex", "#!" + process.execPath + "\n" + codex, { mode: 0o755 });
  return withServer(
    binary,
    dir,
    async (db, _, auth) => {
      const seen = {};
      const record = async (token, label, name, args, fail) => {
        calls.length = 0;
        const result = await outsideCall(auth.base, token, name, args);
        delete result._meta;
        seen[label] = [result, calls.slice()];
        assert.equal(result.isError, fail, label + " " + JSON.stringify(result));
        return result.structuredContent;
      };
      for (const access of ["read-only", "full-access"]) {
        const token = await mcpClient(auth, access);
        for (const [name, args] of Object.entries(examples))
          await record(token, access + " " + name, name, args, true);
      }
      const project = await firstFrame(auth, "projects.mutate", {
        type: "project.create",
        projectId: "local",
        commandId: "create",
        title: "Issues",
        workspaceRoot: repo,
      });
      assert.equal(project._tag, "Success");
      const launch = await firstFrame(auth, "orchestration.launchThread", {
        commandId: "launch",
        threadId: "agent",
        projectId: "local",
        title: "Issues",
        modelSelection: { instanceId: "codex", model: "fixture" },
        runtimeMode: "auto",
        interactionMode: "default",
        workspaceStrategy: { type: "root" },
        initialMessage: { text: "issues", messageId: "first", attachments: [] },
      });
      assert.equal(launch._tag, "Success", JSON.stringify(launch));
      try {
        const config = await until(() => {
          if (!existsSync(log)) return;
          const frames = readFileSync(log, "utf8")
            .trim()
            .split("\n")
            .filter(Boolean)
            .map(JSON.parse);
          if (frames.some(([m]) => m === "turn/start"))
            return frames.find(([m]) => m === "thread/start")[1].config;
        }, "thread credential");
        const token = config["mcp_servers.t3-code"].http_headers.Authorization.slice(7);
        const call = (label, name, args, fail = false) => record(token, label, name, args, fail);
        const events = db.prepare(
          "SELECT command_id FROM orchestration_events WHERE event_type='thread.issue-synced' ORDER BY sequence",
        );
        thread(db, "another");
        const changeTarget = db.prepare(
          "UPDATE orchestration_v2_projection_threads SET project_id='local',runtime_mode=?,payload_json=json_set(payload_json,'$.projectId','local','$.runtimeMode',?) WHERE thread_id='another'",
        );
        changeTarget.run("full-access", "full-access");
        await call("stronger thread write", "link_issue", { threadId: "another", key: "70" }, true);
        await call("stronger thread read", "list_thread_issues", { threadId: "another" });
        changeTarget.run("auto", "auto");
        await call("target project default", "link_issue", { threadId: "another", key: "70" });
        await call("other thread list", "list_thread_issues", { threadId: "another" });
        await call("empty thread", "list_thread_issues", {});
        const page = await call("first page", "list_issues", {});
        assert.ok(page.issues.length && Object.keys(page.nextCursors).length);
        await call("next page", "list_issues", { cursors: page.nextCursors, limit: 3 });
        await call("broken search", "list_issues", { query: "broken" });
        await call("read via key", "read_issue", { key: "70" });
        await call("read via URL", "read_issue", { url, key: "ignored" });
        await call("foreign read", "read_issue", {
          url: "https://github.com/Foreign/Other/issues/70",
        });
        await call("missing issue", "read_issue", { key: "404" }, true);
        await call("missing project", "list_issues", { projectId: "absent" }, true);
        await call("incomplete", "read_issue", {}, true);
        await call("bad URL", "read_issue", { url: "invalid" }, true);
        await call("create", "create_issue", examples.create_issue);
        await call("named scope", "create_issue", {
          scope: "org/repo",
          title: "Named",
          labels: ["bug"],
          assignees: ["octo"],
        });
        await call("wrong scope", "create_issue", { scope: "unknown", title: "Named" }, true);
        await call("comment", "comment_on_issue", { url, body: " Discuss " });
        await call("state", "set_issue_state", examples.set_issue_state);
        await call(
          "cannot write foreign",
          "comment_on_issue",
          { url: "https://github.com/Foreign/Other/issues/70", body: "x" },
          true,
        );
        await call("missing thread", "link_issue", { threadId: "missing", key: "70" }, true);
        await call("missing link metadata", "link_issue", { key: "404" }, true);
        assert.equal((await call("link", "link_issue", { url })).alreadyLinked, false);
        assert.equal((await call("duplicate", "link_issue", { key: "70" })).alreadyLinked, true);
        const linked = await call("list links", "list_thread_issues", { threadId: "agent" });
        assert.equal(linked.issues[0].source, "agent");
        assert.equal((await call("unlink", "unlink_issue", { key: "70" })).url, url);
        assert.equal((await call("again", "unlink_issue", { key: "70" })).wasLinked, false);
        await call("empty again", "list_thread_issues", {});
        seen["durable event stream"] = events
          .all()
          .map(({ command_id }) => command_id.replace(/:[a-f0-9-]{36}$/, ":uuid"));
        assert.equal(seen["durable event stream"].length, 3);
        for (const [name, args] of [
          ["read_issue", { environmentId: "other" }],
          ["list_issues", { cursors: { bad: 3 } }],
          ["create_issue", {}],
          ["list_issues", { limit: 0 }],
        ]) {
          await call("invalid " + name + JSON.stringify(args), name, args, true);
        }
        const stored = db
          .prepare(
            "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='agent'",
          )
          .get().payload_json;
        const replace = db.prepare(
          "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id='agent'",
        );
        try {
          replace.run(
            JSON.stringify({
              ...JSON.parse(stored),
              linkOrigin: { sessionId: "remote", label: "Team", access: "approval-required" },
            }),
          );
          for (const name of ["comment_on_issue", "set_issue_state", "create_issue"])
            await call("limited link " + name, name, examples[name], true);
          await call("linked caller reads target", "list_thread_issues", { threadId: "another" });
          await call(
            "different link cannot edit target",
            "unlink_issue",
            { threadId: "another", key: "70" },
            true,
          );
          await call("linked caller edits own thread", "link_issue", { key: "70" });
          await call("linked caller unlinks own thread", "unlink_issue", { key: "70" });
          replace.run(
            JSON.stringify({ ...JSON.parse(stored), archivedAt: "2026-01-01T00:00:00Z" }),
          );
          await call("inactive caller read", "read_issue", { key: "70" });
          await call("inactive caller write", "comment_on_issue", examples.comment_on_issue, true);
          await call("inactive caller unlink", "unlink_issue", { key: "70" }, true);
        } finally {
          replace.run(stored);
        }
        const fork = dir + "/fork";
        execFileSync("git", ["init", "-q", fork]);
        for (const [remote, owner] of [
          ["origin", "Fork"],
          ["upstream", "Org"],
        ])
          execFileSync("git", [
            "-C",
            fork,
            "remote",
            "add",
            remote,
            "https://github.com/" + owner + "/Repo.git",
          ]);
        assert.equal(
          (
            await firstFrame(auth, "projects.mutate", {
              type: "project.create",
              projectId: "fork",
              commandId: "fork",
              title: "Fork",
              workspaceRoot: fork,
            })
          )._tag,
          "Success",
        );
        const forkPage = await call("fork cursor order", "list_issues", {
          projectId: "fork",
          query: "cursor-order",
        });
        assert.equal(Object.keys(forkPage.nextCursors).length, 2);
        // Concurrent reads may reach GitHub in either order.
        seen["fork cursor order"][1].sort((a, b) =>
          JSON.stringify(a).localeCompare(JSON.stringify(b)),
        );
        await call("create in fork", "create_issue", {
          projectId: "fork",
          scope: "fork/repo",
          title: "Fork",
        });
        return seen;
      } finally {
        await writeFile(gate, "done");
      }
    },
    {
      ...env,
      PATH: dir + ":" + env.PATH,
      CODEX_HOME: dir + "/codex-home",
      T3GO_FIXTURE_LOG: log,
      T3GO_FIXTURE_PARAMS: "1",
      T3GO_FIXTURE_GATE: gate,
    },
  );
}
