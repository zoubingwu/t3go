import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { mkdtemp, mkdir, realpath, rm, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { withServer } from "./server-fixture.mjs";
import { thread, runRow, at, item } from "./thread-fixture.mjs";

const [reference, candidate] = process.argv.slice(2).map((path) => resolve(path));
const home = await realpath(await mkdtemp(join(tmpdir(), "t3-cli-thread-list-")));
const repo = join(home, "git"),
  checkout = join(home, "checkout");
const run = (binary, args, cwd = repo, action = "list") => {
  const { stdout, stderr, status } = spawnSync(
    binary,
    ["thread", action, "--base-dir", home, ...args],
    {
      cwd,
      encoding: "utf8",
      env: { ...process.env, T3CODE_HOME: home, HOME: home },
    },
  );
  return { stdout, stderr, status };
};
try {
  await mkdir(repo);
  execFileSync("git", ["init", "-q", repo]);
  execFileSync("git", [
    "-C",
    repo,
    "-c",
    "user.name=Tester",
    "-c",
    "user.email=t@localhost",
    "commit",
    "--allow-empty",
    "-qm",
    "base",
  ]);
  execFileSync("git", ["-C", repo, "worktree", "add", "--detach", "-q", checkout]);
  await symlink(repo, join(home, "alias"));
  const missing = run(reference, ["--json"]);
  assert.equal(missing.status, 1);
  assert.deepEqual(run(candidate, ["--json"]), missing);
  const savedRuntime = join(home, "userdata", "server-runtime.json");
  await writeFile(
    savedRuntime,
    JSON.stringify({
      version: 1,
      pid: process.pid,
      port: 1,
      host: "127.0.0.1",
      origin: "http://127.0.0.1:1",
      startedAt: new Date().toISOString(),
    }),
  );
  const unreachable = run(reference, ["--json"]);
  assert.equal(unreachable.status, 1);
  assert.deepEqual(run(candidate, ["--json"]), unreachable);
  await rm(savedRuntime);
  for (const binary of [reference, candidate]) {
    await withServer(binary, home, async (db) => {
      for (const [id, root] of [
        ["p", repo],
        ["nested", join(repo, "nested")],
      ])
        db.prepare(
          "INSERT INTO projection_projects(project_id,title,workspace_root,created_at,updated_at,scripts_json) VALUES (?,?,?,'2025-01-01T00:00:00.000Z','2025-01-01T00:00:00.000Z','[]')",
        ).run(id, id, root);
      for (let i = 0; i < 101; i++) thread(db, "page-" + String(i).padStart(3, "0"));
      db.prepare(
        "UPDATE orchestration_v2_projection_threads SET payload_json=json_set(payload_json,'$.lineage.relationshipToParent','subagent','$.lineage.parentThreadId','page-000') WHERE thread_id='page-100'",
      ).run();
      db.prepare(
        "UPDATE orchestration_v2_projection_threads SET title=?, payload_json=json_set(payload_json,'$.title',?) WHERE thread_id='page-000'",
      ).run("<tabs> & \u7ebf\u7a0b", "<tabs> & \u7ebf\u7a0b");
      try {
        for (const [args, cwd] of [
          [["--project", "p", "--json"], repo],
          [[], repo],
          [[], checkout],
          [["--project", join(home, "alias"), "--json"], home],
          [["--project", join(repo, "nested"), "--json"], home],
          [["--project", join(tmpdir(), "absent")], repo],
          [["--project", repo], home],
        ]) {
          const expected = run(reference, args, cwd);
          if (args.includes(join(tmpdir(), "absent"))) assert.equal(expected.status, 1);
          else {
            assert.equal(expected.status, 0, expected.stderr);
            if (args[1] === "p") assert.equal(JSON.parse(expected.stdout).length, 100);
          }
          const got = run(candidate, args, cwd);
          assert.equal(got.status, expected.status, JSON.stringify([args, got.stderr]));
          assert.equal(got.stderr, expected.stderr);
          assert.ok(
            got.stdout === expected.stdout,
            "stdout mismatch " +
              JSON.stringify([
                args,
                got.stdout.slice(0, 260),
                expected.stdout.slice(0, 260),
                got.stdout.slice(-30),
                expected.stdout.slice(-30),
              ]),
          );
        }
        const id = "page-000";
        runRow(db, id, "show-run", 1, "failed", at, at);
        item(
          db,
          id,
          "first",
          1,
          "assistant_message",
          { messageId: "first", text: "<\u5f00\u59cb> & answer", streaming: false },
          "show-run",
        );
        for (let i = 2; i < 107; i++)
          item(
            db,
            id,
            "notice" + i,
            i,
            "proposed_plan",
            { planId: "p" + i, markdown: "plan", streaming: false },
            "show-run",
          );
        item(
          db,
          id,
          "last",
          107,
          "assistant_message",
          { messageId: "last", text: "\u6d88\u606f😀".repeat(10500), streaming: false },
          "show-run",
        );
        item(
          db,
          id,
          "error",
          108,
          "error",
          { failure: { class: "unknown", message: "\u5de5\u7a0b\u5931\u8d25", code: null, retryable: null } },
          "show-run",
        );
        for (const args of [
          [id, "--json"],
          [id, "--messages", "0"],
          [id, "--messages", "1"],
          ["page-003", "--json"],
          ["missing"],
          [" "],
          [id, "--messages", "-1"],
          [id, "--messages", "a"],
        ]) {
          const expected = run(reference, args, repo, "show");
          const got = run(candidate, args, repo, "show");
          if (args[0] === id && args.includes("--json")) {
            assert.equal(expected.status, 0, expected.stderr);
            const value = JSON.parse(expected.stdout);
            assert.equal(value.messages.length, 2);
            assert.equal(value.messages[1].text, "\u6d88\u606f😀".repeat(10500));
            assert.equal(value.error, "\u5de5\u7a0b\u5931\u8d25");
          }
          assert.equal(got.status, expected.status, got.stderr);
          assert.equal(got.stderr, expected.stderr);
          assert.ok(
            got.stdout.replaceAll("t3go thread show", "t3 thread show") === expected.stdout,
            "show stdout mismatch " +
              JSON.stringify(args) +
              " " +
              got.stdout.slice(-160) +
              " / " +
              expected.stdout.slice(-160),
          );
        }
        const active = db
          .prepare(
            "SELECT count(*) n FROM auth_sessions WHERE client_label='t3 thread cli' AND revoked_at IS NULL",
          )
          .get();
        assert.equal(active.n, 0);
      } finally {
        db.exec("DELETE FROM orchestration_v2_projection_turn_items WHERE run_id='show-run'");
        db.exec("DELETE FROM orchestration_v2_projection_runs WHERE run_id='show-run'");
        db.exec("DELETE FROM orchestration_v2_projection_threads WHERE thread_id LIKE 'page-%'");
        db.exec("DELETE FROM projection_projects WHERE project_id IN ('p','nested')");
      }
    });
  }
  console.log(
    "Thread list and show CLIs matched on both servers, including output, paging, project paths, exits and credential revocation.",
  );
} finally {
  await rm(home, { recursive: true, force: true });
}
