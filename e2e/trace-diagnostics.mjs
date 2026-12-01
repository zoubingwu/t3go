// Public Diagnostics RPC on an isolated local trace directory.
import { spawnSync } from "node:child_process";
import assert from "node:assert/strict";
import { mkdir, mkdtemp, realpath, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { withServer, connect, firstFrame } from "./server-fixture.mjs";

const [official, native] = process.argv.slice(2, 4).map((v) => resolve(v));
const dir = await realpath(await mkdtemp(join(tmpdir(), "t3go-diag-")));
const file = join(dir, "trace.ndjson"),
  method = "server.getTraceDiagnostics";
const row = (name, number, extra = {}) =>
  JSON.stringify({
    name,
    spanId: String(number),
    traceId: "id-" + number,
    durationMs: number + 1,
    startTimeUnixNano: String(number * 100000),
    endTimeUnixNano: String(number * 100000 + 999999),
    ...extra,
  });
async function exercise(binary, maxFiles) {
  const base = await mkdtemp(join(dir, "base-"));
  const results = {};
  await withServer(
    binary,
    base,
    async (db, get, session) => {
      const c = await connect(session);
      const take = async (label) => {
        const reply = await c.call(method, {});
        assert.equal(reply._tag, "Success", JSON.stringify(reply));
        assert(Number.isFinite(Date.parse(reply.value.readAt)));
        results[label] = { ...reply.value, readAt: "<read>" };
        return reply.value;
      };
      try {
        await rm(file, { force: true });
        await take("absent");
        await mkdir(file);
        await take("unreadable");
        await writeFile(file + ".1", row("older", 1));
        await take("partial");
        await rm(file, { recursive: true });
        await writeFile(file, "");
        await take("empty or backup");
        await writeFile(
          file + ".2",
          "\ufeff" +
            [
              row("initial", -4, {
                startTimeUnixNano: "-1000000000000000000000",
                endTimeUnixNano: "-999999",
                status: { code: "2", message: "  before  " },
              }),
              row("earlier", 4, {
                endTimeUnixNano: "0x10000000",
                exit: { _tag: "Failure", cause: { type: "error" } },
              }),
            ].join("\r\n"),
        );
        const rows = [
          "",
          "null",
          "{",
          "[]",
          row("invalid", 0, { traceId: " " }),
          row("invalid", 2, { endTimeUnixNano: "1e6" }),
          row("skip", 3, { durationMs: "0.4" }),
          row("loose", 4, {
            startTimeUnixNano: 42,
            status: "unknown",
            exit: [],
            events: [null, 2, {}, { attributes: "x" }],
          }),
          row(" ends ", 5, {
            spanId: "  5 ",
            traceId: "  id-5 ",
            endTimeUnixNano: "1000000000000000000000",
            exit: { _tag: "Interrupted" },
            status: { code: "2" },
          }),
        ];
        for (let i = 0; i < 32; i++)
          rows.push(
            row("rpc" + (i % 13), i, {
              durationMs: i % 3 ? 1000 + i : -4,
              exit: i % 3 === 1 ? { _tag: "Failure", cause: " cause " + (i % 2) + " " } : undefined,
              attributes: { "effect.fiber.interrupted": i % 3 === 0 },
              events: [
                {
                  attributes: { "effect.logLevel": i % 2 ? "Error" : " warning " },
                  name: i % 3 ? "  message " : " ",
                  timeUnixNano: i % 3 ? "-1000000" : "invalid",
                },
              ],
            }),
          );
        await writeFile(file, rows.join("\n"));
        const table = await take("bounded tables");
        assert.equal(table.slowestSpans.length, 10);
        assert.equal(table.topSpansByCount.length, 10);
        assert.equal(table.parseErrorCount, 6);
        await writeFile(
          file,
          '{"unused":"' + "x".repeat(17 << 20) + '"}\n' + row("after long line", 2),
        );
        assert((await take("long record")).slowestSpans.some((v) => v.name === "after long line"));
        const old = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
        try {
          db.prepare("UPDATE auth_sessions SET scopes=?").run(
            JSON.stringify(["orchestration:read"]),
          );
          results.denied = await firstFrame(session, method, {});
        } finally {
          db.prepare("UPDATE auth_sessions SET scopes=?").run(old);
        }
      } finally {
        c.close();
        for (const p of [file, file + ".1", file + ".2"])
          await rm(p, { force: true, recursive: true });
      }
    },
    {
      T3CODE_TRACE_FILE: file,
      T3CODE_TRACE_MAX_FILES: String(maxFiles),
      T3CODE_TRACE_TIMING_ENABLED: "false",
      T3CODE_TRACE_BATCH_WINDOW_MS: "600000",
      T3CODE_TRACE_MIN_LEVEL: "None",
    },
  );
  return results;
}
try {
  let count = 0;
  for (const n of [2, "1e0"]) {
    const want = await exercise(official, n),
      got = await exercise(native, n);
    for (const key in want) {
      assert.deepEqual(got[key], want[key], "maxFiles=" + n + " " + key);
      count++;
    }
  }
  for (const [name, value, expected] of [
    [
      "T3CODE_TRACE_MAX_FILES",
      "0",
      "RotatingFileSinkConfigurationError: maxFiles must be >= 1 (received 0)",
    ],
    [
      "T3CODE_TRACE_MAX_FILES",
      "-2",
      "RotatingFileSinkConfigurationError: maxFiles must be >= 1 (received -2)",
    ],
    [
      "T3CODE_TRACE_MAX_BYTES",
      "-1",
      "RotatingFileSinkConfigurationError: maxBytes must be >= 1 (received -1)",
    ],
    [
      "T3CODE_TRACE_MAX_FILES",
      "1.1",
      'ConfigError: SchemaError(Expected an integer\n  at ["T3CODE_TRACE_MAX_FILES"])',
    ],
  ]) {
    for (const binary of [official, native]) {
      const base = await mkdtemp(join(dir, "invalid-"));
      const proc = spawnSync(
        binary,
        ["serve", "--base-dir", base, "--host", "127.0.0.1", "--port", "37392"],
        {
          env: {
            ...process.env,
            HOME: base,
            T3CODE_HOME: base,
            T3CODE_TELEMETRY_ENABLED: "false",
            DO_NOT_TRACK: "1",
            [name]: value,
          },
          encoding: "utf8",
          timeout: 8000,
        },
      );
      assert.equal(proc.status, 1);
      assert(proc.stdout.includes(expected), proc.stdout + proc.stderr);
    }
    count++;
  }
  console.log(count + " Diagnostics RPC comparisons matched.");
} finally {
  await rm(dir, { recursive: true, force: true });
}
