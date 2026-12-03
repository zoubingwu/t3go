// Run inside the PR fixture so the local socket captures both RPC responses and GitHub requests.
import assert from "node:assert/strict";
import { firstFrame } from "./server-fixture.mjs";

export function candidateResponse(query) {
  const pageInfo = { hasNextPage: true };
  const user = (login, name = null) => ({
    login,
    name,
    avatarUrl: "https://example.invalid/avatar",
  });
  if (query === "ReviewerCandidates") {
    const requested = [
      {
        __typename: "Team",
        slug: "core",
        combinedSlug: "Org/core",
        teamName: " Core ",
        teamAvatarUrl: null,
      },
      { __typename: "User", ...user("reader", "First") },
      {
        __typename: "Bot",
        login: "review-bot",
        avatarUrl: "https://example.invalid/bot",
      },
      { __typename: "User", ...user("reader", " Last ") },
      { __typename: "Mannequin" },
      null,
    ];
    return {
      data: {
        repository: {
          assignableUsers: {
            pageInfo,
            nodes: [
              user("reader"),
              user("author"),
              null,
              user("extra"),
              user("extra"),
            ],
          },
          pullRequest: {
            author: { __typename: "User", login: "author" },
            reviewRequests: {
              nodes: requested.map((requestedReviewer) => ({
                requestedReviewer,
              })),
            },
          },
        },
      },
    };
  }
  const label = (name, description = null) => ({
    name,
    color: "abc",
    description,
  });
  return {
    data: {
      repository: {
        labels: {
          pageInfo,
          nodes: [
            label(" bug "),
            null,
            label("enhancement"),
            label("bug", " description "),
          ],
        },
        pullRequest: {
          labels: {
            nodes: [{ name: "missing" }, { name: "bug" }, { name: "missing" }],
          },
        },
      },
    },
  };
}

export const candidatePath = (url) =>
  url.endsWith("/requested_reviewers") || url.includes("/issues/713/labels");
export async function candidateCases({
  capture,
  setPermission,
  fault,
  db,
  session,
  seen,
}) {
  const number = 713;
  const reviewers = [
    { kind: "user", id: " user " },
    { kind: "team", id: "team" },
    { kind: "user", id: "user" },
  ];
  const labels = [" triage ", "a/b +\u4e2d!"];
  const methods = {
    labelCandidates: {},
    reviewerCandidates: {},
    setLabels: { labels, applied: true },
    requestReviewers: { reviewers, requested: true },
  };
  const call = (name, method, fields = {}) =>
    capture(
      "candidates:" + name,
      { number, ...methods[method], ...fields },
      method,
    );
  for (const permission of ["READ", "TRIAGE", "WRITE", null]) {
    setPermission(permission);
    for (const method of Object.keys(methods)) {
      const result = await call(String(permission) + method, method);
      const allowed =
        permission !== "READ" &&
        (permission !== "TRIAGE" ||
          ["labelCandidates", "setLabels"].includes(method));
      assert.equal(
        result._tag,
        allowed ? "Success" : "Failure",
        JSON.stringify(result),
      );
    }
  }
  const filtered = await call("filtered", "reviewerCandidates", {
    query: " reader ",
  });
  assert.deepEqual(
    filtered.value.candidates.map((x) => x.id),
    ["reader", "extra"],
  );
  const visible = await call("labels", "labelCandidates");
  assert.deepEqual(
    visible.value.candidates.map((x) => x.name),
    ["missing", "bug", "enhancement"],
  );
  await call("remove-reviewers", "requestReviewers", { requested: false });
  await call("remove-labels", "setLabels", { applied: false });
  const partial = await call("partial-remove", "setLabels", {
    applied: false,
    labels: ["first", "fail", "last"],
  });
  assert.equal(partial._tag, "Failure");
  assert.ok(
    !seen["candidates:partial-remove"].calls.some(([path]) =>
      path.endsWith("/last"),
    ),
  );
  for (const method of Object.keys(methods)) {
    const revision = () =>
      firstFrame(session, "pullRequests.subscribeRefreshes", {});
    const before = await revision();
    await call("refresh " + method, method);
    seen["candidates:refresh " + method].revisionDelta =
      (await revision()) - before;
    await call("wrong account " + method, method, {
      host: "github.com",
      expectedAccountId: "wrong",
    });
  }
  for (const method of ["requestReviewers", "setLabels"]) {
    const field = method === "setLabels" ? "labels" : "reviewers";
    await call(method + " empty", method, { [field]: [] });
    await call(method + " overflow", method, {
      [field]: Array(26).fill(method === "setLabels" ? "x" : reviewers[0]),
    });
  }
  for (const [method, op] of [
    ["reviewerCandidates", "ReviewerCandidates"],
    ["labelCandidates", "LabelCandidates"],
  ]) {
    for (const kind of ["nullRepo", "missingRoot", "graph"]) {
      fault(op, kind);
      await call(op + kind, method);
    }
  }
  fault("", "");
  const scopes = db
    .prepare(
      "SELECT scopes FROM auth_sessions WHERE revoked_at IS NULL LIMIT 1",
    )
    .get().scopes;
  db.exec("UPDATE auth_sessions SET scopes='[]'");
  try {
    for (const [method, fields] of Object.entries(methods)) {
      const denied = await firstFrame(session, "pullRequests." + method, {
        projectId: "local",
        repository: "Org/Repo",
        number,
        ...fields,
      });
      seen["candidates:scope " + method] = denied;
      assert.equal(
        denied.cause[0].error.requiredPermission,
        ["setLabels", "requestReviewers"].includes(method)
          ? "source-control:write"
          : "orchestration:read",
      );
    }
  } finally {
    db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
    setPermission("READ");
  }
}
