import assert from "node:assert/strict";

export const linkToolNames = [
  "link_pull_request",
  "link_pull_requests",
  "unlink_pull_request",
  "unlink_pull_requests",
];

export async function threadPullLinkCases(request, db, seen) {
  const [link, batch, remove, prune] = linkToolNames;
  const query = db.prepare(
    "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='agent'",
  );
  const original = query.get().payload_json;
  const store = db.prepare(
    "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id='agent'",
  );
  const call = async (label, name, args) => {
    const result = await request(name, args);
    seen["mcp PR link " + label] = result;
    return result.structuredContent;
  };
  const url = "https://github.com/Org/Repo/pull/7051";
  const writes = () =>
    db
      .prepare(
        "SELECT COUNT(*) AS n FROM orchestration_events WHERE stream_id='agent' AND command_id LIKE 'server:mcp-pr-%' AND event_type='thread.pull-request-synced'",
      )
      .get().n;
  const target = { repository: "ORG/Repo", number: 7051 };
  try {
    store.run(JSON.stringify({ ...JSON.parse(original), pullRequests: [], linkedPullRequest: null, branchPullRequest: null }));
    await call("missing identity", link, { number: 1 });
    await call("invalid URL", link, { url: "garbage", ...target });
    await call("invalid repository", link, {
      repository: "Org/../Repo",
      number: 1,
    });
    await call("invalid host", link, { ...target, host: "a b" });
    await call("default port", remove, { ...target, host: "github.com:443" });
    await call("missing thread", remove, {
      ...target,
      threadId: "no-such-thread",
    });
    const initialWrites = writes();
    const fresh = await call("single", link, {
      url: " " + url + " ",
      ...target,
      host: "ignored",
    });
    assert.equal(fresh.alreadyLinked, false);
    assert.equal(
      (await call("single repeated", link, target)).alreadyLinked,
      true,
    );
    assert.equal(writes(), initialWrites + 1);
    assert.equal(
      JSON.parse(query.get().payload_json).pullRequests.find(
        (row) => row.number === 7051,
      ).source,
      "agent",
    );
    assert.equal(
      (await call("single removed", remove, { url })).wasLinked,
      true,
    );
    assert.equal((await call("absent", remove, target)).wasLinked, false);
    assert.equal(writes(), initialWrites + 2);
    await call("enterprise authority", link, {
      url: "https://ghe.example.test:8443/Org/Other/pull/00012/files?q=1",
    });
    await call("empty URLs", batch, { urls: [] });
    await call("invalid URLs", batch, { urls: [2, " "] });
    await call("missing URLs", batch, {});
    await call("malformed states", prune, { states: ["open", 4] });
    await call("empty states", prune, { states: [] });
    const urls = [
      url,
      "bogus",
      url + "/files",
      "https://github.com/Org/Other/pull/7052",
      "https://github.com/Org/Repo/pull/7053",
      "bogus",
    ];
    await call("batch", batch, { urls });
    const batchWrites = writes();
    await call("batch repeated", batch, { urls: urls.toReversed() });
    assert.equal(writes(), batchWrites);
    const thread = JSON.parse(query.get().payload_json);
    for (const row of thread.pullRequests) {
      if (row.number >= 7052)
        row.snapshot = {
          state: row.number === 7052 ? "closed" : "merged",
          title: "fixture",
          headBranch: "topic",
          baseBranch: "main",
          isDraft: false,
          updatedAt: null,
          syncedAt: "2026-01-01T00:00:00.000Z",
        };
    }
    store.run(JSON.stringify(thread));
    const removed = await call("prune states", prune, {
      states: ["open", "merged", "closed"],
    });
    assert.equal(removed.unlinkedCount, 2);
    await call("prune repeated", prune, { states: ["merged", "closed"] });
    const last = JSON.parse(query.get().payload_json);
    const remaining = last.pullRequests;
    assert(
      remaining.some((row) => row.number === 7051 && row.snapshot === null),
    );
    remaining.find((row) => row.number === 7051).source = "stack-dismissed";
    last.lineage = {
      rootThreadId: "parent",
      parentThreadId: "parent",
      relationshipToParent: "subagent",
    };
    store.run(JSON.stringify(last));
    assert.equal((await call("dismissed", remove, target)).wasLinked, false);
    const restored = await call("restore dismissed", link, target);
    assert.equal(restored.alreadyLinked, false);
    assert.ok(restored.next);
    assert.equal(
      (await call("subagent batch", batch, { urls: [url] })).next,
      restored.next,
    );
  } finally {
    store.run(original);
  }
}
