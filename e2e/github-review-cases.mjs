// Shared by the release-vs-Go discussion fixture. All GitHub traffic stays on its Unix socket.
import assert from "node:assert/strict";
const sha = "abcdef1234567890abcdef1234567890abcdef12";

function commits(next) {
  return {
    nodes: [
      {
        commit: {
          statusCheckRollup: {
            contexts: {
              nodes: [],
              pageInfo: { hasNextPage: !!next, endCursor: next },
            },
          },
        },
      },
    ],
  };
}

export function reviewFixture() {
  let scenario = "";
  function respond(req, res, json, adjustCore) {
    const op = json?.operationName,
      vars = json?.variables || {};
    const answer = (value, status = 200) => {
      res.writeHead(status, {
        "content-type": op
          ? "application/graphql-response+json"
          : "application/json",
      });
      res.end(JSON.stringify(value));
      return true;
    };
    if (op === "PullRequestCore") {
      let pr = {
        number: vars.number,
        title: "Change",
        url: "https://github.com/Org/Repo/pull/" + vars.number,
        body: "",
        isDraft: false,
        mergeable: "MERGEABLE",
        mergeStateStatus: "BLOCKED",
        reviewDecision: null,
        additions: 0,
        deletions: 0,
        changedFiles: 0,
        mergedAt: null,
        mergeCommit: null,
        mergedBy: null,
        closedAt: null,
        isCrossRepository: false,
        maintainerCanModify: true,
        headRepositoryOwner: null,
        headRepository: null,
        headRef: null,
        author: null,
        autoMergeRequest: null,
        headRefName: "feature",
        baseRefName: "main",
        headRefOid: sha,
        state: "CLOSED",
        createdAt: "2026-07-01T00:00:00Z",
        updatedAt: "2026-07-02T00:00:00Z",
        viewerCanUpdate: true,
        viewerDidAuthor: false,
        viewerCanUpdateBranch: true,
        baseRef: { compare: { behindBy: 2 } },
        reviewRequests: { nodes: [] },
        labels: { nodes: [] },
        commits: { nodes: [] },
      };
      if (scenario.startsWith("page")) pr.commits = commits("c1");
      if (scenario.startsWith("open")) pr.state = "OPEN";
      if (scenario.startsWith("openFork")) {
        pr.headRepositoryOwner = { __typename: "User", login: "owner" };
        pr.isCrossRepository = true;
      }
      if (scenario === "emptySha") pr.headRefOid = "";
      if (scenario === "missingPR") pr = null;
      const repo = {
        mergeCommitAllowed: true,
        squashMergeAllowed: false,
        rebaseMergeAllowed: true,
        autoMergeAllowed: true,
        viewerPermission: "READ",
        pullRequest: pr,
      };
      adjustCore?.(repo);
      const data = { repository: repo };
      if (scenario === "badCore") delete repo.mergeCommitAllowed;
      if (scenario === "partialRef")
        return answer({
          data,
          errors: [
            {
              type: "NOT_FOUND",
              message: "ref gone",
              path: ["repository", "pullRequest", "baseRef", "compare"],
            },
          ],
        });
      if (scenario === "hiddenReviewers" && vars.requestedReviewers !== 0)
        return answer({
          data,
          errors: [
            {
              type: "FORBIDDEN",
              message: "reviewers hidden",
              path: [
                "repository",
                "pullRequest",
                "reviewRequests",
                "nodes",
                0,
                "requestedReviewer",
              ],
            },
          ],
        });
      return answer({ data });
    }
    if (op === "PullRequestCheckContexts") {
      const next =
        scenario === "pageLimit"
          ? vars.after + "x"
          : scenario === "pageRepeat"
            ? vars.after
            : null;
      return answer({
        data: {
          repository: {
            pullRequest: {
              headRefOid: scenario === "pageMoved" ? "other" : sha,
              commits: commits(next),
            },
          },
        },
      });
    }
    if (op === "PullRequestHeads")
      return answer({
        data: {
          repository: {
            pullRequests: {
              nodes: [
                {
                  number: 209,
                  headRefOid: sha,
                  isCrossRepository: true,
                  headRepositoryOwner: { login: "owner" },
                },
              ],
              pageInfo: { hasNextPage: false, endCursor: null },
            },
          },
        },
      });
    if (req.url.includes("/actions/runs?")) {
      if (scenario === "openLimited")
        return answer({ message: "rate limit exceeded" }, 429);
      if (scenario === "openUnavailable")
        return answer({ message: "not accessible" }, 403);
      if (req.headers["if-none-match"] === '"review"') return answer({}, 304);
      res.setHeader("etag", '"review"');
      return answer({ workflow_runs: [] });
    }
    if (req.url.endsWith("/reviews")) {
      if (scenario === "transport") {
        req.socket.destroy();
        return true;
      }
      if (scenario === "unprocessable")
        return answer(
          {
            message: "Validation Failed",
            errors: [{ message: "line is not part of the diff" }],
          },
          422,
        );
      if (scenario === "denied") return answer({ message: "Forbidden" }, 403);
      if (scenario === "gone") return answer({}, 404);
      if (
        scenario === "appDenied" &&
        req.headers.authorization === "Bearer app"
      )
        return answer(
          { message: "Resource not accessible by integration" },
          403,
        );
      if (scenario === "emptyResponse") {
        res.writeHead(201);
        res.end();
        return true;
      }
      return answer({ id: 1 }, 201);
    }
    return false;
  }
  async function run({
    capture,
    seen,
    author,
    setToken,
    switchDuring,
    cancelReview,
  }) {
    const run = async (label, fields = {}, mode = "", ok) => {
      scenario = mode;
      const value = await capture(
        "review:" + label,
        {
          number: 209,
          verdict: "comment",
          body: " notes ",
          comments: [],
          ...fields,
        },
        "submitReview",
      );
      if (ok !== undefined)
        assert.equal(
          value._tag,
          ok ? "Success" : "Failure",
          label +
            " " +
            JSON.stringify(value) +
            " " +
            JSON.stringify(
              seen["review:" + label].calls.map((c) => [c[0], c[2]?.variables]),
            ),
        );
      // The release fetches up to three independent workflow reads concurrently.
      const calls = seen["review:" + label].calls;
      const start = calls.findIndex(
        (c) => c[0].includes("/actions/runs?") || c[0] === "PullRequestHeads",
      );
      if (start >= 0) {
        const reads = calls
          .slice(start)
          .filter(
            (c) =>
              c[0].includes("/actions/runs?") || c[0] === "PullRequestHeads",
          );
        calls.splice(
          start,
          reads.length,
          ...reads.sort((a, b) => a[0].localeCompare(b[0])),
        );
      }
      scenario = "";
    };
    const added = { kind: "added", newLine: 5 },
      deleted = { kind: "deleted", oldLine: 5 };
    const context = { kind: "context", oldLine: 2, newLine: 7, side: "left" };
    const line = (position, startPosition) => ({
      path: " new.txt ",
      oldPath: "old.txt",
      body: "  \u884c\u5185  ",
      position,
      startPosition,
    });
    for (const verdict of ["comment", "approve", "request-changes"]) {
      await run(verdict, { verdict }, "", true);
      await run(
        verdict + "Empty",
        { verdict, body: "  " },
        "",
        verdict === "approve",
      );
    }
    await run(
      "lineRanges",
      {
        body: "",
        comments: [
          line(added),
          line(deleted),
          line(added, added),
          line(added, deleted),
          line(context),
          line({ ...context, side: "right" }, context),
        ],
      },
      "",
      true,
    );
    await run("badLine", { comments: [line({ kind: "added", newLine: 0 })] });
    await run("unknownPosition", { comments: [line({ kind: "typo" })] });
    await run("badVerdict", { verdict: "dismiss" });
    await run("missingDrafts", { comments: undefined });
    await run("nullStart", { comments: [line(added, null)] });
    await run("badSummary", { body: "x".repeat(65537) });
    author(true);
    for (const verdict of ["approve", "request-changes", "comment"])
      await run("author" + verdict, { verdict }, "", verdict === "comment");
    author(false);
    for (const [label, value, mode, ok] of [
      ["sha", sha, "", true],
      ["short", "ABCDEF1", "", true],
      ["six", "ABCDEF", "", false],
      ["stale", "123abcd", "", false],
      ["emptySha", sha, "emptySha", false],
      ["missingPR", sha, "missingPR", false],
      ["badCore", sha, "badCore", false],
      ["page", sha, "page", true],
      ["pageRepeat", sha, "pageRepeat", true],
      ["pageLimit", sha, "pageLimit", true],
      ["pageMoved", sha, "pageMoved", false],
      ["open", sha, "open", true],
      ["revalidation", sha, "open", true],
      ["openFork", sha, "openFork", true],
      ["openUnavailable", sha, "openUnavailable", true],
      ["partial", sha, "partialRef", true],
      ["hidden", sha, "hiddenReviewers", true],
      ["cachedHidden", sha, "", true],
    ])
      await run(label, { expectedHeadSha: value }, mode, ok);
    for (const mode of [
      "emptyResponse",
      "unprocessable",
      "denied",
      "gone",
      "transport",
      "appDenied",
    ])
      await run(mode, {}, mode);
    await run(
      "appPinned",
      { host: "github.com", expectedAccountId: "2" },
      "appDenied",
      false,
    );
    for (const pinned of [true, false]) {
      await setToken("new");
      await switchDuring(
        "PullRequestCore",
        () =>
          run(
            "switch" + pinned,
            {
              expectedHeadSha: sha,
              ...(pinned ? { host: "github.com", expectedAccountId: "4" } : {}),
            },
            "",
            true,
          ),
        "manual",
      );
    }
    await cancelReview("PullRequestCore");
    await cancelReview("/repos/Org/Repo/pulls/209/reviews");
    await run("retryAfterCancel", { expectedHeadSha: sha }, "", true);
    await setToken("");
    await run("openLimited", { expectedHeadSha: sha }, "openLimited", false);
    await setToken("new");
    await run("hostStillPaused", { expectedHeadSha: sha }, "", false);
    await run(
      "pinnedSeparateScope",
      { expectedHeadSha: sha, host: "github.com", expectedAccountId: "4" },
      "",
      true,
    );
  }
  return {
    respond,
    run,
    setScenario(value) {
      scenario = value;
    },
  };
}
