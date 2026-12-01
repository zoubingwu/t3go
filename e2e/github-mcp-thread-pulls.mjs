import assert from "node:assert/strict";

export async function threadPullPages(request, db, seen) {
  const original = db
    .prepare(
      "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='agent'",
    )
    .get().payload_json;
  const save = db.prepare(
    "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id='agent'",
  );
  const linkedAt = "2026-01-01T00:00:00.000Z";
  const links = Array.from({ length: 56 }, (_, i) => {
    const number = i + 1;
    return {
      host: "github.com",
      repository: "Org/Repo",
      number,
      url: "https://github.com/Org/Repo/pull/" + number,
      source: "manual",
      linkedAt,
      snapshot: null,
      stack: null,
    };
  });
  const stored = (rows) =>
    save.run(JSON.stringify({ ...JSON.parse(original), pullRequests: rows }));
  const call = async (label, args) => {
    const result = await request("list_thread_pull_requests", args);
    seen["mcp linked PRs " + label] = result;
    return result.structuredContent;
  };
  for (const [number, headBranch, baseBranch, state] of [
    [1, "base", "main", "open"],
    [2, "left", "base", "merged"],
    [56, "right", "base", "closed"],
    [8, "cycle-a", "cycle-b", "open"],
    [9, "cycle-b", "cycle-a", "open"],
  ]) {
    links[number - 1].snapshot = {
      state,
      title: "Change " + number,
      headBranch,
      baseBranch,
      isDraft: false,
      updatedAt: null,
      syncedAt: linkedAt,
    };
  }
  const stack = (numbers) => ({
    kind: "native",
    id: "stack-A",
    number: 7,
    url: "https://github.com/Org/Repo/stacks/7",
    base: "main",
    layers: numbers.map((number) => ({
      number,
      headBranch: "b" + number,
      state: "open",
    })),
  });
  links[4].stack = stack([5]);
  links[5].stack = stack([6, 5]);
  links[6].source = "stack-dismissed";
  links[2].watch = {
    startedAt: linkedAt,
    headSha: null,
    failedChecks: [],
    passed: false,
    passedChecks: [],
    remarksThrough: linkedAt,
    remarkIds: [],
    conflicting: false,
    wakes: 0,
  };
  try {
    stored(links);
    const first = await call("first page", {});
    assert.equal(first.pullRequests.length, 50);
    assert.equal(first.pullRequests.find((p) => p.number === 3).watching, true);
    assert(
      first.chains.some(
        (c) => c.kind === "derived" && c.numbers.join() === "1,2,56",
      ),
    );
    assert(
      first.chains.some(
        (c) => c.kind === "native" && c.numbers.join() === "6,5",
      ),
    );
    await call("closed or merged", { states: ["closed", "merged"] });
    await call("empty states", { states: [] });
    await call("explicit thread", { threadId: "agent", states: ["merged"] });
    await call("missing thread", { threadId: "missing" });
    const last = await call("last page", { cursor: first.nextCursor });
    assert.equal(last.nextCursor, null);
    stored(
      links.filter(
        (v) => !first.pullRequests.some((p) => p.number === v.number),
      ),
    );
    const rest = await call("resume after removing earlier links", {
      cursor: first.nextCursor,
    });
    assert.deepEqual(
      rest.pullRequests.map((p) => p.number),
      last.pullRequests.map((p) => p.number),
    );
  } finally {
    save.run(original);
  }
}
