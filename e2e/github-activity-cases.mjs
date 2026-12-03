import assert from "node:assert/strict";
import { firstFrame, until } from "./server-fixture.mjs";
import { threadCommentResponse } from "./github-thread-comment-cases.mjs";

const page = (nodes = [], after = null) => ({
  nodes,
  pageInfo: { hasNextPage: after !== null, endCursor: after },
});
const actor = (login, avatarUrl = "", kind = "User") => ({
  __typename: kind,
  login,
  avatarUrl,
  name: login,
});
const at = "2026-07-01T10:00:00Z";
const remark = {
  id: "issue",
  author: actor("helper"),
  body: "main",
  createdAt: at,
  lastEditedAt: null,
  url: "issue-url",
  isMinimized: false,
};
const verdict = {
  ...remark,
  id: "review",
  state: "DISMISSED",
  body: "<!-- bot-only -->",
  submittedAt: at,
};
const commit = {
  id: "CommitId",
  oid: "abc12345".repeat(5),
  messageHeadline: "From activity",
  committedDate: at,
  parents: { totalCount: 1 },
  authors: page([{ name: null, email: "user@host", user: null }]),
};
const groups = [
  {
    content: "HEART",
    viewerHasReacted: true,
    reactors: { totalCount: 2, nodes: [actor("viewer"), actor("friend")] },
  },
];
function thread(id) {
  const { data } = threadCommentResponse({ threadId: id });
  const comments = data.node.comments;
  return {
    id,
    path: " change.go ",
    isResolved: true,
    isOutdated: true,
    line: 0,
    diffSide: "LEFT",
    comments: { ...comments, totalCount: 6 },
  };
}
function threadOverview(rich) {
  const empty = page();
  const pr = {
    author: null,
    reactionGroups: [],
    viewerCanUpdate: true,
    viewerDidAuthor: false,
    comments: empty,
    reviews: empty,
    reviewRequests: empty,
    latestReviews: empty,
    reviewDismissals: empty,
    commits: empty,
    reviewThreads: { ...empty, totalCount: 0 },
  };
  if (!rich) return pr;
  Object.assign(pr, {
    author: actor("helper", "a.png", "Bot"),
    reactionGroups: groups,
    reviewRequests: page([
      {
        requestedReviewer: {
          __typename: "Team",
          combinedSlug: "org/team",
          teamName: "Team",
          teamAvatarUrl: null,
        },
      },
      { requestedReviewer: actor("reader", "reader.png") },
    ]),
    latestReviews: page([
      {
        state: "APPROVED",
        isMinimized: false,
        author: actor("reader", "later.png"),
      },
      { state: "COMMENTED", isMinimized: true, author: actor("hidden") },
    ]),
    comments: page([
      {
        id: "issue",
        lastEditedAt: "edited",
        author: actor("helper", "b.png", "Bot"),
        reactionGroups: groups,
      },
    ]),
    commits: page([
      {
        commit: {
          ...commit,
          messageHeadline: "From reviews",
          authors: page([
            { name: "Author", user: { login: "helper" }, avatarUrl: "" },
          ]),
        },
      },
    ]),
    reviewThreads: {
      ...page([thread("thread-1")], "more threads"),
      totalCount: 2,
    },
    reviewDismissals: page([], "dismissals"),
  });
  return pr;
}

