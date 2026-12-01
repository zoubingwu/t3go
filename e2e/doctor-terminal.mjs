// Exercise the real terminal prompt. The CLI and the concurrent SQLite client
// must run on the same OS for their file locks to interact.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtemp, mkdir, rm, stat } from "node:fs/promises";
import { DatabaseSync } from "node:sqlite";
import os from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { until } from "./server-fixture.mjs";

const binaries = process.argv.slice(2).map((p) => path.resolve(p));
assert.equal(binaries.length, 2);
const actions = new Map([
  ["default", ["\r"]],
  ["cancel", ["\x03"]],
  ["choose", ["\x1b[B", "\x1b[B", " ", "\r"]],
  ["inverse", ["j", " ", "\r"]],
  ["select all", [" ", "\r"]],
  ["late record", [" ", "\r"]],
  ["locked", [" ", "\r"]],
]);

async function exercise(binary, action, keys) {
  const root = await mkdtemp(path.join(os.tmpdir(), "doctor-terminal-"));
  const dir = path.join(root, "userdata");
  let proc, holder, timer;
  try {
    await mkdir(dir);
    for (const [file, threads] of [
      ["statev2.sqlite", "orchestration_v2_projection_threads"],
      ["state.sqlite", "projection_threads"],
    ]) {
      const db = new DatabaseSync(path.join(dir, file));
      try {
        db.exec(`PRAGMA auto_vacuum=INCREMENTAL;
        CREATE TABLE projection_projects(project_id TEXT,deleted_at TEXT);
        CREATE TABLE ${threads}(thread_id TEXT,deleted_at TEXT)`);
      } finally {
        db.close();
      }
    }
    const args =
      process.platform === "darwin"
        ? [
            "-c",
            'cat | /usr/bin/script -q /dev/null "$DOCTOR_BINARY" doctor --base-dir "$HOME"',
          ]
        : [
            "-qefc",
            'exec "$DOCTOR_BINARY" doctor --base-dir "$HOME"',
            "/dev/null",
          ];
    proc = spawn(process.platform === "darwin" ? "/bin/sh" : "script", args, {
      cwd: root,
      env: {
        ...process.env,
        HOME: root,
        T3CODE_HOME: root,
        DOCTOR_BINARY: binary,
        SHELL: "/bin/sh",
        TERM: "xterm-256color",
        NO_COLOR: "1",
        DO_NOT_TRACK: "1",
        T3CODE_TELEMETRY_ENABLED: "false",
      },
    });
    const ended = once(proc, "close");
    timer = setTimeout(() => proc.kill("SIGKILL"), 20000);
    let output = "";
    for (const stream of [proc.stdout, proc.stderr])
      stream.on("data", (b) => (output += b.toString()));
    await until(() => {
      assert.equal(proc.exitCode, null, output);
      return output.includes("Inverse Selection");
    }, action);
    const legacy = path.join(dir, "state.sqlite");
    if (action === "late record" || action === "locked") {
      holder = new DatabaseSync(legacy);
      if (action === "locked") holder.exec("BEGIN EXCLUSIVE");
      else {
        holder.exec("INSERT INTO projection_projects VALUES ('arrived',NULL)");
        holder.close();
        holder = undefined;
      }
    }
    for (const key of keys) {
      proc.stdin.write(key);
      await delay(100);
    }
    proc.stdin.end();
    const [code] = await ended;
    const exists = await stat(legacy).then(
      () => true,
      (e) => {
        if (e.code === "ENOENT") return false;
        throw e;
      },
    );
    const message = [
      "Deleted the database from before 0.1.0.",
      "No repairs selected; nothing changed.",
      "DatabaseInUseError: Stop the T3 Code server",
      "LegacyDatabaseHasUnmigratedRecordsError: The current database is missing legacy records. Projects missing: 1. Threads missing: 0.",
    ].find((m) => output.includes(m));
    assert(message, action + " " + output.slice(-900));
    return [code, exists, message];
  } finally {
    clearTimeout(timer);
    if (proc && proc.exitCode === null) proc.kill("SIGKILL");
    holder?.close();
    await rm(root, { recursive: true, force: true });
  }
}
for (const [name, keys] of actions) {
  const results = [];
  for (const binary of binaries)
    results.push(await exercise(binary, name, keys));
  assert.deepEqual(results[0], results[1], name);
  assert.equal(
    results[0][1],
    ["default", "cancel", "late record", "locked"].includes(name),
    name,
  );
}
console.log(
  actions.size +
    " matching terminal selections, cancellation, locked legacy database and late-record recheck",
);
