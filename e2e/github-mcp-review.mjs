import assert from "node:assert/strict";

export function mcpReviewDiff(req, res) {
  const match =
    /^\/repos\/Org\/Repo\/pulls\/(783[01])(?:\/files\?per_page=30&page=(\d+))?$/.exec(
      req.url,
    );
  if (!match) return false;
  const page = Number(match[2]);
  if (match[1] === "7830") {
    res.setHeader("content-type", "application/vnd.github.diff");
    res.end(
      [
        "diff --git a/previous b/current",
        "--- a/previous",
        "+++ b/current",
        "@@ -3,3 +4,3 @@",
        " context",
        "-removed",
        "+added",
        " next",
        "diff --git a/other b/other",
        "--- a/other",
        "+++ b/other",
        "@@ -1 +1 @@",
        "-line",
        "+++ b/current",
        "@@ -10 +11 @@",
        " context",
        "",
      ].join("\n"),
    );
  } else if (page) {
    res.setHeader("content-type", "application/json");
    res.end(
      JSON.stringify(
        Array.from({ length: 30 }, (_, i) => ({
          filename: "page-" + page + "-" + i,
          status: "added",
          patch: "@@ -0,0 +1 @@\n+line",
        })),
      ),
    );
  } else {
    res.writeHead(406, { "content-type": "application/json" });
    res.end('{"message":"use files"}');
  }
  return true;
}

export async function mcpReviewCases(request, actions, calls, seen) {
  const review = async (label, args) => {
    const at = calls.length;
    const result = await request("pull_request_review", args);
    const requests = calls
      .slice(at)
      .filter(([op]) => op !== "PullRequestsByHead");
    seen["mcp PR review " + label] = { result, requests };
    return result;
  };
  const ref = { number: 7800, verdict: "comment", body: "  note  " };
  const line = { path: "a\tb", line: 1, body: " change " };
  actions.setState({
    permission: "WRITE",
    update: true,
    auto: true,
    queue: false,
    status: "BLOCKED",
  });
  try {
    await review("missing verdict", {});
    await review("approval without revision", { verdict: "approve" });
    await review("invalid fields", {
      ...ref,
      number: 0,
      verdict: false,
      expectedHeadSha: " ",
      comments: [{}, null, { path: " ", line: 0, body: " ", side: "x" }],
    });
    await review("limit", { ...ref, comments: Array(51).fill(line) });
    await review("request changes without explanation", {
      ...ref,
      verdict: "request-changes",
      body: " ",
    });
    await review("default branch", { verdict: "comment", body: "text" });
    await review("pinned approval", {
      number: 7800,
      verdict: "approve",
      expectedHeadSha: "ABCDEF1",
    });
    await review("changed revision", {
      ...ref,
      verdict: "approve",
      expectedHeadSha: "1111111",
    });
    const inline = await review("old and new lines", {
      ...ref,
      comments: [
        { ...line, side: null, startLine: null, extra: true },
        { ...line, path: "gone", side: "old" },
      ],
    });
    assert.equal(inline.structuredContent?.number, ref.number);
    await review("range start absent", {
      ...ref,
      comments: [{ ...line, startLine: 77 }],
    });
    await review("range end absent", {
      ...ref,
      comments: [{ ...line, line: 4, startLine: 1 }],
    });
    const context = {
      ...ref,
      number: 7830,
      verdict: "request-changes",
      comments: [
        { path: "current", line: 6, startLine: 4, body: "new range" },
        {
          path: "current",
          line: 5,
          startLine: 3,
          side: "old",
          body: "old range",
        },
        { path: "current", line: 5, startLine: 5, body: "same line" },
      ],
    };
    assert.equal(
      (await review("context ranges after rename", context)).isError,
      false,
    );
    await review("source text is not a header", {
      ...ref,
      number: 7830,
      comments: [{ ...line, path: "current", line: 11 }],
    });
    const paged = { ...ref, number: 7831 };
    assert.equal(
      (
        await review("last allowed diff page", {
          ...paged,
          comments: [{ ...line, path: "page-10-2" }],
        })
      ).isError,
      false,
    );
    const beyond = await review("beyond page limit", {
      ...paged,
      comments: [{ ...line, path: "page-11-1" }],
    });
    assert.equal(beyond.isError, true);
    await review("diff unavailable", {
      ...ref,
      number: 7806,
      comments: [line],
    });
  } finally {
    actions.setState(undefined);
  }
}