export function activityResponse(scenario, req, res, json) {
  const op = json?.operationName;
  if (
    op === "PullRequestCore" &&
    ["low balance", "no balance"].includes(scenario)
  ) {
    res.setHeader("x-ratelimit-resource", "graphql");
    res.setHeader("x-ratelimit-limit", "100");
    res.setHeader(
      "x-ratelimit-remaining",
      scenario === "low balance" ? "5" : "0",
    );
    res.setHeader("x-ratelimit-reset", "2147483647");
    return false;
  }
  if (op === "ReviewThreads" && scenario === "thread limited") {
    res.writeHead(429, {
      "content-type": "application/json",
      "retry-after": "30",
    });
    res.end(JSON.stringify({ message: "rate limit exceeded" }));
    return true;
  }
  if (
    !scenario ||
    ![
      "PullRequestActivity",
      "ReviewThreads",
      "ReviewThreadPages",
      "ReviewDismissals",
      "PullRequestCommitStats",
    ].includes(op)
  )
    return false;
  const v = json.variables;
  const rich = scenario === "rich" || scenario === "stats failure";
  const send = (data, errors) => {
    res.writeHead(200, { "content-type": "application/graphql-response+json" });
    res.end(JSON.stringify({ data, ...(errors ? { errors } : {}) }));
    return true;
  };
  if (op === "PullRequestCommitStats") {
    return send(
      scenario === "stats failure"
        ? {}
        : {
            nodes: [
              {
                __typename: "Commit",
                oid: commit.oid,
                additions: 42,
                deletions: -1,
              },
            ],
          },
    );
  }
  const result = (pr) => ({
    repository: { pullRequest: pr },
    viewer: { login: "Viewer" },
  });
  if (op === "ReviewDismissals")
    return send(
      result({
        timelineItems: page(
          [
            {
              __typename: "ReviewDismissedEvent",
              dismissalMessage: " restored reason ",
              review: { id: "review" },
            },
          ],
          "dismissals",
        ),
      }),
    );
  if (op === "ReviewThreadPages") {
    const rows = rich
      ? [{ ...thread("thread-2"), line: 4, diffSide: "RIGHT" }]
      : [];
    return send(
      result({
        reviewThreads: { ...page(rows, rich ? null : "repeat"), totalCount: 2 },
      }),
    );
  }
  if (op === "ReviewThreads") {
    if (scenario === "thread failure")
      return send({ repository: null, viewer: { login: "Viewer" } });
    if (scenario === "forbidden reviewer" && v.requestedReviewers !== 0)
      return send(null, [
        {
          type: "FORBIDDEN",
          message: "hidden reviewer",
          path: [
            "repository",
            "pullRequest",
            "reviewRequests",
            "nodes",
            1,
            "requestedReviewer",
          ],
        },
      ]);
    const pr = threadOverview(rich);
    if (scenario === "thread limit")
      pr.reviewThreads = { ...page([], "repeat"), totalCount: 20 };
    return send(result(pr));
  }
  if (scenario === "missing") return send(result(null));
  if (scenario === "bad data") return send(result({ commits: {} }));
  if (scenario === "blank comment")
    return send(result({ comments: page([{ ...remark, id: " " }]) }));
  const pr = {
    author: null,
    commits: page(),
    comments: page(),
    reviews: page(),
  };
  if (scenario === "mcp long comments")
    pr.comments = page(
      [0, 1, 2].map((i) => ({
        ...remark,
        id: "long" + i,
        body: "\u4e2d🎨".repeat(5100),
      })),
    );
  if (rich || scenario === "thread failure") {
    pr.author = actor("helper");
    pr.commits = page([
      { commit },
      {
        commit: {
          ...commit,
          id: "MergeId",
          oid: "merge",
          parents: { totalCount: 2 },
        },
      },
    ]);
    pr.comments = v.head
      ? page(
          [remark, { ...remark, id: "hidden", isMinimized: true }],
          "comments.2",
        )
      : page([
          { ...remark, id: "late", createdAt: "2026-08-01", body: " later " },
        ]);
    pr.reviews = v.head
      ? page([
          verdict,
          { ...verdict, id: "empty", body: " ", state: "COMMENTED" },
          { ...verdict, id: "pending", submittedAt: null },
        ])
      : undefined;
  }
  if (scenario === "comment limit") pr.reviews = page([], "repeat");
  return send(result(pr));
}

