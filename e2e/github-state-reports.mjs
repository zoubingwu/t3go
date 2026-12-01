// A paired client's report triggers an independent read of the linked PR.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { once } from "node:events";
import {
  mkdir,
  readFile,
  readdir,
  mkdtemp,
  realpath,
  rm,
  writeFile,
} from "node:fs/promises";
import http from "node:http";
import { resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { at, thread } from "./thread-fixture.mjs";

async function exercise(binary) {
  const root = await realpath(await mkdtemp("/tmp/t3go-pr-report-"));
  const repo = root + "/repo",
    base = root + "/base";
  let state = "OPEN",
    mergeable = "MERGEABLE",
    avatar = "https://avatars.ghe.com/u/1?token=old",
    review = null,
    stack = false,
    fail = false,
    blocked;
  const calls = [],
    results = {};
  const server = http.createServer(async (req, res) => {
    let raw = "";
    for await (const part of req) raw += part;
    const body = raw ? JSON.parse(raw) : null;
    const reply = (data, code = 200) => {
      res.writeHead(code, {
        "content-type": body
          ? "application/graphql-response+json"
          : "application/json",
      });
      res.end(JSON.stringify(data));
    };
    if (req.url.startsWith("/user/installations"))
      return reply({ installations: [] });
    if (req.url.includes("/stacks?")) {
      calls.push(req.url);
      return reply(
        stack
          ? [
              {
                number: 4,
                base: "main",
                url: "https://github.com/org/repo",
                pull_requests: [32, 33].map((n) => ({
                  number: n,
                  head: { ref: "branch-" + n, sha: "sha-" + n },
                  title: "title-" + n,
                  state: "open",
                })),
              },
            ]
          : [],
      );
    }
    if (body?.operationName !== "PullRequestSummary")
      return reply({ message: "unexpected " + req.url }, 404);
    calls.push({ variables: body.variables, state, fail, stack });
    if (body.variables._0_number === 43 && blocked) await blocked.promise;
    if (fail)
      return reply({
        errors: [{ message: "fixture unavailable", type: "FORBIDDEN" }],
      });
    const data = {};
    for (const [key, number] of Object.entries(body.variables)) {
      if (!key.endsWith("_number")) continue;
      data[key.replace("number", "repository")] = {
        pullRequest: {
          number,
          title: "Host " + number,
          url: "https://github.com/org/repo/pull/" + number,
          state,
          isDraft: false,
          mergeable,
          reviewDecision: review,
          additions: 17,
          deletions: 3,
          changedFiles: 2,
          updatedAt: at,
          mergedAt: state === "MERGED" ? at : null,
          closedAt: state !== "OPEN" ? at : null,
          headRefName: "branch-" + number,
          baseRefName: "main",
          author: {
            __typename: "User",
            login: "author",
            name: null,
            avatarUrl: avatar,
          },
          latestReviews: {
            nodes: [
              {
                state: "APPROVED",
                isMinimized: false,
                author: { __typename: "User", login: "reviewer" },
              },
            ],
          },
          commits: {
            nodes: [{ commit: { statusCheckRollup: { state: "SUCCESS" } } }],
          },
          stack: stack ? { number: 4, size: 2, baseRefName: "main" } : null,
          stackEntry: stack ? { position: 1 } : null,
        },
      };
    }
    reply({ data });
  });
  const reference = {
    projectId: "p",
    repository: "Org/Repo",
    host: "github.com",
    number: 32,
  };
  const method = "pullRequests.reportState";
  try {
    await Promise.all([mkdir(base), mkdir(repo)]);
    execFileSync("git", ["-C", repo, "init", "-q"]);
    execFileSync("git", [
      "-C",
      repo,
      "remote",
      "add",
      "origin",
      "https://github.com/Org/Repo.git",
    ]);
    await writeFile(
      root + "/gh",
      '#!/bin/sh\nif [ "$1 $2" = "config get" ]; then echo "$FIXTURE_ROOT/api"; else exit 1; fi\n',
      { mode: 0o755 },
    );
    await writeFile(
      root + "/shell",
      '#!/bin/sh\necho __T3CODE_ENV_PATH_START__; echo "$PATH"; echo __T3CODE_ENV_PATH_END__\n',
      { mode: 0o755 },
    );
    server.listen(root + "/api");
    await once(server, "listening");
    const env = {
      FIXTURE_ROOT: root,
      PATH: root + ":/usr/bin:/bin",
      SHELL: root + "/shell",
      GH_TOKEN: "personal",
      GITHUB_TOKEN: "",
      GH_CONFIG_DIR: root,
      T3CODE_FEATURE_FLAGS: "github_app_client_id=mock",
    };
    await withServer(
      binary,
      base,
      async (db, _get, session) => {
        const c = await connect(session);
        try {
          assert.equal(
            (
              await c.call("projects.mutate", {
                type: "project.create",
                commandId: "create",
                projectId: "p",
                title: "repo",
                workspaceRoot: repo,
              })
            )._tag,
            "Success",
          );
          const feed = c.stream("pullRequests.subscribeRefreshes", {});
          const report = (fields = {}, ref = reference) =>
            c.call(method, { reference: ref, state: "merged", ...fields });
          for (const [label, fields, ref] of [
            ["unlinked", {}, { ...reference, number: 999 }],
            [
              "missing project",
              {},
              { ...reference, projectId: "unknown", host: undefined },
            ],
            [
              "wrong repo",
              {},
              { ...reference, repository: "else/other", host: undefined },
            ],
            [
              "ignored credential",
              {},
              {
                ...reference,
                number: 999,
                expectedAccountId: "not-the-viewer",
              },
            ],
            ["unknown field", { extra: 1 }, { ...reference, number: 999 }],
          ])
            results[label] = await report(fields, ref);
          for (const [label, input] of [
            ["invalid state", { reference, state: "MERGED" }],
            ["missing reference", { state: "open" }],
            ["invalid draft", { reference, state: "open", isDraft: null }],
          ]) {
            results[label] = await firstFrame(session, method, input);
          }
          const query = db.prepare(
            "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?",
          );
          const links = (id) =>
            JSON.parse(query.get(id).payload_json).pullRequests;
          const put = db.prepare(
            "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id=?",
          );
          for (const id of [
            "one",
            "two",
            "archived",
            "dismissed",
            "other",
            "settled",
          ]) {
            thread(db, id);
            const t = JSON.parse(query.get(id).payload_json);
            t.pullRequests = [
              {
                host: "github.com",
                repository: "org/repo",
                number: id === "other" ? 34 : 32,
                url: "https://github.com/org/repo/pull/32",
                linkedAt: at,
                source: id === "dismissed" ? "stack-dismissed" : "manual",
                snapshot: null,
                stack: null,
              },
            ];
            if (id === "archived") t.archivedAt = at;
            if (id === "settled") {
              t.settledAt = at;
              t.settledOverride = "settled";
            } else t.settledOverride = "active";
            put.run(JSON.stringify(t), id);
          }
          const snapshot = (id) => links(id)[0].snapshot;
          const visible = () =>
            ["one", "two", "settled"].every(
              (id) => snapshot(id)?.state === state.toLowerCase(),
            );
          const events = () =>
            db
              .prepare(
                "SELECT count(*) AS n FROM orchestration_events WHERE event_type='thread.pull-request-link-updated'",
              )
              .get().n;
          const clean = (v) =>
            JSON.parse(
              JSON.stringify(v, (key, x) =>
                ["syncedAt", "linkedAt"].includes(key) ? "<time>" : x,
              ),
            );
          calls.length = 0;
          results.first = await report();
          await until(visible, "confirmed host state").catch((e) => {
            throw new Error(
              JSON.stringify({
                result: results.first,
                calls,
                states: ["one", "two", "settled"].map(snapshot),
              }),
              { cause: e },
            );
          });
          results.confirmed = clean(
            ["one", "two", "settled", "archived", "dismissed", "other"].map(
              links,
            ),
          );
          assert.equal(snapshot("one").state, "open");
          assert.equal(calls.length, 1);
          const count = events();
          results.concurrent = await Promise.all(
            Array.from({ length: 8 }, () =>
              report(
                {},
                { ...reference, host: "GITHUB.COM", repository: "org/repo" },
              ),
            ),
          );
          await delay(180);
          assert.equal(calls.length, 1);
          mergeable = "UNKNOWN";
          avatar = "https://avatars.ghe.com/u/1?token=rotated";
          results.draftFalse = await report({ isDraft: false });
          await until(
            () => calls.length === 2,
            "draft false differs from missing",
          );
          await delay(200);
          assert.equal(events(), count);
          results.retained = clean(snapshot("one"));
          review = "CHANGES_REQUESTED";
          state = "CLOSED";
          results.draftTrue = await report({ isDraft: true });
          await until(visible, "confirmed closed");
          results.closed = clean(snapshot("one"));
          results.saved = events();
          fail = true;
          results.failure = await report({ state: "open" });
          await until(() => calls.length >= 4, "failed lookup");
          await delay(120);
          assert.equal(events(), results.saved);
          fail = false;
          state = "OPEN";
          stack = true;
          results.stack = await report({ state: "closed" });
          await until(
            () =>
              ["one", "two"].every(
                (id) =>
                  links(id).find((l) => l.number === 33)?.snapshot?.state ===
                  "open",
              ),
            "stack sibling",
          ).catch((e) => {
            throw new Error(JSON.stringify({ calls, links: links("one") }), {
              cause: e,
            });
          });
          results.stacked = clean(["one", "two", "settled"].map(links));
          assert.equal(links("settled").length, 1);
          results.requests = structuredClone(calls);
          results.refreshFeed = feed.list.slice();
          const cacheDir = base + "/caches/pull-requests";
          const cacheNames = (await readdir(cacheDir))
            .filter((v) => v.startsWith("pr-v2"))
            .sort();
          results.persisted = {};
          for (const op of ["summary", "stack:false"])
            for (const n of [32, 33]) {
              const name = [
                op,
                "github",
                "github.com",
                "org/repo",
                "p",
                repo,
                String(n),
                "",
                "",
              ]
                .map(encodeURIComponent)
                .join(":");
              const key =
                "pr-v2%3A" + createHash("sha256").update(name).digest("hex");
              assert.ok(cacheNames.includes(key), name);
              const [entry, expiry] = JSON.parse(
                await readFile(cacheDir + "/" + key, "utf8"),
              );
              assert.ok(Math.abs(expiry - entry.value.expiresAt) < 1000);
              assert.ok(expiry > Date.now());
              results.persisted[op + n] = entry.value.payload.replace(
                /"observedAt":\d+/g,
                '"observedAt":0',
              );
            }
          for (const id of ["one", "two", "other", "dismissed"]) {
            const t = JSON.parse(query.get(id).payload_json);
            t.settledAt = at;
            t.settledOverride = "settled";
            put.run(JSON.stringify(t), id);
          }
          results.filesOnly = await c.call("pullRequests.invalidate", {
            reference,
            filesViewedOnly: true,
          });
          const before = calls.length;
          await delay(120);
          assert.equal(calls.length, before);
          results.explicitRefresh = await c.call("pullRequests.invalidate", {
            reference,
          });
          await until(
            () => calls.length >= before + 2,
            "explicit refresh of a linked stack",
          );
          await until(
            () => feed.list.length >= 1,
            "user-requested refresh notification",
          );
          results.notified = feed.list.slice();
          feed.stop();
          stack = false;
          thread(db, "fresh");
          const mutate = (type, number) =>
            c.call("orchestration.dispatchCommand", {
              type: "thread.pull-request." + type,
              commandId: type + number,
              threadId: "fresh",
              host: "github.com",
              repository: "Org/Repo",
              number,
              ...(type === "link"
                ? {
                    url: "https://github.com/org/repo/pull/" + number,
                    source: "manual",
                  }
                : {}),
            });
          assert.equal((await mutate("link", 42))._tag, "Success");
          await until(
            () => links("fresh").some((l) => l.snapshot?.title === "Host 42"),
            "freshly linked PR",
          );
          results.newLink = clean(links("fresh"));
          blocked = Promise.withResolvers();
          try {
            assert.equal((await mutate("link", 43))._tag, "Success");
            await until(
              () => calls.some((v) => v.variables?._0_number === 43),
              "read before unlink",
            );
            assert.equal((await mutate("unlink", 43))._tag, "Success");
          } finally {
            blocked.resolve();
            blocked = null;
          }
          await delay(180);
          results.unlinkDuringRead = links("fresh").map((v) => v.number);
          assert.deepEqual(results.unlinkDuringRead, [42]);
          await mutate("unlink", 42);
          const scopes = db
            .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
            .get().scopes;
          try {
            db.prepare("UPDATE auth_sessions SET scopes=?").run(
              JSON.stringify(["source-control:write"]),
            );
            results.denied = await firstFrame(session, method, {
              reference,
              state: "open",
            });
            db.prepare("UPDATE auth_sessions SET scopes=?").run(
              JSON.stringify(["orchestration:read"]),
            );
            results.allowed = await firstFrame(session, method, {
              reference,
              state: "closed",
            });
          } finally {
            db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
          }
        } finally {
          c.close();
        }
      },
      env,
    );
    state = "MERGED";
    stack = false;
    calls.length = 0;
    await withServer(
      binary,
      base,
      async (db, _get, session) => {
        const count = () =>
          calls.filter((v) => v.variables?._0_number === 32).length;
        results.restart = await firstFrame(session, method, {
          reference,
          state: "closed",
        });
        const saved = () =>
          JSON.parse(
            db
              .prepare(
                "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='one'",
              )
              .get().payload_json,
          ).pullRequests[0].snapshot;
        await until(
          () => saved().state === "merged",
          "first identical report after restart",
        );
        results.restartReads = count();
        results.postRestartState = saved().state;
        if (process.env.T3GO_REPORT_CAPACITY === "1") {
          const client = await connect(session);
          try {
            for (let i = 0; i < 2047; i += 24) {
              const batch = await Promise.all(
                Array.from({ length: Math.min(24, 2047 - i) }, (_, j) =>
                  client.call(
                    method,
                    {
                      reference: { ...reference, number: 1000 + i + j },
                      state: "open",
                    },
                    30000,
                  ),
                ),
              );
              assert(batch.every((v) => v._tag === "Success"));
            }
            const before = count();
            await client.call(method, { reference, state: "closed" });
            await delay(160);
            assert.equal(count(), before);
            await client.call(method, {
              reference: { ...reference, number: 3047 },
              state: "open",
            });
            await client.call(method, { reference, state: "closed" });
            await until(() => count() === before + 1, "evicted oldest report");
            results.evictionReads = count() - before;
          } finally {
            client.close();
          }
        }
        if (process.env.T3GO_SLOW_PR_REPORT === "1") {
          const start = Date.now();
          await delay(299000);
          await firstFrame(session, method, { reference, state: "closed" });
          await delay(180);
          assert.equal(
            count(),
            results.restartReads,
            "dedupe just before five minutes",
          );
          await delay(Math.max(0, start + 300200 - Date.now()));
          await firstFrame(session, method, { reference, state: "closed" });
          await until(
            () => count() > results.restartReads,
            "same report after five minutes",
          );
          results.expiredReads = count() - results.restartReads;
        }
      },
      env,
    );
    return results;
  } catch (e) {
    throw new Error(binary + " after " + Object.keys(results).at(-1), {
      cause: e,
    });
  } finally {
    server.closeAllConnections();
    if (server.listening) await new Promise((done) => server.close(done));
    await rm(root, { recursive: true, force: true });
  }
}

const [official, native] = process.argv.slice(2).map((v) => resolve(v));
assert(official && native);
const [expected, actual] = await Promise.all([
  exercise(official),
  exercise(native),
]);
for (const label of Object.keys(expected))
  assert.deepEqual(actual[label], expected[label], label);
console.log(
  Object.keys(expected).length + " PR report observations matched the release.",
);
