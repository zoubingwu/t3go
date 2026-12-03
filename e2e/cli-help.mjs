import { supportedHelp } from "./cli-help-fixture.mjs";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

const [official, native] = process.argv.slice(2).map((p) => resolve(p));
const version = readFileSync(new URL("../VERSION", import.meta.url), "utf8").trim();
const home = mkdtempSync(join(tmpdir(), "t3-help-"));
const env = { ...process.env, HOME: home, T3CODE_HOME: home, NO_COLOR: "1", DO_NOT_TRACK: "1", T3CODE_TELEMETRY_ENABLED: "false" };

function run(bin, args) {
  const { status, stdout, stderr, error } = spawnSync(bin, args, { cwd: home, env, encoding: "utf8", timeout: 10000 });
  if (error) throw error;
  return { status, stdout, stderr };
}

function compare(args) {
  const expected = run(official, args);
  const rename = (s) => supportedHelp(s).replace(/(?<![\w.-])t3(?![\w.-])/g, "t3go").replace(/^t3go v0\.1\.13\n$/, `t3go v${version}\n`);
  const stdout = expected.stdout.startsWith("DESCRIPTION\n") || expected.stdout.startsWith("t3 v") ? rename(expected.stdout) : expected.stdout;
  const filtered = (stdout.includes("  t3go <subcommand>") ? stdout.replace(/^  (?:app|browser|connect|feedback|install|uninstall|triage|update) +.*\n/gm, "") : stdout).replace(/^  protect +.*\n/gm, "")
    .replaceAll(" Picks up a version installed by `t3go update` that was not restarted at the time.", "")
    .replace(/^(  update +)Download a newer .*$/m, "$1Download and install a verified t3go release.");
  assert.deepEqual(run(native, args), { status: expected.status, stdout: filtered, stderr: rename(expected.stderr) }, JSON.stringify(args));
  return filtered;
}

try {
  const paths = [[]];
  for (const path of paths) {
    if (["update", "up"].includes(path.join(" "))) {
      const result = run(native, [...path, "--help"]);
      assert.equal(result.status, 0);
      assert.match(result.stdout, path[0] === "up" ? /--lan/ : /SHA-256/);
      assert.doesNotMatch(result.stdout, /--connect|--channel/);
      continue;
    }
    const page = compare([...path, "--help"]);
    const commands = page.match(/^SUBCOMMANDS\n((?:  [^\n]*\n)+)/m)?.[1] ?? "";
    for (const [, child] of commands.matchAll(/^  ([\w-]+)\s/gm)) paths.push([...path, child]);
  }
  assert.equal(paths.length, 59);
  for (const args of [["connect"], ["auth", "connect-device"], ["service", "protect"], ["browser"], ["app"], ["install"], ["uninstall"], ["triage"], ["feedback"]]) {
    assert.notEqual(run(native, [...args, "--help"]).status, 0, args.join(" "));
  }
  const cases = [
    ["help"], ["help", "serve"], ["help", "auth", "pairing"], ["help", "--unknown"], ["help", "--version"],
    ["--log-level", "info", "help"], ["--help", "auth", "session", "list"], ["--help", "project", "add"],
    ["-h", "service", "status"], ["--version", "--help"], ["serve", ".", "-h"], ["serve", "--no-help"],
    ["serve", "--host", "localhost", "--help"], ["help", "--", "--help"], ["help", "--log-level", "--help"],
    ["--log-level", "warn", "policy", "settings"], ["--log-level=bad", "auth", "pairing", "list"],
    ["--log-level=warn", "--log-level", "info", "help"],
  ];
  for (const args of cases) compare(args);
  console.log(`${paths.length} release help pages and ${cases.length} routing and error cases matched`);
} finally {
  rmSync(home, { recursive: true, force: true });
}
