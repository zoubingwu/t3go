import assert from "node:assert/strict";

const instant = "2025-01-03T12:00:00Z";
function row(repository, number, stats) {
  return {
    __typename: "PullRequest",
    number,
    title: "Listing " + number,
    url: "https://github.com/" + repository + "/pull/" + number,
    author: {
      __typename: "User",
      login: number % 2 ? "personal" : "another",
      avatarUrl: "",
      name: null,
    },
    headRefName: "topic-" + number,
    baseRefName: "main",
    state: "OPEN",
    isDraft: number % 2 === 1,
    mergeable: "MERGEABLE",
    reviewDecision: null,
    latestReviews: {
      nodes: [{ state: "APPROVED", author: null, isMinimized: false }],
    },
    createdAt: instant,
    updatedAt: instant,
    mergedAt: null,
    repository: { nameWithOwner: repository },
    labels: { nodes: [{ name: " bug ", color: "", description: " Bug " }] },
    reviewRequests: {
      nodes: [{ requestedReviewer: { __typename: "User", login: "personal" } }],
    },
    commits: {
      nodes: [{ commit: { statusCheckRollup: { state: "SUCCESS" } } }],
    },
    ...(stats ? { additions: number, deletions: 2 } : {}),
  };
}

export function listResponse(op, vars, mode, res) {
  if (op === "PullRequestStackMembership") {
    const data = {};
    for (const key of Object.keys(vars).filter((k) => k.endsWith("_number"))) {
      data[key.replace(/number$/, "repository")] = {
        pullRequest: {
          stack: { number: 2, size: 3, baseRefName: "main" },
          stackEntry: { position: 1 },
        },
      };
    }
    return { data };
  }
  const { first, q = "", name, stats, after } = vars;
  const repos = [...q.matchAll(/repo:([\w./-]+)/g)].map((m) => m[1]);
  let rows = (name ? ["Org/" + name] : repos).flatMap((repo, i) =>
    Array.from({ length: 4 }, (_, n) => row(repo, 901 + i * 10 + n, stats)),
  );
  if (q.includes('"bad row"')) rows.unshift(null, { title: "malformed" });
  if (q.includes('"empty"')) rows = [];
  if (q.includes('"denied"'))
    return { errors: [{ type: "NOT_FOUND", message: "unavailable" }] };
  if (repos.length > 1 && q.includes('"silent"'))
    rows = rows.filter((r) => r.repository.nameWithOwner === repos[0]);
  if (!name && mode === "unindexed") rows = [];
  if (!name && mode === "service unavailable") {
    res.statusCode = 503;
    return { message: "temporarily unavailable" };
  }
  if (q.includes('"many"'))
    rows = Array.from({ length: 240 }, (_, i) =>
      row(repos[0], 1000 + i, stats),
    );
  if (q.includes('"single pages"')) {
    if (!stats)
      return {
        errors: [{ type: "FORBIDDEN", message: "search across failed" }],
      };
    rows = Array.from({ length: 30 }, (_, i) => row(repos[0], 2100 + i, stats));
  }
  if (q.includes('"stale list"')) rows = [row(repos[0], 2300, stats)];
  const start = Number(after ?? 0);
  const nodes = rows.slice(start, start + first);
  if (q.includes('"short page"') && nodes.length > 1) nodes.length = 1;
  const more = start + nodes.length < rows.length;
  const page = {
    nodes,
    pageInfo: {
      hasNextPage: more,
      endCursor: more ? String(start + nodes.length) : null,
    },
  };
  return {
    data:
      op === "PullRequestList"
        ? { repository: { pullRequests: page } }
        : { search: page },
  };
}

