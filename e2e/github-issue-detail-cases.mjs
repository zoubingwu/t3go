// Exercise the issue detail panel through authenticated RPC, including tracker pagination and cache invalidation.
import assert from "node:assert/strict";
import { firstFrame } from "./server-fixture.mjs";

const page = { hasNextPage: false, endCursor: null };
const actor = {
  __typename: "User",
  login: "octo",
  avatarUrl: "https://example.invalid/a",
  name: "Octo",
};
const assignee = { login: actor.login, name: actor.name, avatarUrl: actor.avatarUrl };
const at = "2025-01-01T00:00:00Z";
const status = {
  id: "s",
  name: "Planned",
  category: { state: "OPEN", stateReason: null, key: "planned" },
};
const pr = {
  number: 12,
  title: "Fix",
  url: "https://example.invalid/p/12",
  state: "MERGED",
  isDraft: false,
  repository: { nameWithOwner: "Org/Repo" },
};

export function issueDetailResponse(op, v) {
  if (op === "IssueLinkMetadata") {
    const number = v.number;
    return {
      data: {
        repository: {
          issue:
            number === 404
              ? null
              : {
                  number,
                  title: "Link " + number,
                  url: "https://github.com/Org/Repo/issues/" + number,
                },
        },
      },
    };
  }
  if (!["IssueDetail", "IssueDetailWithStatus", "IssueCollections"].includes(op)) return;
  const n = v.number;
  if (n === 94 && op === "IssueDetailWithStatus")
    return { errors: [{ message: "Field status unavailable" }] };
  if (n === 404 || (n === 84 && op === "IssueCollections"))
    return { data: { viewer: { login: "octo" }, repository: null } };
  if (op === "IssueCollections") {
    const i = {};
    if (v.withLabels && n !== 83)
      i.labels = {
        pageInfo: n === 82 ? { hasNextPage: true, endCursor: "labels" } : page,
        nodes: [{ name: "second", color: "00aa11" }],
      };
    if (v.withAssignees) i.assignees = { pageInfo: page, nodes: [assignee] };
    if (v.withClosingPullRequests)
      i.closedByPullRequestsReferences = { pageInfo: page, nodes: [{ ...pr, number: 14 }] };
    return { data: { repository: { issue: i } } };
  }
  const multi = [80, 81, 82, 83, 84].includes(n);
  const next = (key) => (multi ? { hasNextPage: true, endCursor: n === 81 ? null : key } : page);
  const timeline = (kind, extra) => ({
    __typename: kind,
    id: kind,
    actor,
    createdAt: at,
    ...extra,
  });
  const repo = {
    viewerPermission: "TRIAGE",
    planningStatuses: n === 75 ? { nodes: [status] } : null,
    issue: {
      __typename: "Issue",
      number: n,
      title: "Detail " + n,
      url: "https://example.invalid/i/" + n,
      state: "CLOSED",
      stateReason: "DUPLICATE",
      author: actor,
      createdAt: at,
      updatedAt: at,
      closedAt: at,
      body: " Body. ",
      viewerCanSetStatus: false,
      viewerCanUpdate: false,
      viewerCanClose: false,
      viewerCanReopen: true,
      status: n === 75 ? status : null,
      comments: {
        totalCount: 2,
        pageInfo: { hasPreviousPage: true, startCursor: "older" },
        nodes: [],
      },
      reactionGroups: [],
      labels: { pageInfo: next("labels"), nodes: [null, { name: "first", color: "00aa11" }] },
      assignees: { pageInfo: next("people"), nodes: [assignee] },
      closedByPullRequestsReferences: { pageInfo: next("links"), nodes: [pr] },
      timelineItems: {
        nodes: [
          timeline("ClosedEvent"),
          timeline("ReopenedEvent"),
          timeline("AssignedEvent", { assignee: actor }),
          timeline("LabeledEvent", { label: { name: "bug" } }),
          timeline("RenamedTitleEvent", { currentTitle: "reworded" }),
          timeline("CrossReferencedEvent", { source: { __typename: "PullRequest", ...pr } }),
          timeline("CrossReferencedEvent", {
            source: { __typename: "PullRequest", ...pr, number: 13 },
          }),
          { __typename: "MentionedEvent" },
        ],
      },
    },
  };
  return { data: { viewer: { login: "octo" }, repository: repo } };
}
export async function issueDetailCases(auth, calls, seen) {
  const ref = { projectId: "local", tracker: "github", scope: "Org/Repo", key: "70" };
  const read = async (label, fields = {}) => {
    calls.length = 0;
    const exit = await firstFrame(auth, "issues.detail", { ...ref, ...fields });
    seen["detail " + label] = [exit, [...calls]];
    return exit;
  };
  const first = await read("initial");
  assert.equal(first._tag, "Success", JSON.stringify(first));
  assert.ok(first.value.events.length >= 5);
  await read("same scope other project", { projectId: "worktree", scope: "org/repo" });
  assert.equal(calls.length, 0);
  await read("refresh", { refresh: true });
  assert.equal(calls.length, 1);
  for (const [label, fields] of Object.entries({
    states: { key: "75" },
    foreign: { scope: "Other/Repo" },
    multi: { key: "80" },
    noCursor: { key: "81" },
    repeated: { key: "82" },
    missingLabels: { key: "83" },
    missingPage: { key: "84" },
    notFound: { key: "404" },
    failedAgain: { key: "404" },
    fallback: { key: "94" },
    enterprise: { projectId: "enterprise" },
    outside: { projectId: "unknown" },
    invalid: { key: "-1" },
  })) {
    await read(label, fields);
  }
  for (const [method, payload] of [
    ["comment", { body: "added" }],
    ["update", { title: "edited" }],
    ["react", { reacted: true, content: "heart" }],
    ["setState", { state: "Open" }],
    ["comment", { body: "denied" }],
  ]) {
    await firstFrame(auth, "issues." + method, { ...ref, ...payload });
    await read("after " + method + " " + JSON.stringify(payload));
    assert.ok(calls.length > 0);
  }
}
