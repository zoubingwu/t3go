// GitHub Issue comment pages and the candidates offered by the label and assignee pickers.
import assert from "node:assert/strict";
import { firstFrame } from "./server-fixture.mjs";

export function issueReadResponse(op, v, res) {
  if (!["IssueComments", "IssueCandidates"].includes(op)) return;
  const viewer = { login: "OCTO" };
  if (v.name === "Absent") return { data: { viewer, repository: null } };
  if (v.name === "Malformed") return { data: { viewer, repository: {} } };
  if (v.name === "Forbidden") {
    res.statusCode = 401;
    res.setHeader("content-type", "application/json");
    return { message: "wrong token" };
  }
  if (v.name === "Limited") {
    res.statusCode = 429;
    res.setHeader("x-ratelimit-reset", "1956000000");
    res.setHeader("x-ratelimit-remaining", "0");
    return { message: "rate limit exceeded" };
  }
  if (v.name === "GraphError")
    return {
      errors: [
        { type: "FORBIDDEN", message: "resource inaccessible", path: ["repository", "issue"] },
      ],
    };
  const actor = {
    __typename: "User",
    login: "octo",
    name: " Octo ",
    avatarUrl: "https://example.invalid/a",
  };
  if (op === "IssueCandidates")
    return {
      data: {
        repository: {
          labels:
            v.name === "Empty"
              ? null
              : {
                  pageInfo: { hasNextPage: v.name === "More" },
                  nodes: [null, { name: "bug", color: "ffaabb", description: " first " }],
                },
          assignableUsers: {
            pageInfo: { hasNextPage: false },
            nodes: v.name === "Empty" ? null : [null, actor, { ...actor, login: "  " }],
          },
        },
      },
    };
  const comment = {
    __typename: "IssueComment",
    id: " c ",
    createdAt: "2025-01-01T12:00:00Z",
    url: "https://example.invalid/c",
    body: " first comment ",
    author: actor,
    reactionGroups: [
      {
        content: "HEART",
        viewerHasReacted: true,
        reactors: { totalCount: 3, nodes: [actor, { __typename: "Bot", login: "robot" }] },
      },
    ],
  };
  return {
    data: {
      viewer,
      repository: {
        issue:
          v.number === 404
            ? null
            : {
                comments: {
                  pageInfo: { hasPreviousPage: v.cursor === "start", startCursor: "earlier" },
                  nodes: v.cursor === "end" ? null : [comment, null, { ...comment, id: " " }],
                },
              },
      },
    },
  };
}

export async function issueReadCases(auth, calls, seen) {
  const base = { projectId: "local", scope: "Org/Repo", tracker: "github" };
  for (const method of ["candidates", "comments"]) {
    const input = method === "comments" ? { ...base, cursor: "start", key: "13" } : base;
    const cases = {
      normal: {},
      differentCase: { host: "GITHUB.COM", scope: "org/Repo" },
      foreign: { scope: "Other/Repo" },
      more: { scope: "Org/More" },
      empty: method === "comments" ? { cursor: "end" } : { scope: "Org/Empty" },
      unsupported: { projectId: "unknown" },
      otherHost: { host: "elsewhere.invalid" },
      badScope: { scope: "bad" },
      missing: { scope: "Org/Absent" },
      invalidResponse: { scope: "Org/Malformed" },
      githubRefusal: { scope: "Org/GraphError" },
      rejectedToken: { scope: "Org/Forbidden" },
    };
    if (method === "comments")
      Object.assign(cases, {
        missingIssue: { key: "404" },
        badNumber: { key: "0001" },
        overflow: { key: "2147483648" },
        missingCursor: { cursor: undefined },
      });
    for (const [label, fields] of Object.entries(cases)) {
      calls.length = 0;
      const result = await firstFrame(auth, "issues." + method, { ...input, ...fields });
      if (label === "normal") {
        assert.equal(result._tag, "Success", JSON.stringify(result));
        assert.ok(
          method === "comments"
            ? result.value.comments[0].reactions.length
            : result.value.assignees.length,
        );
      }
      seen[method + " " + label] = [result, [...calls]];
    }
  }
  calls.length = 0;
  seen.rateLimit = [
    await firstFrame(auth, "issues.candidates", { ...base, scope: "Org/Limited" }),
    [...calls],
  ];
}
