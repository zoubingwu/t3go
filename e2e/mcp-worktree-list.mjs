// Compare MCP's thread-to-workspace lookup, Git pages and error responses with the release.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdir, mkdtemp, realpath, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { firstFrame, withServer } from "./server-fixture.mjs";
import { thread } from "./thread-fixture.mjs";

const [official, native] = process.argv.slice(2).map((p) => resolve(p));
const root = await realpath(await mkdtemp(join(tmpdir(), "t3-worktree-list-")));
const repo = join(root, "repo"),
  branch = join(root, "checked"),
  detached = join(root, "detached");
const git = (...args) =>
  execFileSync("git", ["-C", repo, ...args], { encoding: "utf8", stdio: "pipe" });
async function exercise(binary, dir) {
  await mkdir(dir);
  return withServer(
    binary,
    dir,
    async (db, _, auth) => {
      const token = await mcpClient(auth, "read-only");
      const seen = {};
      async function list(label, args, fail = false) {
        const r = await outsideCall(auth.base, token, "t3_worktree_list", args);
        assert.equal(r.isError, fail, label + " " + r.content[0].text);
        seen[label] = r.content[0].text;
        if (!fail) assert.deepEqual(r.structuredContent, JSON.parse(seen[label]));
        return r.structuredContent;
      }
      await list("needs target", {}, true);
      await list("unknown thread", { threadId: "gone" }, true);
      thread(db, "a");
      await list("missing project", { threadId: "a" }, true);
      const created = await firstFrame(auth, "projects.mutate", {
        type: "project.create",
        commandId: "create",
        projectId: "p",
        workspaceRoot: repo,
        title: "Refs",
      });
      assert.equal(created._tag, "Success");
      const all = await list("project checkout", { threadId: "a" });
      assert.equal(all.refs.find((ref) => ref.current).name, "main");
      assert.equal(all.refs.find((ref) => ref.name === "feature").worktreePath, branch);
      assert(!all.refs.some((ref) => ref.worktreePath === detached));
      for (const args of [
        { limit: 1 },
        { cursor: 1, limit: 1 },
        { cursor: 999 },
        { refKind: "local" },
        { refKind: "remote" },
        { query: "FEAT", includeMatchingRemoteRefs: true },
        { limit: 0 },
        { refKind: "bogus" },
      ]) {
        await list(
          JSON.stringify(args),
          { threadId: "a", ...args },
          args.limit === 0 || args.refKind === "bogus",
        );
      }
      for (const [label, path] of [
        ["attached", branch],
        ["detached", detached],
        ["cleaned", join(root, "missing")],
        ["plain", dir],
      ]) {
        const id = "thread-" + label;
        thread(db, id);
        db.prepare(
          "UPDATE orchestration_v2_projection_threads SET payload_json=json_set(payload_json,'$.worktreePath',?) WHERE thread_id=?",
        ).run(path, id);
        const page = await list(label, { threadId: id });
        if (label === "attached") assert.equal(page.refs.find((r) => r.current).name, "feature");
        if (label === "cleaned") assert.deepEqual(page, all);
        if (label === "plain") assert.equal(page.isRepo, false);
      }
      return seen;
    },
    { PATH: "/usr/bin:/bin" },
  );
}
try {
  await mkdir(repo);
  git("init", "-q", "-b", "main");
  git(
    "-c",
    "user.email=fixture@example.test",
    "-c",
    "user.name=Fixture",
    "-c",
    "commit.gpgsign=false",
    "commit",
    "-qm",
    "base",
    "--allow-empty",
  );
  git("branch", "other");
  git("worktree", "add", "-qb", "feature", branch);
  git("worktree", "add", "-q", "--detach", detached);
  git("update-ref", "refs/remotes/origin/feature", "HEAD");
  const expected = await exercise(official, join(root, "upstream"));
  const got = await exercise(native, join(root, "native"));
  for (const key of Object.keys(expected)) assert.equal(got[key], expected[key], key);
  console.log(Object.keys(expected).length + " worktree MCP observations matched");
} finally {
  await rm(root, { recursive: true, force: true });
}
