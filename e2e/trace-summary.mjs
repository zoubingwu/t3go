import { supportedHelp } from "./cli-help-fixture.mjs";
// Compare the release binaries on identical local trace files and command-line arguments.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdir, mkdtemp, realpath, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { binaryRelease } from "./server-fixture.mjs";

const binaries = process.argv.slice(2, 4).map((v) => resolve(v));
const dir = await realpath(await mkdtemp(join(tmpdir(), "t3go-trace-")));
const file = join(dir, "local.trace");
const sample = (name, durationMs, endTimeUnixNano, extra = {}) =>
  JSON.stringify({ name, durationMs, endTimeUnixNano, ...extra });
const start = 1700000000000000000n;
const span = (name, ms, n, extra) => sample(name, ms, String(start + BigInt(n)), extra);
const banners = binaries.map((v) => binaryRelease(v).banner);
let checked = 0;
function compare(label, args = [], extra = {}, domainError = false) {
  const outputs = binaries.map((binary, i) => {
    const env = {
      ...process.env,
      HOME: dir,
      T3CODE_HOME: dir,
      T3CODE_TRACE_FILE: file,
      T3CODE_TRACE_MAX_FILES: "10",
      NO_COLOR: "1",
      ...extra,
    };
    const p = spawnSync(binary, ["trace", ...args], {
      encoding: "utf8",
      env,
      cwd: dir,
      maxBuffer: 8 << 20,
      timeout: 45000,
    });
    assert.ifError(p.error);
    assert.equal(p.signal, null);
    const normalize = (s) =>
      supportedHelp(s).replaceAll(banners[i], "<version>").replaceAll("t3go trace", "t3 trace");
    let stdout = normalize(p.stdout);
    if (domainError)
      stdout = stdout
        .split("\n    at ")[0]
        .trimEnd()
        .replace(/^\[[\d:.]+\]/, "[time]");
    return { code: p.status, stdout, stderr: normalize(p.stderr) };
  });
  assert.deepEqual(outputs[1], outputs[0], label);
  checked++;
  return outputs[0];
}
try {
  for (const args of [
    [],
    ["--help"],
    ["summary", "--help"],
    ["summary", "-v"],
    ["absent"],
    ["summary", "x"],
    ["summary", "--bad"],
    ["summary", "--limit"],
    ["summary", "--limit", "0"],
    ["summary", "--limit", "-1"],
    ["summary", "--limit=1.2"],
    ["summary", "--limit=0xff"],
    ["summary", "--limit="],
    ["summary", "--limit=1e19"],
    ["summary", "--limit=2", "--limit=2"],
    ["summary", "--since="],
    ["summary", "--since=bad"],
    ["summary", "--since", "1h30m"],
  ])
    compare(args.join(" "), args);
  for (const value of ["0", "+2", "1e3", "4.0", "002"])
    compare("limit " + value, ["summary", "--limit=" + value]);
  for (const base of ["", ".", "~/local", " relative/sub "])
    compare("base " + base, ["summary", "--base-dir=" + base], { T3CODE_TRACE_FILE: "" });
  compare("custom path", ["summary"], { T3CODE_TRACE_FILE: " relative " });
  compare("no files", ["summary"]);
  for (const v of ["bad", "1.5"])
    compare("invalid rotation " + v, ["summary"], { T3CODE_TRACE_MAX_FILES: v }, true);
  await mkdir(join(dir, "folder"));
  compare("unreadable trace", ["summary"], { T3CODE_TRACE_FILE: join(dir, "folder") }, true);
  const lines = [
    "",
    "   ",
    "{",
    "null",
    "[]",
    sample("wrong", null, "0"),
    JSON.stringify({ Name: "wrong", durationMs: 1, endTimeUnixNano: "1" }),
    ...[
      { exit: {} },
      { exit: null },
      { status: [] },
      { status: { code: 2 } },
      { status: { message: null } },
      { attributes: [] },
      { attributes: null },
    ].map((v) => span("invalid", 1, 0, v)),
    ...[
      { status: { code: "2", message: "Interrupted" } },
      { exit: { _tag: "Failure", cause: {} } },
      { attributes: { "effect.fiber.interrupted": true } },
      { exit: { _tag: "Interrupted" } },
    ].map((v, i) => span("worker", i === 3 ? 999.6 : 1.5, 60000000000 * i, v)),
  ];
  await writeFile(file + ".2", "\ufeff" + span("rotated", 7, 0) + "\r\n" + lines.join("\r\n"));
  await writeFile(file + ".1", span("e\u0301", 1, 0));
  await writeFile(
    file,
    ["é", "Zebra", "zebra", "😀", "\u4e2d", "alpha", "_a", "!z", ""]
      .map((n, i) => span(n, i - 0.5, 0))
      .join("\n"),
  );
  for (const args of [[], ["--limit=1"], ["--limit=2"]])
    compare("rotated table " + args, ["summary", ...args]);
  for (const v of ["0", "-2", "1", "2", "1e0"])
    compare("rotation " + v, ["summary"], { T3CODE_TRACE_MAX_FILES: v });
  await rm(file + ".1");
  await rm(file + ".2");
  const times = [
    "1795478399998999950",
    "1795478399999999999",
    "1795478400001e6",
    "-999999",
    "1.5e6",
    "0x100000",
    "0b101",
    "8.64e21",
    "-8640000000000000000000",
    "1e22",
    "-1e22",
    "",
    " ",
    "+.5",
    "1.",
    " 1 ",
    "NaN",
    "0x1p2",
    "4_000",
    "1e-999",
  ];
  for (const [label, values] of [
    ["submillis", times.slice(0, 2)],
    ["dates", times],
    ["negative", ["-1999999", "-999999"]],
  ]) {
    await writeFile(
      file,
      values.map((v, i) => sample("span", i === 0 ? -1.5 : 999.6, v)).join("\n"),
    );
    compare(label, ["summary"]);
  }
  await writeFile(file, [span("first", 1, 0), span("second", 1, 15000000000)].join("\n"));
  compare("quarter minute", ["summary"]);
  const now = BigInt(Date.now()) * 1000000n;
  await writeFile(
    file,
    [
      sample("old", 1, String(now - 86400000000000n)),
      sample("recent", 2, String(now - 15000000000n)),
      sample("future", 3, String(now + 8640000000000000n)),
    ].join("\n"),
  );
  for (const window of [
    "0ms",
    "30s",
    " 30 minutes ",
    "1D",
    "3w",
    "0.5 micros",
    "0.75 nanos",
    "-1 day",
    "Infinity",
    "-Infinity",
    "1234567890123456789 nanos",
    "1ns",
  ])
    compare("window " + window, ["summary", "--since=" + window]);
  await writeFile(
    file,
    '{"discard":"' + "x".repeat(17 << 20) + '"}\n' + span("after long record", 5, 0),
  );
  compare("span after long line", ["summary"]);
  if (process.argv.includes("--audit-collation")) {
    await writeFile(file, ["alpha", "🙂"].map((name) => span(name, 1, 0)).join("\n"));
    compare("modern Unicode collation", ["summary"]);
  }
  console.log(checked + " trace CLI comparisons matched.");
} finally {
  await rm(dir, { recursive: true, force: true });
}
