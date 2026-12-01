// Exercise local PR linkage through the public command, query and thread stream.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtemp, mkdir, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { thread, at } from "./thread-fixture.mjs";
import { set } from "./queue-fixture.mjs";

const dispatch = "orchestration.dispatchCommand",
  query = "pullRequests.linkedThreads";
const key = { host: " GitHub.Com ", repository: " ORG/Fix%20(Ä) ", number: 12 };
const ref = { ...key, projectId: "p" };
const url = "https://github.com/ORG/Fix%20(%C3%84)/pull/12";
const link = (threadId, commandId, extra = {}) => ({
  type: "thread.pull-request.link",
  threadId,
  commandId,
  ...key,
  url,
  source: "manual",
  ...extra,
});
const unlink = (threadId, commandId, extra = {}) => ({
  type: "thread.pull-request.unlink",
  threadId,
  commandId,
  ...key,
  ...extra,
});
const snapshot = {
  state: "open",
  title: "Review",
  headBranch: "topic",
  baseBranch: "main",
  isDraft: false,
  updatedAt: null,
  syncedAt: at,
};
const sync = (threadId, commandId, extra = {}) => ({
  type: "thread.pull-request-link.sync",
  threadId,
  commandId,
  ...key,
  snapshot,
  stack: null,
  ...extra,
});

