// Run the same V1 data, failure, retries and restarts through both release servers.
import assert from "node:assert/strict";
import { firstFrame, until, withServer } from "./server-fixture.mjs";
import { once } from "node:events";
import { mkdtemp, mkdir, rm } from "node:fs/promises";
import { createRequire } from "node:module";
import os from "node:os";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";

const [official, ported, source] = process.argv.slice(2).map((p) => path.resolve(p));
const require = createRequire(path.join(source, "apps/server/package.json"));
const dep = (name) => import(require.resolve(name));
const [E, Sqlite, NodeServices, Ref, { runMigrations }] = await Promise.all([
  dep("effect/Effect"),
  import(path.join(source, "packages/shared/src/nodeSqliteClient.ts")),
  dep("@effect/platform-node/NodeServices"),
  dep("effect/References"),
  import(path.join(source, "apps/server/src/persistence/Migrations.ts")),
]);
const date = "2027-01-12T00:00:00.000Z";

async function seed(file, failurePoint) {
  await E.runPromise(
    runMigrations().pipe(
      E.provide(Sqlite.layer({ filename: file })),
      E.provide(NodeServices.layer),
      E.provideService(Ref.MinimumLogLevel, "None"),
    ),
  );
  const db = new DatabaseSync(file);
  try {
    db.exec(`INSERT INTO projection_projects(project_id,title,workspace_root,scripts_json,created_at,updated_at)
       VALUES('p','P','/tmp','[]','2027-01-01','2027-01-10')`);
    const insert =
      db.prepare(`INSERT INTO projection_threads(thread_id,project_id,title,model_selection_json,runtime_mode,interaction_mode,
      branch,created_at,updated_at,archived_at,deleted_at,auto_settle_disabled_at,pinned_at,linked_pull_request_json)
      VALUES(?,'p',?,?,?,?,' branch ','2027-01-01',?,?,?,?,?,?)`);
    const model =
      '{"provider":" custom ","model":" model ","options":{"z":true,"2":" two ","1":false,"junk":0}}';
    const link = JSON.stringify({
      projectId: "p",
      repository: "Owner/Repo",
      number: 42,
      url: "https://github.com/Owner/Repo/pull/42",
    });
    insert.run("a", " \u6709\u7a7a\u683c\u7684\u6807\u9898 ", model, "auto", "plan", date, null, null, date, date, link);
    insert.run("b", "  ", "{", "bad", "bad", date, "invalid", null, date, null, null);
    insert.run("c", "Deleted", null, "auto", "default", date, null, "invalid", date, null, null);
    const msg =
      db.prepare(`INSERT INTO projection_thread_messages(message_id,thread_id,role,text,attachments_json,context_json,is_streaming,created_at,updated_at)
       VALUES(?,'a',?,?,?,?,?,'2027-01-02',?)`);
    const image = {
      type: "image",
      id: "img-1",
      name: " inline ",
      mimeType: "image/png",
      sizeBytes: 20,
      ignored: true,
    };
    const record = {
      version: 1,
      contextId: "loc",
      kind: "future",
      label: "Test",
      payload: { note: "\u8bb0\u5f55" },
    };
    for (let i = 115; i >= 0; i--) {
      const id = String(i).padStart(3, "0");
      const attachments =
        i % 3 === 0 ? [image] : i % 3 === 1 ? [{ ...image, mimeType: "text/html" }] : [];
      const records = i % 4 === 0 ? [record, record] : [record, { kind: "terminal" }, null];
      msg.run(
        "m" + id,
        i === 3 ? "system" : i % 3 === 0 ? "user" : "assistant",
        " \u6d88\u606f " + id + " ",
        JSON.stringify(attachments),
        JSON.stringify({ version: 1, records }),
        i % 9 === 0 ? 1 : 0,
        date,
      );
    }
    if (failurePoint === "position")
      db.exec(`CREATE TRIGGER fixture_failure BEFORE INSERT ON orchestration_v2_turn_item_positions
      WHEN NEW.turn_item_id='migration:v1:turn-item:m055' BEGIN SELECT RAISE(ABORT,'fixture failure'); END`);
    else
      db.exec(`CREATE TRIGGER fixture_failure BEFORE INSERT ON orchestration_events
      WHEN NEW.event_id='migration:v1:message:m055' BEGIN SELECT RAISE(ABORT,'fixture failure'); END`);
  } finally {
    db.close();
  }
}
async function archivedSnapshot(base, cookie) {
  const grant = await fetch(base + "/api/auth/websocket-ticket/rpc", {
    method: "POST",
    headers: { cookie },
  });
  assert.equal(grant.status, 200);
  const { ticket } = await grant.json();
  const ws = new WebSocket(
    base.replace("http:", "ws:") +
      "/ws?orchestrationProtocol=2&wsTicket=" +
      encodeURIComponent(ticket),
  );
  try {
    await once(ws, "open", { signal: AbortSignal.timeout(10000) });
    const frame = once(ws, "message", { signal: AbortSignal.timeout(10000) });
    ws.send(
      JSON.stringify({
        _tag: "Request",
        id: 1,
        tag: "orchestration.getArchivedShellSnapshot",
        payload: {},
        headers: [],
      }),
    );
    const { exit } = JSON.parse((await frame)[0].data);
    assert.equal(exit._tag, "Success");
    return exit.value;
  } finally {
    ws.close();
  }
}
function readState(db) {
  const read = (sql) =>
    db
      .prepare(sql)
      .all()
      .map((row) =>
        Object.fromEntries(
          Object.entries(row).map(([k, v]) => [k, k.endsWith("_json") && v ? JSON.parse(v) : v]),
        ),
      );
  return {
    events:
      read(`SELECT event_id,event_type,stream_id,stream_version,occurred_at,payload_json,metadata_json,command_id,actor_kind
     FROM orchestration_events WHERE event_id LIKE 'migration:v1:%' ORDER BY sequence`),
    threads: read("SELECT * FROM orchestration_v2_projection_threads ORDER BY thread_id"),
    messages: read("SELECT * FROM orchestration_v2_projection_messages ORDER BY message_id"),
    items: read("SELECT * FROM orchestration_v2_projection_turn_items ORDER BY turn_item_id"),
    positions: read("SELECT * FROM orchestration_v2_turn_item_positions ORDER BY ordinal"),
    imports: read(`SELECT thread_id,source_updated_at,shell_imported_at IS NOT NULL AS shell,
      transcript_imported_at IS NOT NULL AS transcript,imported_message_count,last_error FROM orchestration_v2_legacy_imports ORDER BY thread_id`),
  };
}
async function run(binary, failurePoint) {
  const dir = await mkdtemp(path.join(os.tmpdir(), "t3go-v1-import-"));
  try {
    await mkdir(path.join(dir, "userdata"));
    await seed(path.join(dir, "userdata/state.sqlite"), failurePoint);
    const before = await withServer(binary, dir, async (db, open, { base, cookie }) => {
      await until(
        () =>
          db
            .prepare("SELECT last_error FROM orchestration_v2_legacy_imports WHERE thread_id='a'")
            .get()?.last_error,
        "injected failure",
      );
      await until(
        () =>
          db
            .prepare(
              "SELECT transcript_imported_at FROM orchestration_v2_legacy_imports WHERE thread_id='c'",
            )
            .get()?.transcript_imported_at,
        "other threads",
      );
      const partial = readState(db);
      assert.equal(partial.messages.length, 52);
      assert.equal(partial.positions.length, failurePoint === "position" ? 56 : 102);
      assert.equal(partial.imports[0].imported_message_count, 2);
      assert.equal(
        partial.imports[0].last_error,
        "Transcript hydration failed; retry on next open.",
      );
      const list = await (await open("/api/orchestration/shell")).json();
      const shell = { threads: list.threads, archivedThreads: list.archivedThreads };
      assert.deepEqual(
        shell.threads.map((t) => t.id),
        ["a"],
      );
      const archived = await archivedSnapshot(base, cookie);
      assert.deepEqual(
        archived.threads.map((t) => t.id),
        ["b"],
      );
      assert.equal(archived.schemaVersion, 2);
      assert.equal(archived.snapshotSequence, list.snapshotSequence);
      shell.archivedSnapshot = archived.threads;
      const failed = await open("/api/orchestration/threads/a");
      const failure = { status: failed.status, body: await failed.json() };
      assert.equal(failure.status, 500);
      assert.match(failure.body.traceId, /^[0-9a-f]{32}$/);
      delete failure.body.traceId;
      assert.equal((await open("/api/orchestration/threads/a", false)).status, 401);
      const failedFind = await firstFrame({ base, cookie }, "orchestration.searchThread", {
        threadId: "a",
        query: "\u6d88\u606f",
      });
      assert.equal(failedFind._tag, "Failure");
      return { partial, shell, failure, failedFind };
    });
    const file = path.join(dir, "userdata/statev2.sqlite");
    const pending = new DatabaseSync(file);
    try {
      pending.exec(
        "UPDATE orchestration_v2_legacy_imports SET last_error=NULL WHERE thread_id='a'",
      );
    } finally {
      pending.close();
    }
    const result = await withServer(binary, dir, async (db, open, auth) => {
      await until(
        () =>
          db
            .prepare("SELECT last_error FROM orchestration_v2_legacy_imports WHERE thread_id='a'")
            .get().last_error,
        "retry on restart",
      );
      assert.deepEqual(readState(db), before.partial);
      db.exec("DROP TRIGGER fixture_failure");
      const [find, ...bodies] = await Promise.all([
        firstFrame(auth, "orchestration.searchThread", {
          threadId: "a",
          query: "\u6d88\u606f",
          index: 114,
        }),
        ...Array.from({ length: 8 }, async () => {
          const r = await open("/api/orchestration/threads/a");
          assert.equal(r.status, 200);
          return r.json();
        }),
      ]);
      assert.equal(find._tag, "Success");
      assert.equal(find.value.totalMatches, 115);
      // Other threads can interleave their events between import batches.
      assert.equal(
        find.value.snapshotSequence,
        db
          .prepare(
            "SELECT max(sequence) n FROM orchestration_events WHERE aggregate_kind='thread' AND application_event_version=2 AND stream_id='a'",
          )
          .get().n,
      );
      for (const b of bodies) assert.deepEqual(b, bodies[0]);
      const { projection } = bodies[0];
      assert.equal(projection.messages.length, 115);
      assert.equal(projection.turnItems.length, 115);
      const complete = readState(db);
      assert.equal(complete.imports[0].imported_message_count, 115);
      assert.equal(complete.events.filter((e) => e.event_type === "message.updated").length, 115);
      return { ...before, complete, projection, find };
    });
    await withServer(binary, dir, async (db) => {
      assert.deepEqual(readState(db), result.complete);
    });
    // Simulate a projection imported by an early V2 build. Preserve subsequent V2 edits and explicit unlinks.
    const db = new DatabaseSync(path.join(dir, "userdata/statev2.sqlite"));
    try {
      db.exec(`UPDATE orchestration_v2_projection_threads SET payload_json=json_remove(json_set(payload_json,
      '$.title','Edited in V2','$.linkedPullRequest',NULL),'$.pullRequests','$.pinOrderKey','$.pinnedAt') WHERE thread_id='a'`);
    } finally {
      db.close();
    }
    const repair = await withServer(binary, dir, async (db) => {
      const row = db
        .prepare(
          "SELECT payload_json FROM orchestration_events WHERE event_id LIKE '%:metadata-repair:%'",
        )
        .get();
      const payload = JSON.parse(row.payload_json);
      assert.equal(payload.title, "Edited in V2");
      assert.equal(payload.pinnedAt, date);
      assert.deepEqual(payload.pullRequests, []);
      assert.equal(payload.linkedPullRequest, null);
      return payload;
    });
    return { ...result, repair };
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
for (const failurePoint of ["event", "position"]) {
  const reference = await run(official, failurePoint);
  const actual = await run(ported, failurePoint);
  for (const stage of ["partial", "complete"])
    for (const key of Object.keys(reference[stage])) {
      // Project/bootstrap activity can interleave between import batches on separate threads.
      if (key === "events")
        for (const id of ["a", "b", "c"])
          assert.deepEqual(
            actual[stage].events.filter((e) => e.stream_id === id),
            reference[stage].events.filter((e) => e.stream_id === id),
            stage + " events " + id,
          );
      else assert.deepEqual(actual[stage][key], reference[stage][key], stage + " " + key);
    }
  assert.deepEqual(actual.failure, reference.failure);
  assert.deepEqual(actual.failedFind, reference.failedFind);
  assert.deepEqual(actual.shell, reference.shell);
  assert.deepEqual(actual.repair, reference.repair);
  assert.deepEqual(actual.projection, reference.projection);
  const { snapshotSequence: _a, ...actualFind } = actual.find.value;
  const { snapshotSequence: _r, ...referenceFind } = reference.find.value;
  assert.deepEqual(actualFind, referenceFind);
}
console.log(
  "Matched V1 shell import, 115 messages, second-batch failure, eight concurrent opens, restart and early V2 repair.",
);
