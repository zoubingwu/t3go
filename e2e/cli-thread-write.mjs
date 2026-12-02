// Compare CLI output, exit codes and messages received by a real server and a local provider.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtemp, mkdir, realpath, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { firstFrame, withServer } from "./server-fixture.mjs";
import { threadLaunchCases } from "./mcp-thread-launch-cases.mjs";

const [official, go] = process.argv.slice(2, 4).map((v) => resolve(v));
const root = await realpath(await mkdtemp(join(tmpdir(), "t3-thread-write-")));
const repo = join(root, "repo"),
  fake = join(root, "tools");
await mkdir(repo);
await mkdir(fake);
const env = {
  PATH: fake + ":/usr/bin:/bin",
  NO_COLOR: "1",
  T3GO_FIXTURE_REPORT: "report",
  T3GO_FIXTURE_LOG: join(root, "frames"),
  T3GO_FIXTURE_PARAMS: "1",
};
await writeFile(
  join(fake, "codex"),
  "#!" +
    process.execPath +
    "\n" +
    (await readFile(new URL("./fixtures/codex-attachments.mjs", import.meta.url), "utf8")),
  { mode: 0o755 },
);
await writeFile(join(root, "schema"), '{"type":"object","properties":{"ok":{"type":"boolean"}}}');
function cli(binary, base, args, input = "") {
  const p = spawnSync(binary, ["thread", ...args, "--base-dir", base, "--log-level", "error"], {
    input,
    encoding: "utf8",
    cwd: repo,
    env: { ...process.env, ...env, T3CODE_HOME: base, HOME: base, DO_NOT_TRACK: "1" },
    timeout: 60000,
  });
  if (p.error) throw p.error;
  return {
    out: p.stdout.replaceAll("t3go thread", "t3 thread"),
    err: p.stderr.replaceAll("t3go thread", "t3 thread"),
    code: p.status,
  };
}
try {
  const seen = [];
  const base = join(root, "offline");
  await mkdir(base);
  for (const [args, input] of [
    [["start", "p", "  "]],
    [["send", "  ", "x"]],
    [["send", "t", "-"], " \n"],
    [["start", "p", "x", "--provider", "codex"]],
    [["start", "p", "x", "--option", "x=1"]],
    [["start", "p", "x", "--provider", "codex", "--model", "m", "--option", "broken"]],
    [
      [
        "start",
        "p",
        "x",
        "--provider",
        "codex",
        "--model",
        "m",
        "--option",
        "x=1",
        "--option",
        "x = true",
      ],
    ],
    [["start", "p", "x", "--branch", "b"]],
    [["start", "p", "x", "--title", "   "]],
    [["send", "t", "x", "--output-schema", join(root, "missing")]],
    [["send", "t"]],
    [["start", "p"]],
    [["send", "t", "x", "--wait=invalid"]],
    [["send", "t", "x", "--json"]],
    [["start", "p", "x", "--json"]],
  ]) {
    const ref = cli(official, base, args, input);
    assert.equal(ref.code, 1);
    assert.deepEqual(cli(go, base, args, input), ref, JSON.stringify(args));
    seen.push(args);
  }
  const servers = process.argv.includes("--official-only") ? [official] : [official, go];
  let referenceRows, referenceLaunch;
  for (const [i, binary] of servers.entries()) {
    const dir = join(root, "server-" + i);
    await mkdir(dir);
    await withServer(
      binary,
      dir,
      async (db, _, auth) => {
        assert.equal(
          (
            await firstFrame(auth, "projects.mutate", {
              type: "project.create",
              commandId: "project",
              projectId: "p",
              workspaceRoot: repo,
              title: "Work",
            })
          )._tag,
          "Success",
        );
        function sample(client) {
          const rows = [];
          const run = (args, input) => {
            const r = cli(client, dir, args, input);
            return r;
          };
          rows.push(run(["start", "unknown", "x", "--json"]));
          rows.push(run(["send", "absent", "x", "--wait", "--json"]));
          const launched = run(
            ["start", "p", "-", "--provider", "codex", "--model", "fixture", "--json"],
            "  Title from stdin  \nLine 2 report",
          );
          assert.equal(launched.code, 0, JSON.stringify(launched));
          const id = JSON.parse(launched.out).threadId;
          const payload = JSON.parse(
            db
              .prepare(
                "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?",
              )
              .get(id).payload_json,
          );
          rows.push([payload.title, Object.keys(JSON.parse(launched.out))]);
          for (const args of [
            ["send", id, "followup report", "--wait", "--json"],
            ["send", id, "text report", "--wait"],
            [
              "start",
              "p",
              "more report",
              "--title",
              " z ",
              "--provider",
              "codex",
              "--model",
              "fixture",
              "--wait",
              "--json",
            ],
            [
              "start",
              ".",
              "explicit report",
              "--provider",
              "codex",
              "--model",
              "not-in-catalogue",
              "--json",
            ],
          ]) {
            const result = run(args);
            if (args[0] === "send" || args.includes("--wait"))
              assert.equal(result.code, 0, JSON.stringify(result));
            if (result.code === 0 && args.includes("--json")) {
              const v = JSON.parse(result.out);
              for (const k of ["threadId", "runId"]) if (v[k]) v[k] = "<id>";
              result.out = JSON.stringify(v);
            }
            rows.push(result);
          }
          return rows;
        }
        const expected = sample(official);
        if (i === 0) {
          referenceRows = expected;
        } else {
          assert.deepEqual(expected, referenceRows, "Go vs official server");
        }
        assert.deepEqual(sample(go), expected);
        const launch = await threadLaunchCases(db, auth, repo);
        if (i === 0) referenceLaunch = launch;
        else
          for (const key of Object.keys(referenceLaunch))
            assert.deepEqual(launch[key], referenceLaunch[key], key);
        seen.push(...Object.keys(launch));
        seen.push(...expected);
      },
      env,
    );
  }
  console.log(seen.length + " CLI and MCP thread launch observations passed");
} finally {
  await rm(root, { force: true, recursive: true });
}
