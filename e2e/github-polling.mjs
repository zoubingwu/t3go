// Restart with existing links and observe successive sweeps against a local GitHub API.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { mkdir, mkdtemp, realpath, rm, writeFile } from "node:fs/promises";
import http from "node:http";
import { resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { firstFrame, until, withServer } from "./server-fixture.mjs";
import { thread } from "./thread-fixture.mjs";

const [official, native, duration = "0"] = process.argv.slice(2);
const minutes = Number(duration);
assert(Number.isInteger(minutes) && minutes >= 0);
const failures = process.argv.includes("--long-backoff") ? 3 : 2;
const start = Date.now();
const ago = (minutes) => new Date(start - minutes * 60000).toISOString();
function seedSnapshot(n) {
  if ([7, 13, 14].includes(n)) return null;
  const state = [3, 4].includes(n) ? "closed" : [5, 6, 11].includes(n) ? "merged" : "open";
  return {
    state,
    title: "seed",
    headBranch: "topic",
    baseBranch: "main",
    isDraft: false,
    updatedAt: ago(n === 2 ? 45 : 0),
    syncedAt: ago(20),
    mergedAt: n === 5 ? ago(10) : null,
    closedAt: state === "open" ? null : ago(n === 4 ? 48 * 60 : 60),
  };
}
const bulk = process.argv.includes("--bulk") ? Array.from({ length: 32 }, (_, i) => i + 15) : [];
const retryMode = process.argv.includes("--rate")
  ? "rate"
  : process.argv.includes("--retry")
    ? "retry"
    : null;
const ids = retryMode ? [1] : Array.from({ length: 14 }, (_, i) => i + 1).concat(bulk);
const href = (n) => "https://github.com/Org/Repo/pull/" + n;
const expected = [1, 2, 3, 6, 7, 11, 12, 13, 14, ...bulk];
async function exercise(binary) {
  const dir = await realpath(await mkdtemp("/tmp/t3go-pr-poll-"));
  const repo = dir + "/repo",
    base = dir + "/base";
  const calls = new Map();
  const batches = [];
  const api = http.createServer(async (req, res) => {
    let raw = "";
    for await (const part of req) raw += part;
    const reply = (data) => res.end(JSON.stringify(data));
    res.setHeader("content-type", raw ? "application/graphql-response+json" : "application/json");
    if (req.url.startsWith("/user/installations")) return reply({ installations: [] });
    if (req.url.includes("/stacks?")) return reply([]);
    const { operationName, query, variables } = JSON.parse(raw);
    assert.equal(operationName, "PullRequestSummary");
    const data = {},
      errors = [],
      batch = [];
    for (const [key, n] of Object.entries(variables)) {
      if (!key.endsWith("_number")) continue;
      const alias = key.replace("number", "repository");
      assert(query.includes(alias + ":repository("));
      batch.push(n);
      if (!calls.has(n)) calls.set(n, []);
      calls.get(n).push(Date.now());
      const seed = seedSnapshot(n);
      const failure = n === 14 && calls.get(n).length <= failures;
      if (failure)
        errors.push({ message: "unavailable", type: "FORBIDDEN", path: [alias, "pullRequest"] });
      data[alias] = {
        pullRequest:
          n === 13 || failure
            ? null
            : {
                number: n,
                title: "host " + n,
                url: href(n),
                state: (seed?.state ?? "open").toUpperCase(),
                updatedAt: seed?.updatedAt ?? ago(0),
                closedAt: seed?.closedAt ?? null,
                mergedAt: n === 6 ? ago(10) : null,
                isDraft: false,
                mergeable: "MERGEABLE",
                reviewDecision: null,
                additions: 2,
                deletions: 1,
                changedFiles: 1,
                headRefName: "topic",
                baseRefName: "main",
                author: null,
                latestReviews: { nodes: [] },
                commits: { nodes: [] },
                stack: null,
                stackEntry: null,
              },
      };
    }
    batches.push(batch);
    if (retryMode && batches.length === 1) {
      if (retryMode === "rate") {
        res.statusCode = 429;
        res.setHeader("retry-after", "4");
        return reply({ message: "API rate limit exceeded" });
      }
      return reply({ errors: [{ message: "failed", type: "FORBIDDEN" }] });
    }
    reply(errors.length ? { data, errors } : { data });
  });
  try {
    await Promise.all([mkdir(base), mkdir(repo)]);
    execFileSync("git", ["-C", repo, "init", "-q"]);
    execFileSync("git", ["-C", repo, "remote", "add", "origin", "https://github.com/Org/Repo.git"]);
    await writeFile(
      dir + "/gh",
      '#!/bin/sh\n[ "$1 $2" = "config get" ] || exit 1\necho "$FIXTURE_ROOT/api"\n',
      { mode: 0o755 },
    );
    await writeFile(
      dir + "/shell",
      '#!/bin/sh\necho __T3CODE_ENV_PATH_START__; echo "$PATH"; echo __T3CODE_ENV_PATH_END__\n',
      { mode: 0o755 },
    );
    api.listen(dir + "/api");
    await once(api, "listening");
    const env = {
      FIXTURE_ROOT: dir,
      SHELL: dir + "/shell",
      PATH: dir + ":/usr/bin:/bin",
      GH_TOKEN: "personal",
      GITHUB_TOKEN: "",
      GH_CONFIG_DIR: dir,
      T3CODE_FEATURE_FLAGS: "github_app_client_id=mock",
    };
    const read = (db, id) =>
      JSON.parse(
        db
          .prepare("SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?")
          .get(String(id)).payload_json,
      );
    await withServer(
      binary,
      base,
      async (db, _get, session) => {
        const created = await firstFrame(session, "projects.mutate", {
          type: "project.create",
          commandId: "create",
          projectId: "p",
          title: "repo",
          workspaceRoot: repo,
        });
        assert.equal(created._tag, "Success");
        for (const n of ids) {
          thread(db, String(n));
          const t = read(db, n);
          t.settledOverride = n === 9 ? "settled" : "active";
          if (n === 8) t.archivedAt = ago(5);
          if (n === 9) t.settledAt = ago(5);
          t.pullRequests = [
            {
              host: "github.com",
              repository: "org/repo",
              number: n,
              url: href(n),
              source: n === 10 ? "stack-dismissed" : "manual",
              linkedAt: ago(120),
              snapshot: seedSnapshot(n),
              stack: null,
            },
          ];
          db.prepare(
            "UPDATE orchestration_v2_projection_threads SET payload_json=?,archived_at=? WHERE thread_id=?",
          ).run(JSON.stringify(t), t.archivedAt, String(n));
        }
      },
      env,
    );
    calls.clear();
    batches.length = 0;
    return await withServer(
      binary,
      base,
      async (db, _get, session) => {
        if (retryMode) {
          await until(() => calls.has(1), binary + " startup lookup");
          const refresh = () =>
            firstFrame(session, "pullRequests.invalidate", {
              reference: { projectId: "p", host: "github.com", repository: "Org/Repo", number: 1 },
            });
          await delay(180);
          assert.equal(read(db, 1).pullRequests[0].snapshot.title, "seed");
          assert.equal((await refresh())._tag, "Success");
          if (retryMode === "rate") {
            await delay(500);
            assert.equal(calls.get(1).length, 1, binary + " provider cooldown");
            await delay(Math.max(0, calls.get(1)[0] + 4300 - Date.now()));
            assert.equal((await refresh())._tag, "Success");
          }
          await until(
            () => read(db, 1).pullRequests[0].snapshot.title === "host 1",
            binary + " recovered after " + retryMode,
          );
          assert.equal(calls.get(1).length, 2);
          return { recovered: retryMode };
        }
        await until(
          () => expected.every((n) => calls.has(n)),
          binary + " first sweep " + JSON.stringify([...calls.keys()]),
        );
        await until(
          () => read(db, 1).pullRequests[0].snapshot?.title === "host 1",
          binary + " first snapshot",
        );
        const first = Math.min(...[...calls.values()].map((list) => list[0]));
        await delay(Math.max(0, first + minutes * 60000 - Date.now()));
        await until(() => calls.get(1).length >= minutes + 1, binary + " last scheduled sweep");
        await delay(500);
        assert.deepEqual(
          [...calls.keys()].sort((a, b) => a - b),
          expected,
        );
        const elapsed = Object.fromEntries(
          [...calls].map(([n, list]) => [n, list.map((t) => Math.round((t - first) / 60000))]),
        );
        const snapshots = ids.map((n) => read(db, n).pullRequests[0].snapshot);
        for (const n of expected.filter((n) => ![13, 14].includes(n)))
          assert.equal(snapshots[n - 1]?.title, "host " + n, binary + " #" + n);
        assert.equal(snapshots[12], null);
        const recoveredAt = 2 ** failures - 1;
        assert.equal(snapshots[13]?.title ?? null, minutes >= recoveredAt ? "host 14" : null);
        const attempts = Array.from({ length: failures }, (_, i) => 2 ** i - 1);
        for (let minute = recoveredAt; minute <= minutes; minute++) attempts.push(minute);
        assert.deepEqual(
          elapsed[14],
          attempts.filter((minute) => minute <= minutes),
        );
        assert.deepEqual(
          elapsed[2],
          Array.from({ length: 1 + Math.floor(minutes / 5) }, (_, i) => i * 5),
        );
        assert.deepEqual(
          elapsed[13],
          Array.from({ length: 1 + Math.floor(minutes / 15) }, (_, i) => i * 15),
        );
        const startupBatch = Math.max(...batches.map((b) => b.length));
        assert(startupBatch > 1 && startupBatch <= 25);
        if (bulk.length) assert(batches.length >= 2);
        return {
          elapsed,
          snapshots: snapshots.map((v) => v && { ...v, syncedAt: "<time>" }),
          batched: startupBatch > 1,
        };
      },
      env,
    );
  } finally {
    api.closeAllConnections();
    if (api.listening) await new Promise((done) => api.close(done));
    await rm(dir, { recursive: true, force: true });
  }
}
const [reference, actual] = await Promise.all([
  exercise(resolve(official)),
  exercise(resolve(native)),
]);
assert.deepEqual(actual, reference);
console.log(
  retryMode
    ? "Explicit refresh matched after " + retryMode + " failure."
    : "Startup + " + minutes + " minutes matched for " + ids.length + " linked PRs.",
);