async function exercise(binary) {
  const root = await mkdtemp(path.join(os.tmpdir(), "t3-pr-links-")),
    seen = {};
  const env = {
    PATH: root + ":/usr/bin:/bin",
    GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_CONFIG_NOSYSTEM: "1",
    GH_TOKEN: "",
    GITHUB_TOKEN: "",
    GH_ENTERPRISE_TOKEN: "",
    GITHUB_ENTERPRISE_TOKEN: "",
    GIT_ALLOW_PROTOCOL: "file",
  };
  try {
    await writeFile(root + "/gh", "#!/bin/sh\nexit 1\n", { mode: 0o755 });
    await mkdir(root + "/repo");
    execFileSync("git", ["-C", root + "/repo", "init", "-q"]);
    execFileSync("git", [
      "-C",
      root + "/repo",
      "remote",
      "add",
      "origin",
      "https://github.com/org/example.git",
    ]);
    await withServer(
      binary,
      root,
      async (db, get, auth) => {
        const c = await connect(auth);
        const send = async (input) =>
          (seen[input.commandId] = await c.call(dispatch, input));
        const read = async (label, input = ref) =>
          (seen[label] = await c.call(query, input));
        const payload = (id) =>
          JSON.parse(
            db
              .prepare(
                "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?",
              )
              .get(id).payload_json,
          );
        try {
          for (const [id, cwd] of [
            ["p", root],
            ["other-project", root + "/repo"],
          ]) {
            assert.equal(
              (
                await c.call("projects.mutate", {
                  type: "project.create",
                  commandId: id,
                  projectId: id,
                  title: id,
                  workspaceRoot: cwd,
                })
              )._tag,
              "Success",
            );
          }
          for (const id of [
            "normal",
            "archive",
            "side",
            "deleted",
            "legacy",
            "dismiss",
            "parallel",
            "branch",
            "fault",
          ])
            thread(db, id, null, id === "side");
          for (const [id, col, field] of [
            ["archive", "archived_at", "archivedAt"],
            ["deleted", "deleted_at", "deletedAt"],
          ]) {
            set(db, "threads", "thread_id", id, {
              [field]: at,
              settledOverride: "settled",
            });
            db.prepare(
              "UPDATE orchestration_v2_projection_threads SET " +
                col +
                "=? WHERE thread_id=?",
            ).run(at, id);
          }
          await read("empty");
          await read("omitted optional", {
            ...ref,
            host: null,
            expectedAccountId: null,
            allowStale: null,
          });
          await read("bare repository", {
            ...ref,
            repository: "no-slash",
            projectId: "absent",
          });
          const stream = c.stream("orchestration.subscribeThread", {
            threadId: "normal",
            requestCompletionMarker: true,
          });
          await until(
            () => stream.list.some((x) => x.kind === "synchronized"),
            "thread snapshot",
          );
          await send(
            link("normal", "first", {
              repositoryWebUrl: "https://github.com/org/example",
            }),
          );
          const first = payload("normal").pullRequests;
          assert.equal(first.length, 1);
          seen.firstLink = first;
          await send(
            link("normal", "duplicate", {
              url: "https://ignored.invalid",
              source: "agent",
            }),
          );
          assert.deepEqual(payload("normal").pullRequests, first);
          seen.replay = await c.call(dispatch, link("normal", "first"));
          await send(sync("normal", "sync"));
          assert.deepEqual(
            payload("normal").pullRequests[0].snapshot,
            snapshot,
          );
          await send(sync("normal", "orphan-sync", { number: 900 }));
          await send(unlink("normal", "orphan-unlink", { number: 900 }));
          await send(link("archive", "archived"));
          await send(link("side", "side-chat"));
          await send(link("deleted", "deleted-thread"));
          await read("visible");
          assert.deepEqual(seen.visible.value.threads.map((x) => x.id).sort(), [
            "archive",
            "normal",
          ]);
          await read("across projects", {
            ...ref,
            projectId: "unknown",
            repository: "org/fix (ä)",
          });
          await read("distinct number", { ...ref, number: 9 });
          await read("other host", {
            ...ref,
            host: "github.enterprise.invalid",
          });
          await read("missing host", {
            ...ref,
            host: undefined,
            projectId: "absent",
          });
          for (let i = 0; i < 50; i++) {
            const result = await c.call(query, {
              ...ref,
              host: undefined,
              projectId: "other-project",
            });
            if (result.value?.threads?.length) {
              seen.identity = result;
              break;
            }
            await new Promise((r) => setTimeout(r, 50));
          }
          assert(seen.identity, "resolved project remote");
          const older = {
            projectId: "p",
            repository: "org/BASE",
            number: 2,
            url: "https://github.com/org/BASE/pull/2",
          };
          set(db, "threads", "thread_id", "branch", {
            branchPullRequest: older,
          });
          await send(link("branch", "keep-branch"));
          seen.branch = payload("branch").pullRequests;
          assert.equal(seen.branch[0].number, 2);
          set(db, "threads", "thread_id", "legacy", {
            linkedPullRequest: older,
          });
          await send(link("legacy", "keep-legacy"));
          seen.legacy = payload("legacy").pullRequests;
          await send(
            unlink("legacy", "remove-legacy", {
              repository: "org/base",
              number: 2,
            }),
          );
          assert.equal(payload("legacy").linkedPullRequest, null);
          await send(link("dismiss", "auto-stack", { source: "stack" }));
          await send(unlink("dismiss", "dismiss-stack"));
          seen.dismissed = payload("dismiss").pullRequests;
          assert.equal(seen.dismissed[0].source, "stack-dismissed");
          await send(link("dismiss", "suppressed", { source: "stack" }));
          assert.deepEqual(payload("dismiss").pullRequests, seen.dismissed);
          await read("hidden stack");
          await send(
            link("dismiss", "restore", {
              source: "manual",
              url: url + "/files",
            }),
          );
          seen.restored = payload("dismiss").pullRequests;
          await until(
            () =>
              stream.list.some(
                (x) => x.event?.type === "thread.pull-request-link-updated",
              ),
            "link delta",
          );
          seen.deltas = stream.list
            .filter((x) => x.kind === "event")
            .map((x) => [x.event.type, x.event.payload]);
          stream.stop();
          const layers = [12, 15].map((number) => ({
            number,
            headBranch: "topic" + number,
            state: "open",
          }));
          const stack = {
            kind: "native",
            id: "pair",
            number: 76,
            url: url + "/stack",
            base: "main",
            layers,
          };
          await send(link("dismiss", "other-layer", { number: 15 }));
          await send(sync("dismiss", "stack-sync", { number: 15, stack }));
          const links = payload("dismiss").pullRequests;
          const watch = {
            startedAt: at,
            headSha: null,
            failedChecks: [],
            passed: false,
            passedChecks: [],
            remarksThrough: at,
            remarkIds: [],
            conflicting: false,
            wakes: 0,
          };
          set(db, "threads", "thread_id", "dismiss", {
            pullRequests: [{ ...links[0], watch }, ...links.slice(1)],
          });
          await send(unlink("dismiss", "dismiss-via-sibling"));
          seen.endedWatch = payload("dismiss").pullRequests[0];
          assert.equal(seen.endedWatch.source, "stack-dismissed");
          assert.deepEqual(seen.endedWatch.endedWatch, watch);
          await send(
            link("normal", "unicode-path", {
              repository: "Org/%C4%B0/%FF",
              number: 820,
            }),
          );
          await read("escaped unicode", {
            ...ref,
            repository: "org/i\u0307/%ff",
            number: 820,
          });
          assert.equal(seen["escaped unicode"].value.threads.length, 1);
          const cc = link("parallel", "same-command");
          const result = await Promise.all([
            c.call(dispatch, cc),
            c.call(dispatch, cc),
          ]);
          assert.deepEqual(result[0], result[1]);
          seen.concurrent = result[0];
          for (const [name, v] of [
            ["host", " "],
            ["number", 0],
            ["repository", 7],
            ["projectId", null],
            ["expectedAccountId", false],
            ["allowStale", "true"],
          ])
            await read("invalid " + name, { ...ref, [name]: v });
          db.exec(
            "CREATE TRIGGER reject_pr BEFORE UPDATE ON orchestration_v2_projection_threads WHEN OLD.thread_id='fault' BEGIN SELECT RAISE(ABORT,'fixture write failed'); END",
          );
          await send(link("fault", "failed-write"));
          assert.equal(seen["failed-write"]._tag, "Failure");
          db.exec("DROP TRIGGER reject_pr");
          seen.retryWrite = await c.call(
            dispatch,
            link("fault", "failed-write"),
          );
          db.exec(
            "CREATE TRIGGER reject_sync BEFORE UPDATE ON orchestration_v2_projection_threads WHEN OLD.thread_id='fault' BEGIN SELECT RAISE(ABORT,'fixture sync failed'); END",
          );
          await send(sync("fault", "failed-sync"));
          assert.equal(seen["failed-sync"]._tag, "Failure");
          db.exec("DROP TRIGGER reject_sync");
          const saved = payload("fault");
          const restore = () =>
            db
              .prepare(
                "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id='fault'",
              )
              .run(JSON.stringify(saved));
          for (const [field, value] of [
            ["host", 12],
            ["host", null],
            ["repository", null],
            ["repository", 16],
          ]) {
            set(db, "threads", "thread_id", "fault", {
              pullRequests: [{ ...saved.pullRequests[0], [field]: value }],
            });
            await read("stored " + field + " " + value);
            restore();
          }
          set(db, "threads", "thread_id", "fault", { pullRequests: ["text"] });
          await read("malformed stored link");
          restore();
          db.prepare(
            "UPDATE orchestration_v2_projection_threads SET archived_at='invalid' WHERE thread_id='fault'",
          ).run();
          await read("invalid result date");
          db.prepare(
            "UPDATE orchestration_v2_projection_threads SET archived_at=NULL WHERE thread_id='fault'",
          ).run();
          thread(db, "discover");
          const observed = {
            workspaceRoot: root,
            branch: null,
            worktreePath: null,
            linkedPullRequest: null,
            branchPullRequest: null,
          };
          const replacement = {
            ...older,
            number: 38,
            url: "https://github.com/org/base/pull/38",
          };
          const discover = (commandId, extra = {}) => ({
            type: "thread.pull-request.sync",
            threadId: "discover",
            commandId,
            projectId: "p",
            snapshotSequence: 0,
            expected: observed,
            branchPullRequest: older,
            ...extra,
          });
          await send(discover("discover-first"));
          assert.deepEqual(payload("discover").branchPullRequest, older);
          const current = { ...observed, branchPullRequest: older };
          for (const [name, extra] of [
            ["project", { projectId: "gone" }],
            [
              "workspace",
              { expected: { ...current, workspaceRoot: root + "/moved" } },
            ],
            ["branch", { expected: { ...current, branch: "other" } }],
            ["worktree", { expected: { ...current, worktreePath: "another" } }],
            ["old branch PR", { expected: observed }],
            [
              "old link",
              { expected: { ...current, linkedPullRequest: older } },
            ],
            ["stale sequence", { linkedPullRequest: replacement }],
          ]) {
            await send(
              discover("stale " + name, { expected: current, ...extra }),
            );
            assert.equal(seen["stale " + name]._tag, "Failure");
          }
          await send(
            discover("branch-only tolerates old sequence", {
              expected: current,
            }),
          );
          const head = db
            .prepare("SELECT MAX(sequence) AS head FROM orchestration_events")
            .get().head;
          await send(
            discover("accepted replacement", {
              snapshotSequence: head,
              expected: current,
              linkedPullRequest: replacement,
              branchPullRequest: null,
            }),
          );
          assert.deepEqual(payload("discover").linkedPullRequest, replacement);
          seen.replacementLinks = payload("discover").pullRequests;
          await send(discover("archive discovery", { threadId: "archive" }));
          await send(discover("deleted discovery", { threadId: "deleted" }));
          const original = db
            .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
            .get().scopes;
          try {
            db.prepare("UPDATE auth_sessions SET scopes=?").run(
              '["orchestration:read"]',
            );
            seen.readOnlyWrite = await firstFrame(
              auth,
              dispatch,
              unlink("normal", "denied"),
            );
            db.prepare("UPDATE auth_sessions SET scopes=?").run("[]");
            seen.deniedRead = await firstFrame(auth, query, ref);
          } finally {
            db.prepare("UPDATE auth_sessions SET scopes=?").run(original);
          }
          db.prepare(
            "UPDATE orchestration_v2_projection_threads SET updated_at=?",
          ).run(at);
          await read("stable tie order");
          for (const [id, patch] of [
            ["archived-detached", { archivedAt: at }],
            ["settled-detached", { settledAt: at }],
            ["override-detached", { settledOverride: "settled" }],
            ["deleted-detached", { deletedAt: at }],
          ]) {
            thread(db, id);
            set(db, "threads", "thread_id", id, {
              branchPullRequest: older,
              ...patch,
            });
            if (patch.archivedAt || patch.deletedAt) {
              const column = patch.archivedAt ? "archived_at" : "deleted_at";
              db.prepare(
                "UPDATE orchestration_v2_projection_threads SET " +
                  column +
                  "=? WHERE thread_id=?",
              ).run(at, id);
            }
          }
          seen.events = db
            .prepare(
              "SELECT command_id,event_type,metadata_json,payload_json FROM orchestration_events WHERE event_type IN ('thread.pull-request-synced','thread.pull-request-link-updated') ORDER BY sequence",
            )
            .all()
            .map((r) => [
              r.command_id,
              r.event_type,
              JSON.parse(r.metadata_json),
              JSON.parse(r.payload_json),
            ]);
          seen.receipts = db
            .prepare(
              "SELECT command_id,command_type,status,result_sequence,error FROM orchestration_command_receipts WHERE command_type LIKE 'thread.pull-request%' ORDER BY rowid",
            )
            .all();
        } finally {
          c.close();
        }
      },
      env,
    );
    await withServer(
      binary,
      root,
      async (db, get, auth) => {
        const recovered = () =>
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='branch'",
            )
            .get().payload_json;
        await until(
          () => JSON.parse(recovered()).branchPullRequest === null,
          "startup branch PR refresh",
        );
        seen.keptDetached = db
          .prepare(
            "SELECT thread_id,json_extract(payload_json,'$.branchPullRequest.number') number FROM orchestration_v2_projection_threads WHERE thread_id LIKE '%-detached' ORDER BY thread_id",
          )
          .all();
        assert.deepEqual(
          seen.keptDetached.map((x) => x.number),
          [2, 2, 2, 2],
        );
        seen.recoveredLinks = JSON.parse(recovered()).pullRequests;
        seen.startupSync = db
          .prepare(
            "SELECT event_type FROM orchestration_events WHERE stream_id='branch' AND command_id LIKE 'server:thread-pull-request:%'",
          )
          .all();
        assert.equal(seen.startupSync.length, 1);
        seen.restarted = await firstFrame(auth, query, ref);
        seen.restartedReplay = await firstFrame(
          auth,
          dispatch,
          link("normal", "first"),
        );
      },
      env,
    );
    await withServer(
      binary,
      root,
      async (db) => {
        seen.secondRestart = db
          .prepare(
            "SELECT count(*) n FROM orchestration_events WHERE stream_id='branch' AND command_id LIKE 'server:thread-pull-request:%'",
          )
          .get().n;
        assert.equal(seen.secondRestart, 1);
      },
      env,
    );
    return JSON.parse(
      JSON.stringify(seen, (_, v) =>
        typeof v === "string" &&
        /^\d{4}-\d\d-\d\dT/.test(v) &&
        v !== at &&
        !v.startsWith("1970-")
          ? "clock"
          : v,
      ),
    );
  } finally {
    await rm(root, { recursive: true, force: true });
  }
}
const [a, b] = process.argv.slice(2).map((p) => path.resolve(p));
const expected = await exercise(a),
  actual = await exercise(b);
for (const [label, value] of Object.entries(expected))
  assert.deepEqual(actual[label], value, label);
console.log(
  Object.keys(expected).length +
    " PR linkage observations matched commands, queries, events and persisted results",
);
