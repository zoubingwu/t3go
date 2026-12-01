import assert from "node:assert/strict";
import { setTimeout as delay } from "node:timers/promises";
import { connect, firstFrame, withServer } from "./server-fixture.mjs";

export async function summaryReadCases({ binary, peer, base, env, actions, calls, seen, block }) {
  const ref = { projectId: "local", repository: "Org/Repo", number: 910 };
  const method = "pullRequests.summary";
  const clean = (v) => JSON.parse(JSON.stringify(v, (k, x) => (k === "observedAt" ? "<time>" : x)));
  const read = async (c, label, p = {}) => {
    const before = calls.length;
    const result = await c.call(method, { ...ref, ...p });
    seen["summary " + label] = { result: clean(result), calls: calls.slice(before) };
    return result;
  };
  const run = (bin, visit) =>
    withServer(
      bin,
      base,
      async (db, get, session) => {
        const c = await connect(session);
        try {
          await visit(c, db, session);
        } finally {
          c.close();
        }
      },
      env,
    );
  try {
    await run(binary, async (c, db, session) => {
      const settings = await c.call("server.updateSettings", {
        patch: { sourceControlHosts: { github: { tokens: { "github.com": "manual" } } } },
      });
      assert.equal(settings._tag, "Success");
      actions.setState({
        summaryFields: {
          author: {
            __typename: "User",
            login: "octo",
            name: "Octo",
            avatarUrl: "https://avatars.githubusercontent.com/u/1",
          },
        },
      });
      const initial = await read(c, "first");
      assert.equal(initial.value?.number, 910, JSON.stringify(initial));
      assert.equal(typeof initial.value.observedAt, "number");
      actions.setState({ confirmed: true });
      assert.deepEqual(
        await read(c, "canonical hit", { host: "GITHUB.COM", repository: "org/repo" }),
        initial,
      );
      assert.deepEqual(await read(c, "fresh persisted hit", { allowStale: false }), initial);
      await c.call("pullRequests.invalidate", { reference: ref, filesViewedOnly: true });
      assert.deepEqual(await read(c, "files-only invalidation"), initial);
      await c.call("pullRequests.invalidate", {});
      assert.deepEqual(await read(c, "list invalidation"), initial);
      await c.call("pullRequests.invalidate", { reference: ref });
      assert.equal((await read(c, "ref invalidation")).value.state, "merged");
      assert.equal(
        (await read(c, "pinned", { expectedAccountId: "3", host: "github.com" })).value.state,
        "merged",
      );
      await read(c, "wrong account", { expectedAccountId: "wrong" });
      await read(c, "unknown project", { projectId: "missing" });
      await read(c, "wrong repo", { repository: "other/repo" });
      actions.setState({ summaryFields: { additions: "invalid" } });
      assert.equal((await read(c, "invalid host field", { number: 911 }))._tag, "Failure");
      actions.setState({ missing: true });
      assert.equal((await read(c, "missing", { number: 911 }))._tag, "Failure");
      actions.setState({ error: "PullRequestSummary" });
      assert.equal((await read(c, "provider failure", { number: 911 }))._tag, "Failure");
      actions.setState({});
      assert.equal((await read(c, "retry", { number: 911 })).value.number, 911);
      await block("PullRequestSummary", async (entered, release) => {
        const args = { ...ref, number: 912 };
        const pending = c.call(method, args);
        await entered;
        const invalidated = c.call("pullRequests.invalidate", { reference: args });
        await c.call("pullRequests.invalidate", { reference: { ...ref, number: 913 } });
        release();
        await pending;
        await invalidated;
        actions.setState({ confirmed: true });
        assert.equal((await read(c, "invalidation during read", args)).value?.state, "merged");
      });
      const before = calls.length;
      const replies = await Promise.all(
        Array.from({ length: 10 }, () => c.call(method, { ...ref, number: 914 })),
      );
      assert.equal(replies[0].value?.number, 914);
      for (const reply of replies) assert.deepEqual(reply, replies[0]);
      seen["summary concurrent"] = calls.slice(before);
      const original = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
      try {
        for (const scope of ["source-control:write", "orchestration:read"]) {
          db.prepare("UPDATE auth_sessions SET scopes=?").run(JSON.stringify([scope]));
          seen["summary scope " + scope] = clean(await firstFrame(session, method, ref));
        }
      } finally {
        db.prepare("UPDATE auth_sessions SET scopes=?").run(original);
      }
      for (const invalid of [{ number: 0 }, { allowStale: null }])
        seen["summary invalid " + Object.keys(invalid)[0]] = await firstFrame(session, method, {
          ...ref,
          ...invalid,
        });
      if (process.argv.includes("--summary-ttl")) {
        actions.setState({ summaryFields: { title: "first", updatedAt: "2026-10-01T00:00:00Z" } });
        const open = await read(c, "TTL seed", { number: 915 });
        await read(c, "eviction seed", { number: 917 });
        actions.setState({ confirmed: true });
        const merged = await read(c, "merged TTL seed", { number: 916 });
        await delay(61000);
        actions.setState({ summaryFields: { title: "older", updatedAt: "2026-01-01T00:00:00Z" } });
        assert.deepEqual(await read(c, "held beyond persisted TTL", { number: 915 }), open);
        assert.equal(
          (await read(c, "older fresh response", { number: 915, allowStale: false })).value.title,
          "older",
        );
        assert.deepEqual(await read(c, "newer retained", { number: 915 }), open);
        actions.setState({ summaryFields: { updatedAt: "2026-12-01T00:00:00Z" } });
        assert.equal(
          (await read(c, "fresh reopened merged", { number: 916, allowStale: false })).value.state,
          "open",
        );
        assert.deepEqual(await read(c, "merged retained", { number: 916 }), merged);
        const start = calls.length;
        for (let i = 0; i < 128; i += 16) {
          const replies = await Promise.all(
            Array.from({ length: 16 }, (_, j) => c.call(method, { ...ref, number: 1100 + i + j })),
          );
          assert.deepEqual(
            replies.map((v) => v.value?.number),
            Array.from({ length: 16 }, (_, j) => 1100 + i + j),
          );
        }
        const ids = calls
          .slice(start)
          .filter(([op]) => op === "PullRequestSummary")
          .flatMap(([, , body]) =>
            Object.entries(body.variables)
              .filter(([key]) => key.endsWith("_number"))
              .map(([, n]) => n),
          );
        seen["summary batched lookups"] = ids.sort((a, b) => a - b);
        assert.equal(ids.length, 128);
        assert.equal(
          (await read(c, "evicted after 128 writes", { number: 917 })).value.title,
          "Ship",
        );
      }
      actions.setState({ summaryFields: { title: "saved across restart" } });
      await read(c, "before restart", { number: 920 });
    });
    actions.setState({ missing: true });
    await run(peer, async (c) =>
      assert.equal(
        (await read(c, "peer cache", { number: 920 })).value.title,
        "saved across restart",
      ),
    );
  } finally {
    actions.setState(undefined);
  }
}