export async function listCases({
  capture,
  c,
  seen,
  db,
  session,
  firstFrame,
  block,
  setListingMode,
  calls,
  until,
}) {
  async function read(label, input) {
    const key = "PR list " + label;

    const result = await capture(key, { state: "all", ...input }, "list");
    const stamps = result.value?.entries?.map((e) => e.observedAt) ?? [];
    for (const e of result.value?.entries ?? []) {
      assert.ok(e.observedAt > 0 && e.observedAt <= Date.now());
      e.observedAt = "<observed>";
    }
    // Independent host searches may complete in either order.
    if (input.projectId === undefined && Object.hasOwn(input, "projectId"))
      seen[key].calls.sort((a, b) =>
        JSON.stringify(a).localeCompare(JSON.stringify(b)),
      );
    return { result, stamps };
  }
  setListingMode("unindexed");
  const fallback = await read("unindexed repository", {
    projectId: "stats-b",
    state: "open",
    limit: 2,
  });
  setListingMode("");
  assert.ok(
    seen["PR list unindexed repository"].calls.some(
      (call) => call[0] === "PullRequestList",
    ),
  );
  assert.equal(fallback.result.value.entries.length, 2);
  assert.deepEqual(fallback.result.value.nextCursors, {});
  for (const [label, input] of [
    ["empty scope", { projectIds: [] }],
    ["missing", { projectId: "missing" }],
    ["bad state", { state: "other" }],
    ["blank cursor key", { cursors: { "  ": "broken" } }],
    [
      "spaced cursor key",
      { cursors: { "  github.com org/repo  ": instant + "|0|" } },
    ],
    ["bad limit", { limit: 0 }],
    ["bad cursor", { cursors: { else: "broken" } }],
    ["unknown valid cursor", { cursors: { else: instant + "|1|42" } }],
    ["empty cursors", { cursors: {} }],
    ["invalid filters", { filters: { draft: "true" } }],
  ])
    await read(label, input);
  const first = await read("first", { limit: 2 });
  assert.equal(first.result.value.entries.length, 2);
  assert.equal(first.result.value.truncated, true);
  const repeated = await read("cached", {
    limit: 2,
    involvement: null,
    filters: null,
    projectIds: null,
  });
  assert.deepEqual(first.stamps, repeated.stamps);
  assert.equal(seen["PR list cached"].calls.length, 0);
  const next = await read("continuation", {
    limit: 2,
    cursors: first.result.value.nextCursors,
  });
  assert.deepEqual(
    next.result.value.entries.map((e) => e.number),
    [903, 904],
  );
  await capture("PR list seeded preview", { number: 901 }, "preview");
  assert.equal(seen["PR list seeded preview"].calls.length, 0);
  for (const [label, input] of [
    ["all hosts", { projectId: undefined }],
    [
      "filtered hosts",
      {
        projectId: undefined,
        host: "GITHUB.COM",
        projectIds: ["local", "stats-b", "stats-dup"],
      },
    ],
    [
      "reordered projects",
      {
        projectId: undefined,
        host: "GITHUB.COM",
        projectIds: ["stats-dup", "stats-b", "local"],
      },
    ],
    [
      "filters",
      {
        involvement: "authored",
        state: "closed",
        query: 'a "word" \\ repo:x/x',
        filters: {
          author: "@me",
          draft: "only",
          checks: "passing",
          review: "approved",
          labels: [["bug", "b"]],
          excludedLabels: ["z", 'a"b'],
        },
      },
    ],
    ["review requested", { involvement: "reviewing", state: "open" }],
    ["row exclusions", { filters: { excludedLabels: ["Bug"] } }],
    ["no review", { filters: { review: "none" } }],
    ["bad rows", { limit: 3, query: "bad row" }],
    [
      "silent repo",
      { projectId: undefined, host: "github.com", query: "silent", limit: 2 },
    ],
    ["empty search", { query: "empty" }],
    ["access hint", { query: "denied" }],
    ["merged", { state: "merged" }],
    [
      "utc offset cursor",
      {
        cursors: {
          "github.com org/repo":
            "2025-01-01T00:00:00.12+07:00|0001|002,2|more+abc",
        },
      },
    ],
    [
      "nullable",
      { filters: { author: null }, involvement: null, projectIds: null },
    ],
  ])
    await read(label, input);
  await c.call("pullRequests.invalidate", {});
  await read("global invalidation", { limit: 2 });
  for (const mode of ["unindexed", "service unavailable"]) {
    setListingMode(mode);
    await c.call("pullRequests.invalidate", {});
    // A truncated across-host search always falls back for a silent first-page repo.
    await read(mode, {
      projectId: "stats-b",
      state: "open",
      involvement: "reviewing",
      limit: 1,
    });
    setListingMode("");
  }
  const many = await read("large search first", { query: "many", limit: 500 });
  assert.equal(many.result.value.entries.length, 100);
  await read("large search continuation", {
    query: "many",
    limit: 500,
    cursors: many.result.value.nextCursors,
  });
  await read("short search page", { query: "short page", limit: 3 });
  await read("skip filtered rows across pages", {
    query: "single pages",
    limit: 2,
    filters: { draft: "only" },
  });
  await read("five empty filtered pages", {
    query: "single pages",
    limit: 2,
    filters: { excludedLabels: ["bug"] },
  });
  await block("PullRequestSearch", async (entered, release) => {
    const stream = c.stream("pullRequests.list", {
      projectId: "local",
      state: "open",
      query: "cancelled",
    });
    await entered;
    stream.stop();
    await until(() => stream.exit(), "cancel list read");
    seen["PR list cancelled"] = stream.exit().cause[0]._tag;
    release();
  });
  await read("replacement read", { query: "cancelled", state: "open" });
  await block("PullRequestSearch", async (entered, release) => {
    const pending = c.call("pullRequests.list", {
      projectId: "local",
      state: "open",
      query: "stale list",
    });
    await entered;
    await c.call("pullRequests.invalidate", {});
    release();
    assert.equal((await pending)._tag, "Success");
  });
  await capture("PR list invalidated preview", { number: 2300 }, "preview");
  assert.equal(seen["PR list invalidated preview"].calls.length, 1);
  const start = calls.length;
  await block("PullRequestSearch", async (entered, release) => {
    const params = {
      state: "closed",
      projectId: "local",
      query: "deduplicated",
    };
    const a = c.call("pullRequests.list", params);
    await entered;
    const b = c.call("pullRequests.list", params);
    release();
    const results = await Promise.all([a, b]);
    assert.deepEqual(results[0], results[1]);
  });
  seen["PR list overlapping readers"] = calls.slice(start).map((row) => row[0]);
  assert.deepEqual(seen["PR list overlapping readers"], ["PullRequestSearch"]);
  const configure = async (enabled) => {
    const saved = await c.call("server.updateSettings", {
      patch: {
        sourceControlHosts: {
          github: { hosts: { "github.com": { enabled } } },
        },
      },
    });
    assert.equal(saved._tag, "Success");
    await c.call("pullRequests.invalidate", {});
  };
  await configure(false);
  const signedOut = await read("disabled host", { state: "open" });
  assert.equal(
    signedOut.result.cause[0].error._tag,
    "PullRequestUnavailableError",
  );
  await read("only one host readable", { projectId: undefined, state: "open" });
  await read("disabled host but no selected repositories", {
    state: "open",
    cursors: {},
  });
  await configure(true);
  await read("host reenabled", { state: "open" });
  db.exec("UPDATE auth_sessions SET scopes='[]'");
  seen["PR list denied scope"] = await firstFrame(
    session,
    "pullRequests.list",
    { state: "all" },
  );
}
