// Observe the revision stream through public RPC on isolated server instances.
import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { thread } from "./thread-fixture.mjs";
import { addRun } from "./queue-fixture.mjs";

const subscribe = "pullRequests.subscribeLinkedThreadRefreshes",
  dispatch = "orchestration.dispatchCommand";
const pr = {
  host: "github.com",
  repository: "Org/Repo",
  number: 14,
  url: "https://github.com/Org/Repo/pull/14",
  source: "manual",
};
const issue = {
  tracker: "linear",
  host: "tracker.invalid",
  scope: "Org",
  key: "X-1",
  projectId: "p",
  url: "https://tracker.invalid/X-1",
  displayKey: "X-1",
  title: "Test",
  source: "manual",
};
async function exercise(binary) {
  const root = await mkdtemp(path.join(os.tmpdir(), "t3-refresh-"));
  const seen = [];
  try {
    await withServer(binary, root, async (db, get, auth) => {
      const c = await connect(auth),
        secondClient = await connect(auth);
      const watched = c.stream(subscribe, {}),
        held = secondClient.stream(subscribe, {}, false);
      let n = 0;
      const cmd = (type, extra = {}, id = "main") =>
        c.call(dispatch, {
          type,
          threadId: id,
          commandId: "refresh-" + ++n,
          ...extra,
        });
      const success = async (type, p, id) =>
        assert.equal((await cmd(type, p, id))._tag, "Success", type);
      async function check(label, rev) {
        if (rev) await until(() => watched.list.at(-1) >= rev, label);
        await delay(70);
        seen.push([label, [...watched.list]]);
        assert.deepEqual(
          watched.list,
          Array.from({ length: rev }, (_, i) => i + 1),
          label,
        );
      }
      try {
        const environment = await (await get("/.well-known/t3/environment")).json();
        assert.equal(environment.capabilities.linkedThreadRefreshes, true);
        seen.push(["advertised", true]);
        await c.call("projects.mutate", {
          type: "project.create",
          projectId: "p",
          commandId: "project",
          title: "project",
          workspaceRoot: root,
        });
        for (const id of ["main", "side", "queued"])
          thread(db, id, null, id === "side");
        await check("no initial zero", 0);
        await success("thread.tag.set", { tag: "first", tagged: true });
        await check("first full event after start", 1);
        await success("thread.tag.set", { tag: "first", tagged: true });
        await check("known unlinked thread", 1);
        await success("thread.pull-request.link", pr);
        await check("link", 2);
        await success("thread.pull-request.link", {
          ...pr,
          repository: "ORG/REPO",
        });
        await check("duplicate in different case", 2);
        await success("thread.pin");
        await check("linked activity", 3);
        const start = performance.now();
        await success("thread.unpin");
        await success("thread.pin");
        await check("coalesced reorders", 3);
        await success("thread.issue.link", issue);
        await check("issue change during cooldown", 4);
        await success("thread.issue.unlink", issue);
        await check("issue removed", 5);
        await check("pending reorder", 6);
        assert(performance.now() - start >= 8500, "reorder cooldown");
        assert.deepEqual(held.list, [1], "single unacknowledged chunk");
        for (let i = 0; i < 6 && held.list.at(-1) !== 6; i++) {
          const old = held.chunks();
          held.ack();
          await until(() => held.chunks() > old, "queued revisions");
        }
        assert.deepEqual(held.list, watched.list);
        seen.push(["held delivery", held.chunks()]);
        held.stop();
        await until(() => held.exit(), "subscription cancellation");
        assert.equal(held.exit().cause[0]._tag, "Interrupt");
        const late = secondClient.stream(subscribe, {});
        await until(() => late.list.length, "replay latest revision");
        assert.deepEqual(late.list, [6]);
        late.stop();
        await success("thread.pull-request.link", pr, "side");
        await check("unknown side chat", 7);
        await success("thread.pull-request.unlink", pr, "side");
        await check("side chat stays hidden", 7);
        await success("thread.pull-request.unlink", pr);
        await check("last link removed", 8);
        db.exec(
          "CREATE TRIGGER reject_link BEFORE UPDATE ON orchestration_v2_projection_threads WHEN OLD.thread_id='main' BEGIN SELECT RAISE(ABORT,'link failed'); END",
        );
        assert.equal(
          (await cmd("thread.pull-request.link", pr))._tag,
          "Failure",
        );
        db.exec("DROP TRIGGER reject_link");
        await check("rollback", 8);
        const scopes = db
          .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
          .get().scopes;
        try {
          db.prepare("UPDATE auth_sessions SET scopes='[]'").run();
          const denied = await firstFrame(auth, subscribe, {});
          assert.equal(denied._tag, "Failure");
          seen.push(["denied", denied]);
        } finally {
          db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
        }
      } finally {
        c.close();
        secondClient.close();
      }
    });
    await withServer(binary, root, async (db, get, auth) => {
      const c = await connect(auth);
      try {
        // Only a run event is emitted: a restarted observer has no view for this thread.
        addRun(db, "queued", "one", 1, "queued");
        addRun(db, "queued", "two", 2, "queued");
        const result = await c.call(dispatch, {
          type: "queued-run.reorder",
          commandId: "queued",
          threadId: "queued",
          runId: "two",
          beforeRunId: "one",
        });
        assert.equal(result._tag, "Success");
        // A domain event before the first subscriber still advances the revision.
        const fresh = c.stream(subscribe, {});
        await until(() => fresh.list.length, "unknown thread activity");
        assert.deepEqual(fresh.list, [1]);
        seen.push(["restart", [...fresh.list]]);
      } finally {
        c.close();
      }
    });
    return seen;
  } finally {
    await rm(root, { recursive: true, force: true });
  }
}
const [official, native] = process.argv.slice(2).map((p) => path.resolve(p));
const [baseline, result] = await Promise.all([
  exercise(official),
  exercise(native),
]);
assert.deepEqual(result, baseline);
console.log(
  baseline.length + " linked-thread revision observations matched both servers",
);
