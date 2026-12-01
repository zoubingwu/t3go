// Use real clocks and file-backed databases so the launch schedule and reader/writer interleaving are exercised.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, readFile, writeFile, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { withServer, firstFrame } from "./server-fixture.mjs";
const binaries = process.argv.slice(2, 4).map((p) => path.resolve(p));
assert.equal(binaries.length, 2);
const base = await mkdtemp(path.join(os.tmpdir(), "t3-live-maintenance-"));
async function run(binary, index, recent) {
  const home = path.join(base, String(index), recent ? "recent" : "due"),
    dir = path.join(home, "userdata");
  await mkdir(dir, { recursive: true });
  const stamp = path.join(dir, "compacted-at-v2"),
    started = Date.now();
  const initial = String(started - (recent ? 60000 : 7 * 3600000));
  await writeFile(stamp, initial);
  return withServer(binary, home, async (db, _, client) => {
    const at = "2024-01-01T00:00:00.000Z";
    db.exec("BEGIN IMMEDIATE");
    try {
      const event = db.prepare(
        "INSERT INTO orchestration_events(event_id,aggregate_kind,stream_id,stream_version,event_type,occurred_at,actor_kind,payload_json,metadata_json,application_event_version) VALUES(?,'thread','stream',?,?,?,'server',?,'{}',2)",
      );
      const add = (n, tag, p = {}) =>
        Number(
          event.run("compaction-" + n, n, tag, at, JSON.stringify(p))
            .lastInsertRowid,
        );
      add(0, "thread.created");
      let anchor;
      for (let i = 1; i <= 500; i++) {
        const seq = add(
          i,
          i === 400 ? "subagent.updated" : "thread.updated",
          i === 400 ? { prompt: "shared" } : {},
        );
        if (i === 400) anchor = seq;
      }
      const head = add(501, "thread.updated");
      db.exec(`CREATE TRIGGER append_reference AFTER DELETE ON orchestration_events WHEN old.event_id='compaction-1' BEGIN
      INSERT INTO orchestration_events(event_id,aggregate_kind,stream_id,stream_version,event_type,occurred_at,actor_kind,payload_json,metadata_json,application_event_version)
      VALUES('new-reference','thread','new-stream',0,'subagent.updated','2024-01-01T00:00:00.000Z','server','{"promptSequence":${anchor}}','{}',2); END`);
      const meta = db.prepare(
        "INSERT OR REPLACE INTO orchestration_v2_projection_metadata(projection_name,schema_version,last_sequence,updated_at) VALUES(?,2,?,?)",
      );
      meta.run("event-log-prune-mark", head, at);
      meta.run("thread-projections", head, at);
      db.prepare(
        "INSERT INTO orchestration_v2_projection_threads(thread_id,project_id,title,default_provider,runtime_mode,interaction_mode,created_at,updated_at,deleted_at,payload_json) VALUES('erased','p','private','codex','full-access','default',?,?,?,?)",
      ).run(at, at, at, '{"title":"private","guestShare":"private"}');
      db.prepare(
        "INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,streaming,created_at,updated_at,payload_json) VALUES('leftover','erased','user',0,?,?,'{}')",
      ).run(at, at);
      db.exec("COMMIT");
    } catch (e) {
      db.exec("ROLLBACK");
      throw e;
    }
    const notBefore = Date.now() + 63000;
    let probes = 0;
    while (
      recent
        ? Date.now() < notBefore
        : (await readFile(stamp, "utf8")) === initial
    ) {
      assert(Date.now() - started < 95000, "maintenance deadline");
      assert.equal(
        (await firstFrame(client, "server.probe", {}))._tag,
        "Success",
      );
      probes++;
      await delay(700);
    }
    assert(probes > 3);
    const ids = db
      .prepare(
        "SELECT event_id FROM orchestration_events WHERE event_id LIKE 'compaction-%' OR event_id='new-reference' ORDER BY sequence",
      )
      .all()
      .map((e) => e.event_id);
    const summary = db
      .prepare(
        "SELECT title,json_extract(payload_json,'$.guestShare') guest FROM orchestration_v2_projection_threads WHERE thread_id='erased'",
      )
      .get();
    const content = db
      .prepare(
        "SELECT count(*) n FROM orchestration_v2_projection_messages WHERE thread_id='erased'",
      )
      .get().n;
    const done = await readFile(stamp, "utf8");
    if (recent) {
      assert.equal(done, initial);
      assert.equal(ids.length, 502);
      assert.equal(content, 1);
      assert.equal(summary.title, "private");
    } else {
      assert(Number(done) >= started + 58000);
      assert.deepEqual(ids, [
        "compaction-0",
        "compaction-400",
        "compaction-501",
        "new-reference",
      ]);
      assert.equal(content, 0);
      assert.equal(summary.title, "Deleted thread");
      assert.equal(summary.guest, null);
    }
    return [ids, summary, content];
  });
}
try {
  const jobs = await Promise.allSettled(
    binaries.flatMap((b, i) => [run(b, i, false), run(b, i, true)]),
  );
  for (const job of jobs) if (job.status === "rejected") throw job.reason;
  assert.deepEqual(jobs[0].value, jobs[2].value);
  assert.deepEqual(jobs[1].value, jobs[3].value);
  console.log(
    "Both backends pruned the due history, kept the newly referenced prompt, purged deleted-thread content, served concurrent probes, and deferred a recent pass.",
  );
} finally {
  await rm(base, { recursive: true, force: true });
}
