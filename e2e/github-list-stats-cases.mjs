import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { firstFrame, until } from "./server-fixture.mjs";

export function listStatsResponse(vars) {
  const data = {},
    errors = [];
  for (const [key, n] of Object.entries(vars)) {
    if (!key.endsWith("_number")) continue;
    const alias = key.replace(/number$/, "repository");
    if ([822, 823, 1231].includes(n)) {
      errors.push({
        message: "fixture",
        type: n === 822 ? "NOT_FOUND" : "FORBIDDEN",
        path: [alias, "pullRequest"],
      });
    }
    data[alias] =
      n === 820
        ? null
        : {
            pullRequest:
              n === 821
                ? null
                : {
                    additions: n === 824 ? -1 : n === 825 ? 1.5 : n,
                    deletions: 2,
                  },
          };
  }
  return errors.length ? { data, errors } : { data };
}

export async function listStatsCases({
  c,
  db,
  session,
  root,
  capture,
  seen,
  calls,
  block,
}) {
  const ref = (number, fields = {}) => ({
    projectId: "local",
    repository: "Org/Repo",
    number,
    ...fields,
  });
  const read = (name, refs) =>
    capture("list stats " + name, { refs }, "listStats");
  const refresh = (fields = {}) => c.call("pullRequests.invalidate", fields);
  for (const [id, remote] of [
    ["stats-dup", "github.com/Org/Repo"],
    ["stats-b", "github.com/Org/Second"],
    ["stats-enterprise", "example.ghe.com/Team/Enterprise"],
  ]) {
    const dir = root + "/" + id;
    execFileSync("git", ["init", "-q", dir]);
    execFileSync("git", [
      "-C",
      dir,
      "remote",
      "add",
      "origin",
      "https://" + remote + ".git",
    ]);
    const created = await c.call("projects.mutate", {
      type: "project.create",
      projectId: id,
      commandId: id,
      title: id,
      workspaceRoot: dir,
    });
    assert.equal(created._tag, "Success");
  }
  const second = { projectId: "stats-b", repository: "org/second" };
  const enterprise = {
    projectId: "stats-enterprise",
    repository: "Team/Enterprise",
  };
  const sortedCalls = (name) =>
    seen["list stats " + name].calls.sort((a, b) => {
      const key = (x) =>
        JSON.stringify([
          x[1],
          x[2]?.variables?._0_name,
          x[2]?.variables?._0_number,
        ]);
      return key(a).localeCompare(key(b));
    });
  await read("empty", []);
  await read("bad refs", {});
  await read("too many", Array(501).fill(ref(1)));
  await read("bad number", [ref(0)]);
  await read("null optional", [
    ref(998, { host: null, expectedAccountId: null }),
  ]);
  const cold = await read("cold", [ref(9), ref(12), ref(9), ref(8, second)]);
  assert.deepEqual(
    cold.value.stats.map((x) => x.number),
    [12, 9, 8],
  );
  await read("warm duplicates", [ref(9), ref(8, second), ref(9), ref(12)]);
  assert.equal(seen["list stats warm duplicates"].calls.length, 0);
  await read("partially warm", [ref(18), ref(9), ref(14), ref(9)]);
  await read("invalid routes", [
    ref(2, { projectId: "outside" }),
    ref(3, { repository: "other/repo" }),
    ref(4, { repository: "other/repo", host: "github.com" }),
  ]);
  await read("duplicate checkout", [
    ref(3, { projectId: "stats-dup" }),
    ref(3),
  ]);
  await read("pin on nested ref", [
    ref(36, { host: "github.com", expectedAccountId: "wrong" }),
  ]);
  await read("unpinned after nested pin", [ref(36)]);
  await read("multi host", [ref(54, enterprise), ref(68)]);
  assert.deepEqual(
    seen["list stats multi host"].result.value.stats.map((x) => x.projectId),
    ["local", "stats-enterprise"],
  );
  sortedCalls("multi host");
  await read("missing", [ref(820), ref(821), ref(822), ref(53)]);
  await read("host error", [ref(823), ref(55), ref(77, enterprise)]);
  assert.deepEqual(
    seen["list stats host error"].result.value.stats.map((x) => x.number),
    [77],
  );
  sortedCalls("host error");
  await read("cached error", [ref(55), ref(823)]);
  await read("repeat empty batch", [ref(823), ref(55)]);
  assert.equal(seen["list stats repeat empty batch"].calls.length, 0);
  await read("malformed result", [ref(825), ref(56)]);
  await read("invalid counts", [ref(824), ref(57)]);
  await read("invalid GraphQL number", [ref(2147483648), ref(58)]);
  for (const [label, input] of [
    ["viewed", { filesViewedOnly: true }],
    ["other", { reference: ref(17) }],
    ["self", { reference: ref(9) }],
    ["all", {}],
  ]) {
    await refresh(input);
    await read("refresh " + label, [ref(9), ref(12)]);
  }
  const range = Array.from({ length: 60 }, (_, i) => ref(1000 + i));
  await read("many", range);
  sortedCalls("many");
  assert.deepEqual(
    seen["list stats many"].calls
      .map((x) => Object.keys(x[2].variables).length / 3)
      .sort((a, b) => a - b),
    [10, 25, 25],
  );
  const ns = Array.from({ length: 32 }, (_, i) => ref(1200 + i));
  await block(
    "PullRequestStats",
    async (entered, release) => {
      const run = c.call("pullRequests.listStats", { refs: ns });
      await entered;
      const result = await run;
      assert.deepEqual(result.value, { stats: [] });
      seen["list stats fail while another batch is pending"] = result;
      release();
    },
    (vars) => Object.values(vars).includes(1200),
  );
  const parallel = await Promise.all(
    [
      [11, 16],
      [13, 16],
    ].map((ns) =>
      c.call("pullRequests.listStats", { refs: ns.map((n) => ref(n)) }),
    ),
  );
  assert.deepEqual(
    parallel.map((x) => x.value.stats.map((row) => row.number)),
    [
      [11, 16],
      [13, 16],
    ],
  );
  seen["list stats overlapping callers"] = parallel;
  await block("PullRequestStats", async (entered, release) => {
    const start = calls.length;
    const a = c.call("pullRequests.listStats", { refs: [ref(861), ref(862)] });
    await entered;
    const b = c.call("pullRequests.listStats", { refs: [ref(862), ref(861)] });
    release();
    const [first, second] = await Promise.all([a, b]);
    assert.deepEqual(first.value.stats.map(row => row.number), [861, 862]);
    // The reversed request can join the cold batch or arrive after its rows are cached.
    assert.deepEqual(second.value.stats.toSorted((a, b) => a.number - b.number), first.value.stats);
    const upstream = calls.slice(start);
    assert.equal(upstream.length, 1);
    seen["list stats concurrent"] = { result: first, calls: upstream };
  });
  const warm = await read("reversed after concurrent read", [ref(862), ref(861)]);
  assert.deepEqual(warm.value.stats.map(row => row.number), [862, 861]);
  assert.deepEqual(seen["list stats reversed after concurrent read"].calls, []);
  await block("PullRequestStats", async (entered, release) => {
    const stream = c.stream("pullRequests.listStats", { refs: [ref(863)] });
    await entered;
    stream.stop();
    await until(() => stream.exit(), "list stats interrupt");
    seen["list stats interrupt"] = stream.exit().cause[0]._tag;
    release();
  });
  await read("retry interrupt", [ref(863)]);
  db.exec("UPDATE auth_sessions SET scopes='[]'");
  const denied = await firstFrame(session, "pullRequests.listStats", {
    refs: [],
  });
  assert.equal(denied.cause[0].error.requiredPermission, "orchestration:read");
  seen["list stats permission"] = denied;
}
