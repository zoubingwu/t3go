// Compare the public Issue listing and the GraphQL requests used to produce it.
import { execFileSync } from "node:child_process";
import assert from "node:assert/strict";
import { firstFrame } from "./server-fixture.mjs";

import { issueDetailCases, issueDetailResponse } from "./github-issue-detail-cases.mjs";
import { issueTemplateCases, issueTemplateResponse } from "./github-issue-template-cases.mjs";
import { issueWriteCases } from "./github-issue-write-cases.mjs";
import { issueReadCases, issueReadResponse } from "./github-issue-read-cases.mjs";

export function issueFixture() {
  const calls = [];
  function respond(req, res, json) {
    const { operationName: op, variables } = json;
    const detail = issueDetailResponse(op, variables) ?? issueTemplateResponse(op, variables);
    if (detail) {
      res.setHeader("content-type", "application/graphql-response+json");
      calls.push([op, variables]);
      res.end(JSON.stringify(detail));
      return true;
    }
    if (
      ![
        "IssueViewer",
        "IssueSearchWithStatus",
        "IssueSearch",
        "IssueComments",
        "IssueCandidates",
      ].includes(op)
    )
      return false;
    res.setHeader("content-type", "application/graphql-response+json");
    const read = issueReadResponse(op, variables, res);
    if (read) {
      calls.push([op, variables]);
      res.end(JSON.stringify(read));
      return true;
    }
    calls.push([op, variables]);
    const q = variables.q ?? "";
    const actor = {
      __typename: "User",
      login: "octo",
      name: "Octo",
      avatarUrl: "https://example.invalid/avatar",
    };
    const row = {
      __typename: "Issue",
      number: 13,
      title: "First",
      url: "https://github.com/Org/Repo/issues/13",
      state: "OPEN",
      stateReason: null,
      createdAt: "2025-01-01T01:00:00Z",
      updatedAt: "2025-01-03T01:00:00Z",
      closedAt: null,
      author: actor,
      assignees: { nodes: [null, actor] },
      labels: { nodes: [{ name: "bug", color: "cc0000" }, null] },
      comments: { totalCount: 2 },
      status: null,
    };
    const newer = {
      ...row,
      number: 14,
      title: "Second",
      url: row.url.replace(/13$/, "14"),
      createdAt: row.updatedAt,
      updatedAt: row.createdAt,
      state: "CLOSED",
      stateReason: "NOT_PLANNED",
      status: {
        id: "s1",
        name: "Archived",
        category: { key: "not_planned", state: "CLOSED", stateReason: "NOT_PLANNED" },
      },
    };
    if (q.includes("repo:Fork/Repo")) {
      row.createdAt = row.updatedAt = "2025-02-01T00:00:00Z";
      newer.createdAt = newer.updatedAt = "2025-02-02T00:00:00Z";
    }
    if (q.includes('"blank"')) row.title = " ";
    let reply;
    if (op === "IssueViewer") reply = { data: { viewer: { login: "octo" } } };
    else if (q.includes('"denied"')) {
      res.statusCode = 401;
      reply = { message: "bad credentials" };
    } else if (q.includes('"fallback"') && op === "IssueSearchWithStatus")
      reply = {
        errors: [
          {
            message: "Field status does not exist on type Issue",
            type: "GRAPHQL_VALIDATION_FAILED",
          },
        ],
      };
    else if (q.includes('"broken"')) reply = { data: { search: { nodes: [{}] } } };
    else
      reply = {
        data: {
          search: {
            nodes: variables.cursor ? [newer] : [null, { __typename: "PullRequest" }, row, newer],
            pageInfo: {
              hasNextPage: !variables.cursor,
              endCursor: variables.cursor ? null : "next1",
            },
          },
        },
      };
    res.setHeader("content-type", "application/graphql-response+json");
    if (q.includes('"ordered"')) {
      res.statusCode = 401;
      reply = { message: "rejected" };
      setTimeout(() => res.end(JSON.stringify(reply)), q.includes("repo:Fork/Repo") ? 10 : 140);
    } else if (q.includes('"cursor-order"')) {
      setTimeout(() => res.end(JSON.stringify(reply)), q.includes("repo:Org/Repo") ? 10 : 150);
    } else res.end(JSON.stringify(reply));
    return true;
  }
  return { respond, calls };
}

