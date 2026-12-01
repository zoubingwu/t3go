import { setTimeout as delay } from "node:timers/promises";
import assert from "node:assert/strict";
import { firstFrame, until } from "./server-fixture.mjs";

// Isolated GitHub file states. Each exercise starts with a fresh socket and store.
export function viewedFixture() {
  const states = new Map();
  const filesFor = (n) => {
    if (!states.has(n))
      states.set(
        n,
        new Map([
          [" src/a.ts ", "UNVIEWED"],
          ["old", "DISMISSED"],
        ]),
      );
    return states.get(n);
  };
  function response(op, vars, mode) {
    if (op === "PullRequestFilesViewed") {
      const { number, after } = vars;
      if (number === 754) return { data: { repository: null } };
      const nodes = after
        ? [{ path: after, viewerViewedState: "VIEWED" }]
        : [
            null,
            { path: "", viewerViewedState: "UNVIEWED" },
            ...Array.from(filesFor(number).keys())
              .sort()
              .map((path) => ({
                path,
                viewerViewedState: filesFor(number).get(path),
              })),
          ];
      if (number === 755)
        nodes.push({ path: "x".repeat(4097), viewerViewedState: "VIEWED" });
      let next = null;
      if (number === 751) next = after ? null : "page2";
      if (number === 752) next = "repeated";
      if (number === 753) next = (after ?? "") + "p";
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
    const data = {};
    for (const [key, path] of Object.entries(vars)) {
      if (!key.endsWith("_path")) continue;
      const prefix = key.slice(0, -4);
      const number = Number(vars[prefix + "pullRequestId"].slice(5));
      const viewed = vars[prefix + "viewed"];
      filesFor(number).set(path, viewed ? "VIEWED" : "UNVIEWED");
      data[prefix + (viewed ? "markFileAsViewed" : "unmarkFileAsViewed")] = {
        clientMutationId: null,
      };
    }
    const issue = (path) => ({
      message: "fixture refused",
      type: "FORBIDDEN",
      ...(path && { path: [path] }),
    });
    if (mode === "oneCaller") {
      const key = Object.keys(vars).find(
        (k) => k.endsWith("_path") && vars[k] === "denied",
      );
      if (key)
        return { data, errors: [issue(key.slice(0, -4) + "markFileAsViewed")] };
    }
    switch (mode) {
      case "missingData":
        return {};
      case "nullData":
        return { data: null };
      case "badWrite":
        data._0_markFileAsViewed = { clientMutationId: 5 };
        break;
      case "unmapped":
        return { data, errors: [issue("other")] };
      case "global":
        return { data, errors: [issue()] };
      case "scoped":
        return { data, errors: [issue("_1_unmarkFileAsViewed")] };
      case "noData":
        return { errors: [issue("_0_markFileAsViewed")] };
    }
    return { data };
  }
  return { response };
}

export async function viewedCases({
  capture,
  c,
  session,
  db,
  seen,
  calls,
  fault,
  block,
}) {
  const number = 750,
    ref = { projectId: "local", repository: "Org/Repo", number };
  const read = (label, fields = {}) =>
    capture("viewed " + label, { ...ref, ...fields }, "filesViewed");
  const write = (label, files, fields = {}) =>
    capture("viewed " + label, { ...ref, files, ...fields }, "setFilesViewed");
  const file = (path, viewed) => ({ path, viewed });
  const rev = () => firstFrame(session, "pullRequests.subscribeRefreshes", {});
  const first = await read("initial");
  assert.deepEqual(first.value, {
    files: [
      { path: " src/a.ts ", state: "unviewed" },
      { path: "old", state: "dismissed" },
    ],
    truncated: false,
  });
  await read("cached", { repository: "org/repo" });
  assert.equal(seen["viewed cached"].calls.length, 0);
  await c.call("pullRequests.invalidate", {});
  const before = await rev();
  await write("empty", []);
  await read("after empty");
  await write("toggle", [
    file(" src/a.ts ", true),
    { ...file("old", false), revision: " rev " },
  ]);
  const applied = await read("after toggle");
  assert.deepEqual(
    applied.value.files.map((x) => x.state),
    ["viewed", "unviewed"],
  );
  await write("duplicate", [
    file("same", true),
    file("same", false),
    file("same", true),
  ]);
  await read("after duplicate");
  const writes = Array.from({ length: 202 }, (_, i) =>
    file("dir/" + i, i % 2 === 0),
  );
  await write("batched", writes);
  // Independent GitHub requests may arrive in any order. Preserve the order within each mutation.
  seen["viewed batched"].calls.sort((a, b) =>
    a[2].variables._0_path.localeCompare(b[2].variables._0_path),
  );
  assert.deepEqual(
    seen["viewed batched"].calls
      .map(([, , b]) => Object.keys(b.variables).length / 3)
      .sort((a, b) => a - b),
    [2, 100, 100],
  );
  const crossing = Array.from({ length: 150 }, (_, i) =>
    file("cross/" + (i < 90 ? 0 : i), true),
  );
  await write("duplicates across batches", crossing);
  const sent = seen["viewed duplicates across batches"].calls;
  sent.sort((a, b) =>
    a[2].variables._0_path.localeCompare(b[2].variables._0_path),
  );
  assert.deepEqual(
    sent.map((x) => Object.keys(x[2].variables).length / 3),
    [11, 50],
  );
  fault("SetFileViewed", "oneCaller");
  const concurrentStart = calls.length;
  const parallel = await Promise.all(
    ["allowed", "denied", "allowed-again"].map((path) =>
      c.call("pullRequests.setFilesViewed", {
        ...ref,
        files: [file(path, true)],
      }),
    ),
  );
  assert.deepEqual(
    parallel.map((x) => x._tag),
    ["Success", "Failure", "Success"],
  );
  // Separate callers can reach GitHub together or in separate batches.
  const written = calls
    .slice(concurrentStart)
    .flatMap(([, token, body]) =>
      Object.entries(body.variables)
        .filter(([k]) => k.endsWith("_path"))
        .map(([, path]) => [path, token]),
    )
    .sort();
  seen["viewed simultaneous writes"] = { parallel, written };
  fault("", "");
  await read("empty revision", { number: 754 });
  for (const [label, n, length, truncated] of [
    ["two pages", 751, 3, false],
    ["repeated cursor", 752, 2, true],
    ["page limit", 753, 6, true],
  ]) {
    const { value } = await read(label, { number: n });
    assert.equal(value.files.length, length);
    assert.equal(value.truncated, truncated);
  }
  await read("too long", { number: 755 });
  await read("cached too long", { number: 755 });
  for (const mode of [
    "missingData",
    "nullData",
    "badWrite",
    "unmapped",
    "global",
    "scoped",
    "noData",
  ]) {
    fault("SetFileViewed", mode);
    const result = await write(mode, [
      file("first", true),
      file("second", false),
    ]);
    assert.equal(result._tag, "Failure", mode);
  }
  fault("", "");
  await read("after failed mutation");
  for (const [label, files] of [
    ["bad files", {}],
    ["too many", Array(501).fill(file("a", true))],
    ["blank path", [file("", true)]],
    ["long path", [file("a".repeat(4097), false)]],
    ["bad revision", [{ ...file("rev", true), revision: "  " }]],
    ["nullable revision", [{ ...file("rev", true), revision: null }]],
  ])
    await write(label, files);
  await read("addressed repository", { host: "github.com", repository: "Other/Repo" });
  await read("pre invalidation");
  for (const [label, input] of [
    ["other", { reference: { ...ref, number: 751 }, filesViewedOnly: true }],
    ["self", { reference: ref, filesViewedOnly: true }],
    ["global", { filesViewedOnly: true }],
    ["PR", { reference: ref }],
  ]) {
    await c.call("pullRequests.invalidate", input);
    await read("invalidate " + label);
  }
  seen["viewed refresh epoch"] = (await rev()) - before;
  for (const [op, invoke] of [
    ["read", read],
    ["write", (label, fields) => write(label, [], fields)],
  ])
    await invoke("pin " + op, {
      host: "github.com",
      expectedAccountId: "wrong",
    });
  await block("PullRequestFilesViewed", async (entered, release) => {
    const start = calls.length;
    const run = () =>
      c.call("pullRequests.filesViewed", { ...ref, number: 756 });
    const a = run();
    await entered;
    const b = run();
    release();
    const values = await Promise.all([a, b]);
    assert.deepEqual(values[0], values[1]);
    seen["viewed simultaneous"] = {
      result: values[0],
      calls: calls.slice(start),
    };
  });
  await block("PullRequestFilesViewed", async (entered, release) => {
    const stream = c.stream("pullRequests.filesViewed", {
      ...ref,
      number: 757,
    });
    await entered;
    stream.stop();
    await until(() => stream.exit(), "viewed read interrupt");
    seen["viewed interrupted"] = stream.exit().cause[0]._tag;
    release();
  });
  await read("retry interruption", { number: 757 });
  await read("expiry baseline", { number: 758 });
  await delay(15200);
  await read("expired", { number: 758 });
  assert.equal(seen["viewed expired"].calls.length, 1);
  const scopes = db
    .prepare(
      "SELECT scopes FROM auth_sessions WHERE revoked_at IS NULL LIMIT 1",
    )
    .get().scopes;
  db.exec("UPDATE auth_sessions SET scopes='[]'");
  try {
    for (const [method, scope] of [
      ["filesViewed", "orchestration:read"],
      ["preview", "orchestration:read"],
      ["setFilesViewed", "source-control:write"],
    ]) {
      const denied = await firstFrame(session, "pullRequests." + method, {
        ...ref,
        files: [],
      });
      assert.equal(denied.cause[0].error.requiredPermission, scope);
      seen["viewed scope " + method] = denied;
    }
  } finally {
    db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
  }
}
