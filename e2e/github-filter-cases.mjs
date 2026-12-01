import assert from "node:assert/strict";
import { firstFrame, until } from "./server-fixture.mjs";

export function filterResponse(op, vars) {
  const { name, query, q, exact, number } = vars;
  if (query === "fail" && name === "Second")
    return { errors: [{ message: "unavailable", type: "FORBIDDEN" }] };
  const pageInfo = {
    hasNextPage: query === "truncated" || q?.includes('"truncated"') === true,
  };
  if (op === "RepositoryLabels") {
    const nodes =
      query === "many"
        ? Array.from({ length: 103 }, (_, i) => ({
            name: "many " + i,
            color: "123456",
          }))
        : [
            { name: " bug fix ", color: " 111aaa " },
            { name: "a BUG", color: " " },
            null,
            { name: "bug", color: name },
            { name: " Étoile ", color: "ffee00" },
            { name: "Etoile", color: "FFCC00" },
            { name: " ", color: "aaa" },
            { name: "Only " + name, color: "eeff11" },
            { name: "fail " + name, color: "eeff11" },
          ];
    return { data: { repository: { labels: { pageInfo, nodes } } } };
  }
  if (op === "RepositoryAuthors") {
    const actor = (login, name) => ({ login, name, avatarUrl: " avatar " });
    return {
      data: {
        repository: {
          mentionableUsers: {
            pageInfo,
            nodes: [
              actor("omega", " Alice "),
              actor(" alice ", "A"),
              actor(" Alice2", "Last"),
              actor("another", "Not Alice"),
              null,
              actor("ALICE", "duplicate"),
              actor("o-" + name, null),
              actor(" ", null),
            ],
          },
        },
      },
    };
  }
  if (exact && number === 99)
    return {
      errors: [
        {
          type: "NOT_FOUND",
          message: "missing",
          path: ["repository", "issueOrPullRequest"],
        },
      ],
    };
  if (exact && number === 98)
    return {
      errors: [
        {
          type: "FORBIDDEN",
          message: "unreadable",
          path: ["repository", "issueOrPullRequest"],
        },
      ],
    };
  const issue = (number, title) => ({
    __typename: "Issue",
    number,
    title,
    issueState: "OPEN",
  });
  const pull = (number, title, state) => ({
    __typename: "PullRequest",
    number,
    title,
    pullRequestState: state,
  });
  return {
    data: {
      search: {
        pageInfo,
        nodes: [
          pull(22, "topic branch", "MERGED"),
          issue(4, "topic"),
          { __typename: "User" },
          null,
          pull(42, "done", "CLOSED"),
          issue(2, "find topic"),
          issue(521, "99"),
          issue(21, "Titled " + name),
          issue(q.includes('"invalid"') ? 0 : 3, "invalid"),
        ],
      },
      ...(exact
        ? { repository: { issueOrPullRequest: issue(number, " exact ") } }
        : {}),
    },
  };
}

export async function filterCases({ c, db, session, capture, seen, block }) {
  const read = async (label, kind, patch = {}) => {
    const name = "filter " + label;
    const result = await capture(
      name,
      { projectId: undefined, kind, ...patch },
      "filterOptions",
    );
    seen[name].calls.sort((a, b) => {
      const k = (x) => x[2]?.variables?.name ?? "";
      return k(a).localeCompare(k(b));
    });
    return result;
  };
  await read("no projects", "labels", { projectIds: [] });
  await read("unknown project", "authors", { projectId: "missing" });
  await read("host mismatch", "references", {
    projectId: "local",
    host: "example.ghe.com",
  });
  await read("disjoint scopes", "labels", {
    projectId: "stats-b",
    projectIds: ["local"],
  });
  const all = await read("all labels", "labels");
  assert.equal(all.value.labels.filter((x) => x.name === "bug").length, 1);
  assert.equal(seen["filter all labels"].calls.length, 3);
  await read("one host", "labels", { host: " GitHub.COM " });
  await read("one checkout", "labels", { projectId: "stats-dup" });
  await read("all checkouts one repo", "labels", {
    projectIds: ["stats-dup", "local"],
  });
  await read("repeat directly", "labels", {
    projectIds: ["stats-dup", "local"],
  });
  const label = await read("rank labels", "labels", { query: " BUG " });
  assert.deepEqual(
    label.value.labels.map((x) => x.name),
    ["bug", "bug fix", "a BUG"],
  );
  const many = await read("limit", "labels", {
    query: "many",
    projectId: "local",
  });
  assert.equal(many.value.labels.length, 100);
  assert.equal(many.value.truncated, true);
  await read("upstream truncated", "labels", { query: "truncated" });
  await read("partial warehouse", "labels", { query: "fail" });
  await read("all authors", "authors");
  await read("login and display name", "authors", { query: "alice" });
  for (const [label, query, sigil] of [
    ["all references", null, "#"],
    ["host order", "topic", "#"],
    ["other sigil", "topic", "!"],
    ["exact", "22", "#"],
    ["prefix", "2", "#"],
    ["leading zeros", "022", "#"],
    ["no exact match", "99", "#"],
    ["exact forbidden", "98", "#"],
    ["zero", "0", "#"],
    ["max int", "2147483647", "#"],
    ["overflow", "2147483648", "#"],
    ["quoted text", 'Title "x" \\ label:bug', "#"],
    ["bad response", "invalid", "#"],
    ["long query", "q".repeat(101), "#"],
    ["blank", " ", "#"],
    ["bad sigil", "2", "@"],
  ])
    await read(label, "references", { query, sigil, projectId: "local" });
  await read("nullable optionals", "authors", {
    query: null,
    host: null,
    projectIds: null,
  });
  await read("too many projects", "labels", {
    projectIds: Array(101).fill("local"),
  });
  await read("bad kind", "wrong");
  await block("RepositoryAuthors", async (entered, release) => {
    const stream = c.stream("pullRequests.filterOptions", {
      projectId: "local",
      kind: "authors",
    });
    await entered;
    stream.stop();
    await until(() => stream.exit(), "filter cancellation");
    seen["filter cancellation"] = stream.exit().cause[0]._tag;
    release();
  });
  await read("after cancel", "authors", { projectId: "local" });
  db.exec("ALTER TABLE projection_projects RENAME TO held_filter_projects");
  try {
    await read("project store list error", "labels");
    await read("project store get error", "authors", { projectId: "local" });
  } finally {
    db.exec("ALTER TABLE held_filter_projects RENAME TO projection_projects");
  }
  db.exec("UPDATE auth_sessions SET scopes='[]'");
  const denied = await firstFrame(session, "pullRequests.filterOptions", {
    kind: "authors",
  });
  assert.equal(denied.cause[0].error.requiredPermission, "orchestration:read");
  seen["filter scope"] = denied;
}
