import { supportedHelp } from "./cli-help-fixture.mjs";
// Compare the released doctor with the Go CLI on private copies of the same databases.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import {
  mkdtemp,
  mkdir,
  readFile,
  writeFile,
  copyFile,
  rm,
  stat,
  symlink,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { binaryRelease, withServer } from "./server-fixture.mjs";
const [release, native] = process.argv.slice(2).map((p) => path.resolve(p));
assert(release && native);
const home = await mkdtemp(path.join(os.tmpdir(), "t3-doctor-"));
const current = "statev2.sqlite",
  old = "state.sqlite";
const golden = new Map();
function sql(file, run) {
  const db = new DatabaseSync(file);
  try {
    return run(db);
  } finally {
    db.close();
  }
}
try {
  const original = path.join(home, "seed");
  await mkdir(original);
  await withServer(release, original, async () => {});
  const seed = path.join(original, "userdata", current);
  for (const binary of [release, native]) {
    const { banner } = binaryRelease(binary);
    const base = path.join(home, "data % #"),
      dir = path.join(base, "userdata"),
      file = path.join(dir, current),
      legacy = path.join(dir, old);
    const env = {
      ...process.env,
      HOME: home,
      T3CODE_HOME: base,
      NO_COLOR: "1",
      DO_NOT_TRACK: "1",
      T3CODE_TELEMETRY_ENABLED: "false",
      XDG_CONFIG_HOME: path.join(home, "config"),
    };
    const check = (key, value) => {
      if (binary === release) golden.set(key, value);
      else assert.deepEqual(value, golden.get(key), key);
    };
    const reset = async () => {
      await rm(base, { recursive: true, force: true });
      await mkdir(dir, { recursive: true });
    };
    const run = (key, args, code = 0, overrides = {}) => {
      const p = spawnSync(binary, ["doctor", ...args], {
        env: { ...env, ...overrides },
        cwd: home,
        encoding: "utf8",
        timeout: 20000,
      });
      assert.ifError(p.error);
      assert.equal(p.status, code, key + ": " + p.stdout + " " + p.stderr);
      const normalize = (s) =>
        supportedHelp(s)
          .replaceAll(banner, "<release>")
          .replaceAll("t3 doctor", "t3go doctor")
          .replace(/\[\d+:\d{2}\]/g, "[elapsed]")
          .replace(/Done in \d+:\d{2}:/g, "Done in elapsed:")
          .replace(
            /^\[\d\d:\d\d:\d\d\.\d+\] ERROR \(#\d+\): ([^\n]*)[\s\S]*$/m,
            "ERROR: $1",
          );
      check(key, [p.status, normalize(p.stdout), normalize(p.stderr)]);
      return p.stdout;
    };
    await reset();
    run("missing", [], 1);
    for (const [key, args, status] of [
      ["help", ["--help"], 0],
      ["version", ["--version"], 0],
      ["unknown", ["--other"], 1],
      ["extra positional", ["a", "b"], 1],
      ["help precedence", ["--version", "--help"], 0],
      ["long bool", ["--fix", "no"], 1],
      ["bad bool", ["--fix=wrong"], 1],
      ["empty bool", ["--dry-run="], 1],
      ["negated bool value", ["--no-dry-run", "no"], 1],
      ["conflicting flags", ["--fix", "--no-fix"], 1],
      ["missing log level", ["--log-level"], 1],
      ["missing flag", ["--base-dir"], 1],
      ["duplicate", ["--base-dir", "a", "--base-dir", "b"], 1],
    ])
      run(key, args, status);
    await writeFile(file, "not SQLite");
    run("unreadable", [], 1);
    await reset();
    await copyFile(seed, file);
    run("healthy", []);
    run("healthy fix", ["--fix"]);
    run("explicit path", ["--base-dir", base, "--dry-run"]);
    const simpleLegacy = () =>
      sql(legacy, (d) =>
        d.exec(
          "CREATE TABLE projection_projects(project_id TEXT,deleted_at TEXT);CREATE TABLE projection_threads(thread_id TEXT,deleted_at TEXT)",
        ),
      );
    await writeFile(legacy, "bad");
    run("unknown legacy", ["--fix"]);
    await rm(legacy);
    simpleLegacy();
    run("offer rollback removal", []);
    run("retain legacy on fix", ["--fix"]);
    assert((await stat(legacy)).isFile());
    sql(legacy, (d) =>
      d.exec(
        "INSERT INTO projection_projects VALUES ('missing',NULL),('gone','y'); INSERT INTO projection_threads VALUES ('a',NULL),('b',NULL)",
      ),
    );
    run("missing legacy records", ["--fix"]);
    await reset();
    await copyFile(seed, file);
    const changeMode = () =>
      sql(file, (d) => d.exec("PRAGMA auto_vacuum=NONE;VACUUM"));
    changeMode();
    const originalBytes = await readFile(file);
    run("recommend rewrite", []);
    run("fix dry", ["--fix", "--dry-run"]);
    assert.deepEqual(await readFile(file), originalBytes);
    sql(file, (d) => {
      d.exec("BEGIN IMMEDIATE; SELECT 1 FROM sqlite_master");
      run("locked database", ["--fix"], 1);
      d.exec("ROLLBACK");
    });
    const owner = path.join(dir, "server-owner.sqlite"),
      runtimeFile = path.join(dir, "server-runtime.json");
    const runtime = {
      version: 1,
      pid: process.pid,
      startedAt: new Date().toISOString(),
      origin: "http://127.0.0.1:49999",
      port: 49999,
    };
    for (const manage of [false, true]) {
      await writeFile(
        runtimeFile,
        JSON.stringify({ ...runtime, serviceManaged: manage }),
      );
      sql(owner, (d) => {
        d.exec("BEGIN EXCLUSIVE");
        run("server owns " + manage, ["--fix"], 1);
      });
    }
    await rm(runtimeFile);
    run("rewrite", ["--fix"]);
    check(
      "after rewrite",
      sql(file, (d) => [
        d.prepare("PRAGMA auto_vacuum").get().auto_vacuum,
        d.prepare("PRAGMA integrity_check").get().integrity_check,
        d
          .prepare(
            "SELECT schema_version,last_sequence FROM orchestration_v2_projection_metadata WHERE projection_name='event-log-prune-mark'",
          )
          .get(),
      ]),
    );
    run("repeat", ["--fix"]);
    sql(file, (d) =>
      d.exec(
        "CREATE TABLE doctor_filler(x BLOB);INSERT INTO doctor_filler VALUES (zeroblob(2500000));DELETE FROM doctor_filler;",
      ),
    );
    run("small unused space", ["--fix"]);
    run("optional repair dry", ["--fix", "--dry-run"]);
    await reset();
    await copyFile(seed, file);
    changeMode();
    sql(file, (d) => {
      const when = "2025-01-01T00:00:00.000Z";
      const thread = d.prepare(
        "INSERT INTO orchestration_v2_projection_threads(thread_id,project_id,title,default_provider,runtime_mode,interaction_mode,created_at,updated_at,deleted_at,payload_json) VALUES(?,'p',?,'codex','full-access','default',?,?,?,?)",
      );
      for (const [id, del, extra] of [
        ["visible", null, {}],
        ["erased", when, { guestShare: "old" }],
        ["source", when, {}],
        ["fork", null, { forkedFrom: { type: "run", threadId: "source" } }],
      ]) {
        thread.run(
          id,
          id,
          when,
          when,
          del,
          JSON.stringify({ title: id, ...extra }),
        );
        d.prepare(
          "INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,streaming,created_at,updated_at,payload_json) VALUES(?,?,'user',0,?,?,?)",
        ).run(
          "m" + id,
          id,
          when,
          when,
          JSON.stringify({ text: "doctorsearch " + id }),
        );
      }
      const insertMessage = d.prepare(
        "INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,streaming,created_at,updated_at,payload_json) VALUES(?,'visible','user',0,?,?,?)",
      );
      for (const [id, text] of [
        [
          "placeholder",
          "Ultrathink:\r\u00a0[User attached one or more files without additional text. Respond using the conversation context and the attached files.]",
        ],
        ["apostrophe", "doctor’s note"],
      ]) {
        insertMessage.run(id, when, when, JSON.stringify({ text }));
      }
      const ev = d.prepare(
        "INSERT INTO orchestration_events(event_id,aggregate_kind,stream_id,stream_version,event_type,occurred_at,actor_kind,payload_json,metadata_json,application_event_version) VALUES(?,'thread',?,?,?,?,'server',?,'{}',?)",
      );
      const add = (id, stream, v, kind, payload = {}, app = 2) =>
        Number(
          ev.run(id, stream, v, kind, when, JSON.stringify(payload), app)
            .lastInsertRowid,
        );
      add("retain-create", "visible", 0, "thread.created");
      const anchor = add("retain-anchor", "visible", 1, "subagent.updated", {
        prompt: "saved",
      });
      add("retain-run", "visible", 2, "run.updated", { status: "running" });
      for (let n = 3; n < 130; n++)
        add("obsolete-" + n, "visible", n, "thread.updated");
      const mark = add("earlier-head", "erased", 0, "thread.created", {
        title: "private",
        guestShare: "old",
      });
      add("post-mark-reference", "visible", 130, "subagent.updated", {
        promptSequence: anchor,
      });
      add("tombstone-head", "erased", 1, "turn-item.updated", { text: "gone" });
      add("legacy-imported", "legacy", 0, "thread.updated", {}, 1);
      add("legacy-pending", "pending", 0, "thread.updated", {}, 1);
      d.prepare(
        "INSERT INTO orchestration_v2_legacy_imports(thread_id,source_updated_at,shell_imported_at,transcript_imported_at) VALUES('legacy',?,?,?)",
      ).run(when, when, when);
      for (const [id, kind] of [
        ["legacy", "legacy"],
        ["pending", "legacy"],
        ["legacy", "thread.update"],
      ])
        d.prepare(
          "INSERT INTO orchestration_command_receipts(command_id,aggregate_kind,aggregate_id,accepted_at,result_sequence,status,command_type) VALUES(?,'thread',?,?,0,'accepted',?)",
        ).run("receipt-" + id + kind, id, when, kind);
      for (const [name, n] of [
        ["thread-projections", mark],
        ["event-log-prune-mark", mark],
      ])
        d.prepare(
          "INSERT OR REPLACE INTO orchestration_v2_projection_metadata(projection_name,schema_version,last_sequence,updated_at) VALUES(?,2,?,?)",
        ).run(name, n, when);
      d.exec(
        "INSERT INTO orchestration_v2_message_search(orchestration_v2_message_search) VALUES ('delete-all')",
      );
    });
    const pristine = path.join(home, "before-failed-repair.sqlite");
    await copyFile(file, pristine);
    sql(file, (d) =>
      d.exec(
        "CREATE TRIGGER stop_pruning BEFORE DELETE ON orchestration_events WHEN OLD.event_id='obsolete-77' BEGIN SELECT RAISE(ABORT,'interrupted page'); END",
      ),
    );
    run("partial prune", ["--fix"], 1);
    const persisted = sql(file, (d) => [
      d
        .prepare(
          "SELECT last_sequence FROM orchestration_v2_projection_metadata WHERE projection_name='event-log-pruned-through'",
        )
        .get().last_sequence,
      d
        .prepare(
          "SELECT count(*) n FROM orchestration_events WHERE event_id LIKE 'obsolete-%'",
        )
        .get().n,
    ]);
    assert(persisted[1] > 0 && persisted[1] < 127);
    check("partial prune watermark and committed pages", persisted);
    sql(file, (d) => d.exec("DROP TRIGGER stop_pruning"));
    run("resume partial prune", ["--fix"]);
    const retained = sql(file, (d) =>
      d
        .prepare("SELECT event_id FROM orchestration_events ORDER BY sequence")
        .all(),
    );
    await copyFile(pristine, file);
    run("repair aged history", ["--fix"]);
    const rows = sql(file, (d) => ({
      events: d
        .prepare(
          "SELECT event_id,event_type,payload_json FROM orchestration_events ORDER BY sequence",
        )
        .all(),
      receipts: d
        .prepare(
          "SELECT command_id FROM orchestration_command_receipts ORDER BY command_id",
        )
        .all(),
      threads: d
        .prepare(
          "SELECT thread_id,title,payload_json FROM orchestration_v2_projection_threads ORDER BY thread_id",
        )
        .all(),
      messages: d
        .prepare(
          "SELECT message_id FROM orchestration_v2_projection_messages ORDER BY message_id",
        )
        .all(),
      search: d
        .prepare(
          "SELECT message_id FROM orchestration_v2_projection_messages WHERE rowid IN (SELECT rowid FROM orchestration_v2_message_search WHERE orchestration_v2_message_search MATCH 'doctorsearch') ORDER BY message_id",
        )
        .all(),
      marks: d
        .prepare(
          "SELECT projection_name,last_sequence FROM orchestration_v2_projection_metadata ORDER BY projection_name",
        )
        .all(),
    }));
    assert.deepEqual(
      rows.events.map((e) => ({ event_id: e.event_id })),
      retained.map((e) => ({ event_id: e.event_id })),
    );
    const tokens = sql(file, (d) =>
      ["attached", '"doctor\'s"'].map((term) =>
        d
          .prepare(
            "SELECT message_id FROM orchestration_v2_projection_messages WHERE rowid IN (SELECT rowid FROM orchestration_v2_message_search WHERE orchestration_v2_message_search MATCH ?) ORDER BY message_id",
          )
          .all(term)
          .map((r) => r.message_id),
      ),
    );
    assert.deepEqual(tokens, [[], ["apostrophe"]]);
    check("bootstrap exclusion and apostrophe search", tokens);
    assert(rows.events.some((e) => e.event_id === "retain-anchor"));
    assert(!rows.events.some((e) => e.event_id.startsWith("obsolete-")));
    assert.deepEqual(
      rows.search.map((r) => r.message_id),
      ["mfork", "msource", "mvisible"],
    );
    check(
      "retention anchors, legacy receipts, deleted-thread tombstones, fork source and rebuilt search",
      rows,
    );
    await reset();
    await writeFile(file, "");
    run("empty file inspection", ["--dry-run"]);
    run("incompatible schema", ["--fix"], 1);
    if (process.platform === "linux") {
      const tools = path.join(home, "mock-manager"),
        log = path.join(home, "manager.log");
      const unitPath = path.join(
        env.XDG_CONFIG_HOME,
        "systemd/user/t3code.service",
      );
      await mkdir(tools, { recursive: true });
      await mkdir(path.dirname(unitPath), { recursive: true });
      await writeFile(
        path.join(tools, "systemctl"),
        [
          "#!/bin/sh",
          'echo "$2" >> "$DOCTOR_LOG"',
          'case "$2" in',
          'is-enabled|is-active) exit "$DOCTOR_PROBE";;',
          'stop) exit "$DOCTOR_STOP";;',
          'restart) exit "$DOCTOR_RESTART";;',
          "esac",
          "exit 0",
        ].join("\n"),
        { mode: 0o755 },
      );
      await writeFile(path.join(tools, "busctl"), "#!/bin/sh\nexit 1\n", {
        mode: 0o755,
      });
      for (const [key, probe, stop, start, other, invalid, code] of [
        ["active", 0, 0, 0, false, false, 0],
        ["inactive", 1, 3, 0, false, false, 0],
        ["unrelated", 0, 0, 0, true, false, 0],
        ["stop fails", 0, 4, 0, false, false, 1],
        ["restart fails", 0, 0, 5, false, false, 1],
        ["repair fails first", 0, 0, 5, false, true, 1],
      ]) {
        await reset();
        if (invalid) {
          await writeFile(file, "");
        } else {
          await copyFile(seed, file);
          changeMode();
        }
        await writeFile(
          unitPath,
          "Environment=T3CODE_HOME=" +
            (other ? home : base).replaceAll("%", "%%") +
            "\n",
        );
        await writeFile(log, "");
        run("service " + key, ["--fix"], code, {
          PATH: tools + ":" + env.PATH,
          DOCTOR_LOG: log,
          DOCTOR_PROBE: String(probe),
          DOCTOR_STOP: String(stop),
          DOCTOR_RESTART: String(start),
        });
        const steps = (await readFile(log, "utf8"))
          .trim()
          .split(/\s+/)
          .filter((v) => ["stop", "reset-failed", "restart"].includes(v));
        check("service manager actions " + key, steps);
        if (key === "active")
          assert.deepEqual(steps, ["stop", "reset-failed", "restart"]);
        if (key === "unrelated") assert.deepEqual(steps, []);
        check(
          "service persisted layout " + key,
          sql(file, (d) => d.prepare("PRAGMA auto_vacuum").get().auto_vacuum),
        );
      }
      await rm(unitPath);
    }
    await reset();
    await symlink(seed, file);
    run("linked database read", []);
    await reset();
  }
  console.log(
    golden.size +
      " matching doctor CLI, storage, locking, legacy data and repair observations",
  );
} finally {
  await rm(home, { recursive: true, force: true });
}
