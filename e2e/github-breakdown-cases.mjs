// Exercise the PR's per-file line counts through a local GitHub socket.
import assert from "node:assert/strict";
import { firstFrame, until } from "./server-fixture.mjs";

export function breakdownResponse({ number, after }) {
  const paths = [
    "src/main.ts",
    "requirements-dev.txt",
    "Mockup.ts",
    "Latest.java",
    "src/api.pb.go",
    "tests/generated/test.ts",
    "fixtures/PNPM-LOCK.YAML",
    "testdata/file.txt",
    "src/MockClock.ts",
    "tests/a.snap",
    "tests/notes.md",
    "src/controller_test.go",
    "src/ParserTest.java",
    "docs/guide.MDX",
    "news.txt",
    "",
    null,
  ];
  if (number === 744) return { data: { repository: null } };
  if (number === 749) return { data: { repository: {} } };
  const nodes = after
    ? [{ path: "src/second.go", additions: 3, deletions: 1 }]
    : paths.map((path) =>
        path === null ? null : { path, additions: 2, deletions: 1 },
      );
  if (number === 748)
    nodes.push({ path: "negative.go", additions: -200, deletions: 0 });
  let next = null;
  if (number === 742 || number === 746) next = after ? null : "p2";
  if (number === 743) next = "repeated";
  if (number === 745) next = (after ?? "") + "a";
  return {
    data: {
      repository: {
        pullRequest: {
          files: {
            nodes,
            pageInfo: { endCursor: next, hasNextPage: next !== null },
          },
        },
      },
    },
  };
}

export async function breakdownCases({
  session,
  db,
  c,
  capture,
  seen,
  calls,
  block,
}) {
  const method = "changeBreakdown";
  const ref = { projectId: "local", repository: "Org/Repo" };
  const call = (label, number, fields = {}) =>
    capture("file stats " + label, { number, ...fields }, method);
  const read = await call("buckets", 741);
  const counts = (n) => ({ additions: n * 2, deletions: n });
  assert.deepEqual(read.value, {
    code: counts(4),
    generated: counts(3),
    mocks: counts(3),
    tests: counts(3),
    docs: counts(2),
  });
  await call("cached", 741);
  await call("addressed repository", 741, { host: "github.com", repository: "Other/Repo" });
  assert.equal(seen["file stats cached"].calls.length, 0);
  const paged = await call("paged", 742);
  assert.deepEqual(paged.value.code, { additions: 11, deletions: 5 });
  for (const [label, number] of [
    ["repeated", 743],
    ["limit", 745],
  ]) {
    assert.equal((await call(label, number)).value, null);
    assert.equal((await call(label + " cached", number)).value, null);
    assert.equal(seen["file stats " + label + " cached"].calls.length, 0);
  }
  assert.deepEqual((await call("unknown pull", 744)).value.code, counts(0));
  const failed = await call("invalid response", 749);
  assert.equal(failed._tag, "Failure");
  await call("retry failure", 749);
  assert.ok(seen["file stats retry failure"].calls.length);
  await call("wrong credential", 741, {
    host: "github.com",
    expectedAccountId: "wrong",
  });
  await c.call("pullRequests.invalidate", {
    reference: { ...ref, number: 741 },
    filesViewedOnly: true,
  });
  await call("after viewed invalidation", 741);
  await c.call("pullRequests.invalidate", {
    reference: { ...ref, number: 741 },
  });
  await call("after PR invalidation", 741);
  await block("PullRequestFileStats", async (entered, release) => {
    const start = calls.length;
    const invoke = () =>
      c.call("pullRequests." + method, { ...ref, number: 746 });
    const a = invoke();
    await entered;
    const b = invoke();
    release();
    const values = await Promise.all([a, b]);
    assert.deepEqual(values[0], values[1]);
    seen["file stats concurrent"] = {
      result: values[0],
      calls: calls.slice(start),
    };
  });
  await block("PullRequestFileStats", async (entered, release) => {
    const r = c.stream("pullRequests." + method, { ...ref, number: 747 });
    await entered;
    r.stop();
    await until(() => r.exit(), "cancelled statistics read");
    seen["file stats interrupt"] = r.exit().cause[0]._tag;
    release();
  });
  await call("retry interrupt", 747);
  await call("negative lines", 748);
  await call("cached negative lines", 748);
  db.exec("UPDATE auth_sessions SET scopes='[]'");
  const denied = await firstFrame(session, "pullRequests." + method, {
    ...ref,
    number: 741,
  });
  seen["file stats scope"] = denied;
  assert.equal(denied.cause[0].error.requiredPermission, "orchestration:read");
}
