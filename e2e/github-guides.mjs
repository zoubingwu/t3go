// Exercise the same persisted PR guide through the WebSocket and MCP read paths.
import { guideGenerationFixture, guideGenerationCases } from "./github-guide-generation.mjs";
import { guideClaudeFixture } from "./github-guide-claude.mjs";
import { activityResponse } from "./github-activity-cases.mjs";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { mkdir, mkdtemp, realpath, rm, writeFile } from "node:fs/promises";
import http from "node:http";
import { join, resolve } from "node:path";
import { withServer, firstFrame, binaryRelease } from "./server-fixture.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { detailCore, detailResponse } from "./github-detail-cases.mjs";
import { reviewFixture } from "./github-review-cases.mjs";

async function exercise(binary) {
  const root = await realpath(await mkdtemp("/tmp/t3go-guides-"));
  const base = join(root, "base"),
    repo = join(root, "repo"),
    socket = join(root, "gh.sock");
  const observations = {};
  const { version } = binaryRelease(binary);
  let head;
  const repository = "Org/Repo",
    number = 7371,
    host = "github.com";
  const fake = reviewFixture();
  const api = http.createServer(async (req, res) => {
    const send = res.end.bind(res);
    res.end = (chunk, ...args) =>
      send(
        typeof chunk === "string"
          ? chunk.replaceAll("abcdef1234567890abcdef1234567890abcdef12", head)
          : chunk,
        ...args,
      );
    let body = "";
    for await (const b of req) body += b;
    const json = body ? JSON.parse(body) : null;
    if (
      activityResponse("empty", req, res, json) ||
      detailResponse("detailRich", req, res, json) ||
      fake.respond(req, res, json, (r) => {
        detailCore(r);
        r.pullRequest.headRefOid = head;
      })
    )
      return;
    res.setHeader("content-type", "application/json");
    if (req.url === "/user") res.end(JSON.stringify({ id: 22, login: "Reader" }));
    else res.end(JSON.stringify({ workflow_runs: [] }));
  });
  try {
    await Promise.all([mkdir(base), mkdir(repo)]);
    execFileSync("git", ["init", "-q", repo]);
    execFileSync("git", ["-C", repo, "remote", "add", "origin", "https://github.com/Org/Repo.git"]);
    await writeFile(
      join(root, "gh"),
      '#!/bin/sh\nif [ "$1 $2" = "config get" ]; then echo "' + socket + '"; else exit 1; fi\n',
      { mode: 0o755 },
    );
    const fixture = await guideGenerationFixture(root, repo);
    await guideClaudeFixture(root, base, repo);
    head = fixture.head;
    api.listen(socket);
    await once(api, "listening");
    const env = {
      ...fixture.env,
      GH_CONFIG_DIR: root,
      GH_TOKEN: "fixture",
      CLAUDE_CODE_SESSION_ID: "outer-fixture",
      T3GO_FIXTURE_CODEX_QUOTA: join(root,"quota.json"),
      GITHUB_TOKEN: "",
      GIT_CONFIG_GLOBAL: "/dev/null",
      GIT_CONFIG_NOSYSTEM: "1",
    };
    async function visit(db, _get, auth, restart = false) {
      const ref = { projectId: "local", repository, number, host };
      const token = await mcpClient(auth, "read-only");
      const rpc = (name, extra = {}) =>
        firstFrame(auth, "pullRequests.reviewGuide", { ...ref, ...extra }).then((v) => {
          if (v.value?.guide && ["restart", "read scope"].includes(name)) {
            assert.match(v.value.guide.generatedAt, /^\d{4}-.*Z$/);
            v.value.guide.generatedAt = "<generatedAt>";
            if (v.value.run) {
              assert.match(v.value.run.failedAt, /^\d{4}-.*Z$/);
              v.value.run.failedAt = "<failedAt>";
              v.value.run.detail = v.value.run.detail.replaceAll(root, "<root>");
            }
          }
          return (observations[name] = v);
        });
      const mcp = (name, args) =>
        outsideCall(auth.base, token, "read_pull_request_guide", args).then((v) => {
          const server = v._meta["io.modelcontextprotocol/serverInfo"];
          assert.equal(server.version, version);
          server.version = "<release>";
          return (observations[name] = v);
        });
      if (restart) {
        assert.equal((await rpc("restart")).value.guide.headSha, head);
        return;
      }
      await rpc("missing project", { host });
      await rpc("missing pinned project", { host, expectedAccountId: "22" });
      await mcp("without checkout", { host, repository, number });
      assert.equal(
        (
          await firstFrame(auth, "projects.mutate", {
            type: "project.create",
            commandId: "add",
            projectId: "local",
            title: "fixture",
            workspaceRoot: repo,
          })
        )._tag,
        "Success",
      );
      const empty = await rpc("no guide");
      assert.deepEqual(
        empty.value,
        { guide: null, run: null, currentHeadSha: head },
        JSON.stringify(empty),
      );
      const saved = {
        headSha: "old",
        generatedAt: "2026-01-01T00:00:00.000Z",
        modelSelection: { instanceId: "codex", model: "example" },
        stops: [
          {
            title: "Walkthrough",
            summary: "Review change",
            attention: { kind: "contract", note: "Check request format" },
            excerpts: [{ path: "main.go", side: "new", start: 3, end: 4, caption: "Entry" }],
            files: [{ path: "main.go" }],
            notes: [{ path: "main.go", line: 4, title: "Read", body: "Note" }],
            questions: ["What changed?"],
          },
        ],
      };
      const put = db.prepare(
        "INSERT OR REPLACE INTO pull_request_review_guides(host,repository,number,guide_json) VALUES(?,?,?,?)",
      );
      const save = (raw) => put.run(host, repository.toLowerCase(), number, raw);
      save(JSON.stringify(saved));
      assert.deepEqual(
        (await rpc("stored", { repository: repository.toUpperCase(), host })).value.guide,
        saved,
      );
      const url = "https://github.com/Org/Repo/pull/" + number;
      assert.equal((await mcp("stale by URL", { url })).structuredContent.stale, true);
      await mcp("by coordinates", { host, repository, number });
      await mcp("no host", { repository, number });
      await rpc("host from checkout", { host: undefined });
      await rpc("wrong account", { expectedAccountId: "99" });
      await rpc("invalid PR number", { number: 0 });
      await mcp("unknown URL", { url: "broken" });
      await mcp("missing target", {});
      await mcp("invalid number", { host, repository, number: 0 });
      await mcp("linked environment off", { environmentId: "other", url });
      save("broken");
      await rpc("malformed JSON");
      for (const [label, value] of Object.entries({
        "missing fields": {},
        "null guide": null,
        "numeric head": { ...saved, headSha: 123 },
        "blank head": { ...saved, headSha: " " },
        "invalid stop": { ...saved, stops: [{}] },
        "invalid stop type": { ...saved, stops: [42] },
        "invalid date": { ...saved, generatedAt: false },
        "invalid model": { ...saved, modelSelection: null },
      })) {
        save(JSON.stringify(value));
        await rpc(label);
      }
      db.exec("ALTER TABLE pull_request_review_guides RENAME TO held_guides");
      try {
        await rpc("missing guide table");
      } finally {
        db.exec("ALTER TABLE held_guides RENAME TO pull_request_review_guides");
      }
      save(JSON.stringify({ ...saved, headSha: head }));
      assert.equal((await mcp("matching head", { url })).structuredContent.stale, false);
      await rpc("different number", { number: 12 });
      await guideGenerationCases(root, base, auth, ref, fixture, observations, token, (sha) => {
        head = sha;
      });
      db.prepare("UPDATE projection_projects SET deleted_at=? WHERE project_id=?").run(
        saved.generatedAt,
        "local",
      );
      assert.equal((await rpc("deleted checkout")).cause[0].error.operation, "reviewGuide");
      db.prepare("UPDATE projection_projects SET deleted_at=NULL WHERE project_id=?").run("local");
      db.prepare("UPDATE auth_sessions SET scopes=?").run('["orchestration:read"]');
      assert.equal((await rpc("read scope"))._tag, "Success");
      const missing = { ...ref, projectId: "absent" };
      for (const scope of ["source-control:write", "orchestration:operate"]) {
        db.prepare("UPDATE auth_sessions SET scopes=?").run(JSON.stringify([scope]));
        const r = await firstFrame(auth, "pullRequests.generateReviewGuide", missing);
        assert.equal(
          r.cause[0].error._tag,
          scope === "orchestration:operate"
            ? "PullRequestOperationError"
            : "EnvironmentAuthorizationError",
        );
        observations["generate with " + scope] = r;
      }
      db.prepare("UPDATE auth_sessions SET scopes=?").run("[]");
      assert.equal((await rpc("missing read scope"))._tag, "Failure");
    }
    await withServer(binary, base, visit, env);
    await withServer(binary, base, (db, get, auth) => visit(db, get, auth, true), env);
    return observations;
  } finally {
    api.closeAllConnections();
    if (api.listening) await new Promise((done) => api.close(done));
    await rm(root, { recursive: true, force: true });
  }
}
const [official, native] = process.argv.slice(2).map((p) => resolve(p));
const ref = await exercise(official),
  go = await exercise(native);
for (const key of Object.keys(ref)) assert.deepEqual(go[key], ref[key], key);
console.log(Object.keys(ref).length + " PR guide observations matched.");