export async function activityCases({
  c,
  capture,
  block,
  calls,
  seen,
  set,
  session,
  db,
}) {
  const ref = { projectId: "local", repository: "Org/Repo", number: 7601 };
  const read = async (label, number = ref.number, fields = {}) => {
    const key = "activity " + label;
    const result = await capture(key, { number, ...fields }, "activity");
    // The two page streams and commit stats run independently. Preserve order within each operation.
    seen[key].calls.sort(([a], [b]) => a.localeCompare(b));
    return result;
  };
  const readWithReviewStarted = async (label, number) => {
    let result;
    await block("PullRequestActivity", async (entered, release) => {
      const before = calls.length;
      const pending = read(label, number);
      try {
        await entered;
        await until(() => calls.slice(before).some(([op, , query]) =>
          op === "ReviewThreads" && query.variables.number === number
        ), "concurrent review lookup");
      } finally {
        release();
        result = await pending;
      }
    });
    return result;
  };
  try {
    set("rich");
    const rich = await read("rich");
    assert.equal(rich._tag, "Success", JSON.stringify(rich));
    const activity = rich.value;
    assert.equal(activity.reviewThreads.length, 2, JSON.stringify(activity));
    assert.equal(activity.commentCount, 13);
    assert.equal(
      activity.comments.find((c) => c.id === "review").body,
      "restored reason",
    );
    assert.deepEqual(
      activity.commits.map((c) => [
        c.messageHeadline,
        c.additions,
        c.deletions,
      ]),
      [["From reviews", 42, 0]],
    );
    assert.equal(activity.author.isBot, true);
    assert.equal(activity.commentsTruncated, true);
    await read("warm");
    assert.equal(seen["activity warm"].calls.length, 0);
    let number = 7602;
    for (const scenario of [
      "thread failure",
      "missing",
      "bad data",
      "blank comment",
      "thread limit",
      "comment limit",
      "stats failure",
      "forbidden reviewer",
    ]) {
      set(scenario);
      // A failed conversation cancels its sibling. Let both reach the fixture before replying.
      const run = ["missing", "bad data", "blank comment"].includes(scenario) ? readWithReviewStarted : read;
      const result = await run(scenario, number++);
      if (scenario === "thread failure") {
        assert.equal(result.value.reviewThreadsTruncated, true);
        assert.equal(result.value.commits.length, 2);
      }
      if (scenario === "thread limit" || scenario === "comment limit")
        assert.equal(result.value.commentsTruncated, true);
    }
    const refused = number - 1;
    await c.call("pullRequests.invalidate", {
      reference: { ...ref, number: refused },
    });
    await read("hidden reviewer remembered", refused);
    const again = seen["activity hidden reviewer remembered"].calls.filter(
      ([op]) => op === "ReviewThreads",
    );
    assert.deepEqual(
      again.map((call) => call[2].variables.requestedReviewers),
      [0],
    );
    set("empty");
    for (const [name, input] of [
      ["files", { reference: ref, filesViewedOnly: true }],
      ["global", {}],
      ["self", { reference: ref }],
    ]) {
      await c.call("pullRequests.invalidate", input);
      await read("invalidate " + name);
      assert.equal(
        seen["activity invalidate " + name].calls.length,
        name === "self" ? 2 : 0,
      );
    }
    await read("missing project", ref.number, { projectId: "unknown" });
    await read("bad pin", ref.number, {
      host: "github.com",
      expectedAccountId: "wrong",
    });
    await block("PullRequestActivity", async (entered, release) => {
      const before = calls.length;
      const start = () =>
        c.call("pullRequests.activity", { ...ref, number: 7701 });
      const a = start();
      await entered;
      const b = start();
      release();
      const result = await Promise.all([a, b]);
      assert.deepEqual(result[0], result[1]);
      seen["activity shared lookup"] = calls
        .slice(before)
        .map(([op]) => op)
        .sort();
      assert.deepEqual(seen["activity shared lookup"], [
        "PullRequestActivity",
        "ReviewThreads",
      ]);
    });
    await block("PullRequestActivity", async (entered, release) => {
      const stream = c.stream("pullRequests.activity", {
        ...ref,
        number: 7702,
      });
      await entered;
      stream.stop();
      await until(() => stream.exit(), "activity cancelled");
      seen["activity interrupted"] = stream.exit().cause[0]._tag;
      release();
    });
    await read("retry cancellation", 7702);
    set("thread limited");
    const limited = await read("review threads rate limited", 7710);
    assert.equal(limited._tag, "Failure");
    const seedBalance = async (label, number) => {
      set(label);
      const key = "activity " + label;
      const result = await capture(key, { number }, "detail");
      assert.equal(result._tag, "Success", JSON.stringify(result));
      assert.equal(typeof result.value.workspaceRoot, "string");
      assert.ok(Number.isSafeInteger(result.value.observedAt));
      result.value.workspaceRoot = "<checkout>";
      result.value.observedAt = "<time>";
      seen[key].calls.sort(([a], [b]) => a.localeCompare(b));
      assert.ok(seen[key].calls.some(([op]) => op === "PullRequestCore"));
    };
    await seedBalance("low balance", 7711);
    const reserved = await read("interactive quota", 7712);
    assert.equal(reserved._tag, "Success");
    const checks = await capture(
      "activity ordinary quota",
      { number: 7713 },
      "checks",
    );
    assert.equal(checks._tag, "Failure");
    assert.equal(seen["activity ordinary quota"].calls.length, 0);
    await seedBalance("no balance", 7714);
    const exhausted = await read("exhausted quota", 7715);
    assert.equal(exhausted._tag, "Failure");
    assert.equal(seen["activity exhausted quota"].calls.length, 0);
    db.exec("UPDATE auth_sessions SET scopes='[]'");
    const denied = await firstFrame(session, "pullRequests.activity", ref);
    assert.equal(
      denied.cause[0].error.requiredPermission,
      "orchestration:read",
    );
    seen["activity scope"] = denied;
  } finally {
    set("");
  }
}