export async function issueListCases(db, auth, repo, calls) {
  const insert = db.prepare(
    "INSERT INTO projection_projects(project_id,title,workspace_root,scripts_json,tracked_folders_json,created_at,updated_at) VALUES(?,?,?,'[]','[]',?,?)",
  );
  const at = new Date().toISOString();
  for (const id of ["local", "worktree"]) insert.run(id, id, repo, at, at);
  const cases = {
    first: { state: "open" },
    selected: { projectId: "worktree", state: "all", sort: "created" },
    search: {
      state: "closed",
      involvement: "authored",
      query: 'repo:secret two"words',
      labels: [" spaced label ", 'a"b'],
      assignee: "octo",
      limit: 200,
    },
    mentioned: { state: "open", involvement: "mentioned" },
    assigned: { state: "all", involvement: "assigned" },
    continuation: { state: "all", cursors: { "github.com org/repo": "next1" } },
    emptyCursor: { state: "open", cursors: {}, involvement: "assigned" },
    excluded: { state: "open", excludeProjectIds: ["local"] },
    otherHost: { state: "open", host: "elsewhere.invalid" },
    unknown: { state: "all", projectId: "other" },
    previewFallback: { state: "closed", query: "fallback" },
    blank: { state: "open", query: "blank" },
    broken: { state: "all", query: "broken" },
    denied: { state: "all", query: "denied", cursors: { "github.com org/repo": "retry" } },
    missingState: {},
    badLimit: { state: "open", limit: 201 },
  };
  const seen = {};
  for (const [label, input] of Object.entries(cases)) {
    calls.length = 0;
    const exit = await firstFrame(auth, "issues.list", input);
    if (label === "first") {
      assert.equal(exit.value?.entries?.length, 2, JSON.stringify(exit));
      assert.equal(exit.value.trackers[0].projectCount, 2);
      assert.equal(exit.value.scopes.length, 1);
    }
    seen[label] = [exit, [...calls]];
  }
  const fork = repo + "-fork";
  execFileSync("git", ["init", "-q", fork]);
  for (const [name, owner] of [
    ["upstream", "Org"],
    ["origin", "Fork"],
  ]) {
    execFileSync("git", [
      "-C",
      fork,
      "config",
      "remote." + name + ".url",
      "https://github.com/" + owner + "/Repo.git",
    ]);
  }
  insert.run("fork", "Fork", fork, at, at);
  for (const [label, opts] of [
    ["fork", {}],
    ["concurrent failures", { query: "ordered", involvement: "assigned" }],
    ["fork continuation", { cursors: { "github.com fork/repo": "later" } }],
  ]) {
    calls.length = 0;
    const exit = await firstFrame(auth, "issues.list", {
      state: "open",
      projectId: "fork",
      ...opts,
    });
    assert.equal(exit.value.scopes.length, 2);
    seen[label] = [exit, [...calls].sort((a, b) => (a[1].q ?? "").localeCompare(b[1].q ?? ""))];
  }
  const enterprise = repo + "-enterprise";
  execFileSync("git", ["init", "-q", enterprise]);
  execFileSync("git", [
    "-C",
    enterprise,
    "config",
    "remote.origin.url",
    "https://github.enterprise.invalid/Org/Repo.git",
  ]);
  insert.run("enterprise", "Enterprise", enterprise, at, at);
  calls.length = 0;
  seen.enterprise = [
    await firstFrame(auth, "issues.list", { state: "open", host: "github.enterprise.invalid" }),
    [...calls],
  ];
  assert.equal(seen.enterprise[0].value?.entries?.length, 2, JSON.stringify(seen.enterprise));
  assert.equal(calls[0][0], "IssueSearch");
  await issueTemplateCases(auth, calls, seen);
  await issueDetailCases(auth, calls, seen);
  await issueWriteCases(auth, calls, seen);
  await issueReadCases(auth, calls, seen);
  db.exec("UPDATE auth_sessions SET scopes='[\"orchestration:read\"]'");
  for (const method of ["create", "comment", "update", "react", "setState"]) {
    calls.length = 0;
    seen["read-only " + method] = [
      await firstFrame(auth, "issues." + method, {
        projectId: "local",
        scope: "Org/Repo",
        tracker: "github",
        key: "13",
        title: "x",
        state: "Open",
        reacted: true,
        content: "heart",
        body: "x",
        labels: [],
        assignees: [],
      }),
      [...calls],
    ];
  }
  db.exec("UPDATE auth_sessions SET scopes='[]'");
  calls.length = 0;
  seen.deniedScope = [await firstFrame(auth, "issues.list", { state: "all" }), [...calls]];
  for (const method of ["templates", "detail", "candidates", "comments"]) {
    seen["no scope " + method] = await firstFrame(auth, "issues." + method, {
      projectId: "local",
      scope: "Org/Repo",
      tracker: "github",
      key: "13",
      cursor: "start",
    });
  }
  return seen;
}
