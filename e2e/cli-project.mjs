// Compare project CLI output with the changes visible to either server on the next invocation.
import assert from "node:assert/strict";
import { execFile, spawnSync } from "node:child_process";
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  realpathSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { once } from "node:events";
import net from "node:net";
import http from "node:http";
import { promisify } from "node:util";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { DatabaseSync } from "node:sqlite";
import { withServer } from "./server-fixture.mjs";
import { thread } from "./thread-fixture.mjs";

const [official, native] = process.argv.slice(2).map((p) => resolve(p));
const base = realpathSync(mkdtempSync(join(tmpdir(), "t3-project-cli-")));
let serial = 0;
async function exercise(cli, server, reference) {
  const home = join(base, String(++serial));
  const work = join(home, "workspace"),
    repo = join(work, "nested");
  const emoji = "a".repeat(127) + "🐈";
  const observations = [];
  const listener = net.createServer().listen(0, "127.0.0.1");
  await once(listener, "listening");
  const port = listener.address().port;
  await new Promise((done) => listener.close(done));
  const unavailable = "http://127.0.0.1:" + port;
  function check(label, value) {
    if (reference)
      assert.deepEqual([label, value], reference[observations.length], label);
    observations.push([label, value]);
  }
  mkdirSync(join(repo, ".git"), { recursive: true });
  for (const path of ["other", emoji, "fresh"]) mkdirSync(join(home, path));
  writeFileSync(join(home, "file"), "fixture");
  function run(args, status = 0, prefix = ["project"]) {
    const r = spawnSync(cli, [...prefix, ...args], {
      cwd: home,
      encoding: "utf8",
      timeout: 15000,
      env: {
        ...process.env,
        HOME: home,
        T3CODE_HOME: home,
        NO_COLOR: "1",
        T3CODE_TELEMETRY_ENABLED: "false",
        DO_NOT_TRACK: "1",
      },
    });
    if (r.error) throw r.error;
    assert.equal(r.status, status, args + "\n" + r.stdout + r.stderr);
    const clean = (s) =>
      s
        .replace(/\n    at [\s\S]*/, "\n")
        .replaceAll(home, "<home>")
        .replaceAll("t3go project", "t3 project")
        .replace(/[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}/g, "<uuid>")
        .replace(/trace [a-f0-9]{32}/g, "trace <id>")
        .replace(/\[[\d:.]+\]/g, "[time]")
        .replaceAll(unavailable, "<unreachable>");
    check(clean(JSON.stringify(args)), [
      r.status,
      clean(r.stdout),
      clean(r.stderr),
    ]);
  }
  function visit(db) {
    const row = () =>
      db
        .prepare(
          "SELECT project_id,title,workspace_root,archived_at,deleted_at,tracked_folders_json FROM projection_projects WHERE workspace_root=? ORDER BY created_at DESC LIMIT 1",
        )
        .get(work);
    function state(label) {
      const p = row();
      check(label, [
        p.title,
        p.archived_at !== null,
        p.deleted_at !== null,
        JSON.parse(p.tracked_folders_json).map((f) => [
          f.path.replace(home, "<home>"),
          f.name,
          f.discovered === true,
        ]),
        db
          .prepare(
            "SELECT event_type FROM orchestration_events WHERE stream_id=? ORDER BY sequence",
          )
          .all(p.project_id)
          .map((e) => e.event_type),
      ]);
    }
    const id = row().project_id;
    state("created");
    run(["--base-dir", home, "project", "remove", id], 1, []);
    assert.equal(row().deleted_at, null);
    const record = join(home, "userdata/server-runtime.json");
    const saved = server ? readFileSync(record) : null;
    writeFileSync(
      record,
      JSON.stringify({
        version: 1,
        pid: process.pid,
        ownerId: "fixture",
        port,
        origin: unavailable,
        startedAt: new Date().toISOString(),
      }),
    );
    try {
      run(["rename", id, "unexpected"], server ? 1 : 0);
      if (server) assert.equal(row().title, "named");
      else {
        assert.equal(existsSync(record), false);
        run(["rename", id, "named"]);
      }
    } finally {
      if (saved) writeFileSync(record, saved);
    }
    run(["add", "workspace", "--title", "  "], 1);
    run(["rename", "named", "other"], 1);
    run(["rename", id, " named "]);
    state("no-op rename");
    run(["rename", "workspace/", " renamed "]);
    run(["remove", " "], 1);
    run(["add", "file"], 1);
    run(["add", "missing"], 1);
    run(["add", "fresh", "--track", "missing"], 1);
    run(["add", "fresh", "--title", "   "], 1);
    run(
      [
        "add",
        "fresh",
        ...Array.from({ length: 129 }, (_, i) => [
          "--track",
          "folder-" + i,
        ]).flat(),
      ],
      1,
    );
    db.prepare(
      "UPDATE projection_projects SET archived_at=created_at WHERE project_id=?",
    ).run(id);
    run([
      "add",
      "workspace",
      "--track",
      "other",
      "--track",
      emoji,
      "--title",
      " restored ",
    ]);
    assert.equal(row().project_id, id);
    state("restored");
    thread(db, "child");
    db.prepare(
      "UPDATE orchestration_v2_projection_threads SET project_id=?,payload_json=json_set(payload_json,'$.projectId',?) WHERE thread_id='child'",
    ).run(id, id);
    run(["remove", id], 1);
    assert.equal(row().deleted_at, null);
    run(["remove", "--force", id]);
    assert.ok(
      db
        .prepare(
          "SELECT deleted_at FROM orchestration_v2_projection_threads WHERE thread_id='child'",
        )
        .get().deleted_at,
    );
    state("forced removal");
    run(["remove", id], 1);
    run(["add", "fresh"]);
    rmSync(join(home, "fresh"), { recursive: true });
    run(["remove", "./fresh/"]);
    const active = db
      .prepare(
        "SELECT count(*) n FROM auth_sessions WHERE subject='cli' AND revoked_at IS NULL",
      )
      .get().n;
    assert.equal(active, 0);
    check(
      "temporary session metadata",
      db
        .prepare(
          "SELECT DISTINCT subject,method,client_label,client_device_type,scopes FROM auth_sessions WHERE subject='cli'",
        )
        .all()
        .map((row) => ({ ...row, scopes: JSON.parse(row.scopes).sort() })),
    );
  }
  const add = () =>
    run([
      "add",
      "workspace",
      "--title",
      "named",
      "--track",
      "other",
      "--track",
      "./other",
      "--track",
      repo,
    ]);
  if (server) {
    await withServer(server, home, (db) => {
      add();
      visit(db);
    });
  } else {
    add();
    const db = new DatabaseSync(join(home, "userdata/statev2.sqlite"));
    try {
      visit(db);
    } finally {
      db.close();
    }
  }
  if (reference) assert.equal(observations.length, reference.length);
  return observations;
}

