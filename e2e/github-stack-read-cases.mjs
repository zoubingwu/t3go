// Cross both release binaries on the same cache directory and project.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { access, readFile, utimes, writeFile } from "node:fs/promises";
import { setTimeout as delay } from "node:timers/promises";
import { connect, firstFrame, withServer } from "./server-fixture.mjs";

export async function stackReadCases({
  binary,
  peer,
  base,
  repo,
  env,
  actions,
  calls,
  seen,
  blockStackRead,
}) {
  const ref = { projectId: "local", repository: "Org/Repo", number: 811 };
  const layers = [
    {
      title: "  lower  ",
      draft: false,
      number: 810,
      head: { ref: "lower", sha: "abc" },
      merged_at: "yesterday",
    },
    { number: 811, head: { ref: "upper" }, state: " Closed " },
    { number: 812, head: { ref: "future" }, state: null },
  ];
  const fixture = (extra = {}) =>
    actions.setState({ stack: true, layers, ...extra });
  const hash = (v) => createHash("sha256").update(v).digest("hex");
  const path = (number, account = "", token = "") => {
    const scope = token ? "github.com:" + hash(token) : "";
    const key = [
      "stack:true",
      "github",
      "github.com",
      "org/repo",
      "local",
      repo,
      number,
      account,
      scope,
    ];
    return (
      base +
      "/caches/pull-requests/pr-v2%3A" +
      hash(key.map(encodeURIComponent).join(":"))
    );
  };
  const read = async (c, label, fields = {}) => {
    const start = calls.length;
    const result = await c.call("pullRequests.stack", { ...ref, ...fields });
    seen["stack view " + label] = { result, calls: calls.slice(start) };
    return result;
  };
  const run = (bin, visit) =>
    withServer(
      bin,
      base,
      async (db, _get, session) => {
        const c = await connect(session);
        try {
          await visit(c, db, session);
        } finally {
          c.close();
        }
      },
      env,
    );
  let verified;
  try {
    await run(binary, async (c, db, session) => {
      const set = await c.call("server.updateSettings", {
        patch: {
          sourceControlHosts: {
            github: { tokens: { "github.com": "manual" } },
          },
        },
      });
      assert.equal(set._tag, "Success");
      fixture({
        detail: { node_id: " id ", base: { ref: "main" }, html_url: " web " },
      });
      await read(c, "no project", { repository: "another/project" });
      await read(c, "invalid input", { number: 0 });
      const first = await read(c, "detail");
      assert.equal(first.value?.layers?.[0]?.state, "merged");
      assert.deepEqual(
        await read(c, "canonical hit", {
          host: "GITHUB.COM",
          repository: "org/repo",
        }),
        first,
      );
      fixture({ noStack: true });
      await read(c, "negative", { number: 813 });
      fixture();
      await read(c, "negative hit", { number: 813 });
      await read(c, "bad pin", {
        host: "github.com",
        expectedAccountId: "wrong",
      });
      verified = { host: "github.com", expectedAccountId: "3" };
      await read(c, "account namespace", verified);
      await read(c, "account namespace hit", verified);
      const inspected = JSON.parse(
        await readFile(path(811, "3", "manual"), "utf8"),
      );
      assert.equal(inspected[0].value.revision.split(":").length, 2);
      assert.ok(
        Math.abs(inspected[0].value.expiresAt - Date.now() - 60000) < 5000,
      );
      assert.ok(Math.abs(inspected[1] - inspected[0].value.expiresAt) < 1000);
      seen["stack view disk"] = [inspected[0]._tag, inspected[0].value.payload];
      await c.call("pullRequests.invalidate", { reference: ref });
      fixture({ http: 503 });
      await read(c, "failed after invalidation");
      fixture({ http: 404 });
      await read(c, "not found");
      fixture();
      await read(c, "not found hit");
      fixture({ detail: { id: 123, base: "develop" } });
      await read(c, "numeric id", { number: 814 });
      fixture({ raw: [{}] });
      await read(c, "bad list", { number: 815 });
      fixture({ detail: { number: "broken" } });
      await read(c, "bad detail", { number: 815 });
      fixture();
      await read(c, "retry", { number: 815 });
      for (const [label, detail] of [
        ["blank id", { id: "  " }],
        ["blank base", { base: " " }],
        ["zero number", { number: 0 }],
        [
          "unicode branch",
          {
            base: " 　main　 ",
            pull_requests: [{ number: 818, head: { ref: " 　\u4e2d\u6587　 " } }],
          },
        ],
      ]) {
        fixture({ detail });
        await read(c, label, { number: 818 });
      }
      fixture();
      await blockStackRead(
        "/repos/Org/Repo/stacks?pull_request=819",
        async (entered, release) => {
          const args = { ...ref, number: 819 };
          const pending = c.call("pullRequests.stack", args);
          await entered;
          let invalidated = false;
          const changed = c
            .call("pullRequests.invalidate", { reference: args })
            .then((v) => {
              invalidated = true;
              return v;
            });
          const unrelated = await c.call("pullRequests.invalidate", {
            reference: { ...args, number: 825 },
          });
          assert.equal(unrelated._tag, "Success");
          assert.equal(invalidated, false);
          release();
          await pending;
          await changed;
        },
      );
      fixture({ detail: { id: "changed" } });
      await read(c, "read raced with invalidate", { number: 819 });
      const start = calls.length;
      const args = { ...ref, number: 816 };
      const results = await Promise.all(
        Array.from({ length: 8 }, () => c.call("pullRequests.stack", args)),
      );
      for (const result of results) assert.deepEqual(result, results[0]);
      seen["stack view concurrent"] = calls.slice(start);
      const etagRef = { ...ref, number: 832 };
      fixture({ etag: '"stack-v1"' });
      await read(c, "ETag seed", etagRef);
      fixture({ etag: '"stack-v1"', detail: { id: "updated-detail" } });
      await c.call("pullRequests.invalidate", {
        reference: etagRef,
        filesViewedOnly: true,
      });
      await read(c, "file invalidation preserves view", etagRef);
      await c.call("pullRequests.invalidate", { reference: etagRef });
      const updated = await read(c, "304 list with fresh detail", etagRef);
      assert.equal(updated.value.id, "updated-detail");
      const original = db
        .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
        .get().scopes;
      try {
        for (const scope of ["source-control:write", "orchestration:read"]) {
          db.prepare("UPDATE auth_sessions SET scopes=?").run(
            JSON.stringify([scope]),
          );
          seen["stack view scope " + scope] = await firstFrame(
            session,
            "pullRequests.stack",
            args,
          );
        }
      } finally {
        db.prepare("UPDATE auth_sessions SET scopes=?").run(original);
      }
    });
    const expired = JSON.parse(await readFile(path(815), "utf8"));
    expired[1] = Date.now() - 1000;
    await writeFile(path(815), JSON.stringify(expired));
    const template = JSON.parse(await readFile(path(814), "utf8"));
    const seed = async (n, edit) => {
      const entry = structuredClone(template);
      edit(entry);
      await writeFile(path(n), JSON.stringify(entry));
    };
    await seed(821, (v) => {
      delete v[0].value.revision;
    });
    await seed(822, (v) => {
      delete v[0].value.expiresAt;
    });
    await seed(823, (v) => {
      v[0].value.payload = "{}";
    });
    await writeFile(path(824), "{");
    const old = new Date(Date.now() - 25 * 3600 * 1000);
    const pruneFile = path(826);
    const legacyFile = path(827).replace("%3A", "");
    for (const p of [pruneFile, legacyFile]) {
      await writeFile(p, "{}");
      await utimes(p, old, old);
    }
    await run(peer, async (c) => {
      fixture({ detail: { node_id: "reloaded" } });
      await read(c, "other backend reads cache", { number: 814 });
      await read(c, "other backend reads negative");
      await read(c, "other backend expired", { number: 815 });
      await read(c, "other backend invalidated pinned", verified);
      await read(c, "other backend fill", { number: 817 });
      for (const n of [821, 822, 823, 824]) {
        await read(c, "stored variant " + n, { number: n });
        await read(c, "stored variant second " + n, { number: n });
      }
      seen["stack view pruned"] = await Promise.all(
        [pruneFile, legacyFile].map((p) =>
          access(p).then(
            () => false,
            (e) => {
              if (e.code !== "ENOENT") throw e;
              return true;
            },
          ),
        ),
      );
    });
    await run(binary, async (c) => {
      fixture({ noStack: true });
      await read(c, "switch back", { number: 817 });
      await read(c, "switch back pinned", verified);
      if (process.env.T3GO_SLOW_STACK_CACHE === "1") {
        fixture();
        await read(c, "start TTL", { number: 830 });
        fixture({ noStack: true });
        await read(c, "before TTL", { number: 830 });
        await delay(61000);
        assert.equal((await read(c, "after TTL", { number: 830 })).value, null);
      }
    });
    await writeFile(base + "/caches/pull-requests/revisions", "{");
    await run(binary, async (c) => {
      fixture({ detail: { id: "post-recovery" } });
      const value = await read(c, "damaged revisions reload", { number: 817 });
      assert.equal(value.value.id, "post-recovery");
    });
    await run(peer, async (c) => {
      fixture({ noStack: true });
      const value = await read(c, "repair survives restart", { number: 817 });
      assert.equal(value.value.id, "post-recovery");
    });
  } finally {
    actions.setState(undefined);
  }
}