async function replyErrors(cli) {
  const home = join(base, "reply-" + ++serial);
  mkdirSync(home);
  const options = {
    cwd: home,
    timeout: 15000,
    env: {
      ...process.env,
      HOME: home,
      T3CODE_HOME: home,
      DO_NOT_TRACK: "1",
      T3CODE_TELEMETRY_ENABLED: "false",
      NO_COLOR: "1",
    },
  };
  const run = promisify(execFile);
  await run(cli, ["project", "add", "."], options);
  let routes, reply;
  const mock = http
    .createServer((req, res) => {
      routes.push(req.method + " " + req.url);
      const [status, data] = reply(req.method);
      res.writeHead(status, { "content-type": "application/json" });
      res.end(typeof data === "string" ? data : JSON.stringify(data));
    })
    .listen(0, "127.0.0.1");
  await once(mock, "listening");
  const port = mock.address().port,
    updatedAt = "2026-10-01T10:00:00.000Z";
  const empty = { projects: [], updatedAt };
  const denied = {
    _tag: "EnvironmentRequestInvalidError",
    code: "invalid_request",
    reason: "invalid_command",
    traceId: "fixture-trace",
  };
  writeFileSync(
    join(home, "userdata/server-runtime.json"),
    JSON.stringify({
      version: 1,
      pid: process.pid,
      ownerId: "fixture",
      port,
      origin: "http://127.0.0.1:" + port,
      startedAt: updatedAt,
    }),
  );
  try {
    const records = [];
    for (const [stage, status, data] of [
      ["GET", 200, "{"],
      ["GET", 200, {}],
      ["GET", 200, { projects: [] }],
      ["GET", 200, []],
      ["GET", 200, { projects: [{ id: "incomplete" }], updatedAt }],
      ["GET", 400, denied],
      ["GET", 404, { code: "invented", traceId: "fixture-trace" }],
      [
        "GET",
        403,
        {
          _tag: "EnvironmentScopeRequiredError",
          code: "insufficient_scope",
          requiredScope: "orchestration:read",
          traceId: "fixture-trace",
        },
      ],
      ["POST", 400, denied],
      ["POST", 400, { ...denied, reason: "unknown" }],
      ["POST", 200, {}],
      ["POST", 200, "{}{}"],
    ]) {
      routes = [];
      reply = (method) => (method === stage ? [status, data] : [200, empty]);
      let failure;
      try {
        await run(cli, ["project", "add", "."], options);
      } catch (err) {
        failure = err;
      }
      assert.equal(failure?.code, 1, JSON.stringify([stage, status, data]));
      records.push([
        failure.stdout
          .replace(/\n    at [\s\S]*/, "\n")
          .replace(/\[[\d:.]+\]/g, "[time]"),
        failure.stderr,
        [...routes],
      ]);
      assert.equal(routes.length, stage === "GET" ? 1 : 2);
    }
    return records;
  } finally {
    await new Promise((done) => mock.close(done));
  }
}

try {
  const offline = await exercise(official, null);
  await exercise(native, null, offline);
  const online = await exercise(official, official);
  await exercise(native, official, online);
  await exercise(official, native, online);
  await exercise(native, native, online);
  const replies = await replyErrors(official);
  assert.deepEqual(await replyErrors(native), replies);
  console.log(
    `${offline.length} offline, ${online.length} online and ${replies.length} response error observations matched across both releases`,
  );
} finally {
  rmSync(base, { recursive: true, force: true });
}
