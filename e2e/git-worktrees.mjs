// Compare the paired RPC response and the resulting Git registrations in the same physical paths.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import {
  mkdtemp,
  mkdir,
  readFile,
  readdir,
  realpath,
  chmod,
  rm,
  symlink,
  unlink,
  writeFile,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { withServer, firstFrame } from "./server-fixture.mjs";

const [official, go] = process.argv.slice(2);
const temp = await realpath(await mkdtemp(path.join(os.tmpdir(), "t3-wt-")));
const base = path.join(temp, "case"),
  repo = path.join(base, "repo"),
  outside = path.join(base, "plain");
function git(cwd, ...args) {
  return execFileSync("git", ["-C", cwd, ...args], {
    encoding: "utf8",
    stdio: ["ignore", "pipe", "pipe"],
    env: {
      ...process.env,
      HOME: base,
      GIT_CONFIG_NOSYSTEM: "1",
      GIT_CONFIG_GLOBAL: path.join(base, "unused"),
      GIT_AUTHOR_DATE: "2025-01-01T00:00:00Z",
      GIT_COMMITTER_DATE: "2025-01-01T00:00:00Z",
    },
  }).trimEnd();
}
const stable = (cwd, branch) =>
  path.join(
    base,
    "worktrees",
    path.basename(cwd),
    Buffer.from(branch.replaceAll("/", "-"))
      .subarray(0, 23)
      .toString()
      .replace(/�$/, "") +
      "-" +
      createHash("sha256")
        .update(path.join(repo, ".git") + "\0" + branch)
        .digest("hex")
        .slice(0, 16),
  );
async function exercise(binary, ref) {
  const records = [];
  const check = (label, v) => {
    if (ref) assert.deepEqual([label, v], ref[records.length], label);
    records.push([label, v]);
  };
  try {
    await mkdir(repo, { recursive: true });
    await mkdir(outside);
    git(repo, "init", "-b", "main");
    git(repo, "config", "user.email", "t@local");
    git(repo, "config", "user.name", "Test");
    await mkdir(path.join(repo, "src"));
    await writeFile(path.join(repo, "src/code"), "code");
    await writeFile(path.join(repo, "notes"), "notes");
    git(repo, "add", ".");
    git(repo, "commit", "-m", "base");
    git(repo, "branch", "spare");
    git(repo, "tag", "v1");
    await symlink(repo, path.join(base, "alias"));
    await mkdir(path.join(repo, "sub"));
    await withServer(
      binary,
      base,
      async (db, _, c) => {
        const rpc = (tag, p) => firstFrame(c, tag, p);
        const mutate = async (label, tag, p, expected = "Success") => {
          const r = await rpc(tag, p);
          assert.equal(r._tag, expected, label + " " + JSON.stringify(r));
          check(label, r);
          return r.value;
        };
        const create = (label, p = {}, tag) =>
          mutate(
            label,
            "vcs.createWorktree",
            { cwd: repo, refName: "main", path: null, ...p },
            tag,
          );
        const remove = (label, p, tag) =>
          mutate(label, "vcs.removeWorktree", { cwd: repo, ...p }, tag);
        const regs = (label) =>
          check(label, git(repo, "worktree", "list", "--porcelain", "-z"));
        const refs = (label) =>
          check(
            label,
            git(
              repo,
              "for-each-ref",
              "--format=%(refname) %(objectname) %(upstream)",
            ).split("\n"),
          );
        for (const [i, p] of [
          { path: undefined },
          { path: "/unused" },
          { cwd: 7 },
          { refName: "   " },
          { newRefName: 5 },
          { refName: "--help" },
          { newRefName: "--bad" },
          { cwd: outside },
          { refName: "no-ref" },
          {},
          { newRefName: "main" },
        ].entries())
          await create("invalid " + i, p, "Failure");
        regs("no registrations on failure");
        refs("no branch leaks");
        const branch = "topic/\u4e2d\u6587😀abcdefghijklmnop",
          target = stable(repo, branch);
        await mkdir(target, { recursive: true });
        await writeFile(path.join(target, "mine"), "existing");
        const w = (
          await create("branch and occupied generated path", {
            newRefName: branch,
            baseRefName: "main",
          })
        ).worktree;
        assert.equal(w.path, target + "-2");
        check("new worktree files", [
          await readFile(path.join(w.path, "notes"), "utf8"),
          git(w.path, "symbolic-ref", "HEAD"),
          git(repo, "config", "--get", "branch." + branch + ".t3-merge-base"),
        ]);
        regs("created unlocked");
        await create("repeat creation", { newRefName: branch }, "Failure");
        await writeFile(path.join(w.path, "draft"), "private");
        git(repo, "config", "status.showUntrackedFiles", "no");
        await remove(
          "dirty even with hidden untracked",
          { path: w.path },
          "Failure",
        );
        check(
          "dirty file survives",
          await readFile(path.join(w.path, "draft"), "utf8"),
        );
        git(repo, "worktree", "lock", "--reason", "hold", w.path);
        await remove(
          "force cannot remove locked checkout",
          { path: w.path, force: true },
          "Failure",
        );
        git(repo, "worktree", "unlock", w.path);
        await remove("forced relative path", {
          path: path.relative(repo, w.path),
          force: true,
        });
        regs("removed");
        refs("removal keeps branch");
        check(
          "other occupied path survives",
          await readFile(path.join(target, "mine"), "utf8"),
        );
        await remove("duplicate remove", { path: w.path });
        await remove("main worktree", { path: repo }, "Failure");
        const spa = (
          await create("existing branch through symlink", {
            cwd: path.join(base, "alias"),
            refName: "spare",
          })
        ).worktree;
        const pointer = (await readFile(path.join(spa.path, ".git"), "utf8"))
          .trim()
          .slice(8);
        await unlink(path.join(spa.path, ".git"));
        await symlink(pointer, path.join(spa.path, ".git"));
        await remove("annex gitfile", { path: spa.path });
        regs("annex removed");
        const tag = (
          await create("detached tag", {
            cwd: path.join(repo, "sub"),
            refName: "v1",
          })
        ).worktree;
        check(
          "detached registration",
          git(tag.path, "rev-parse", "--abbrev-ref", "HEAD"),
        );
        await remove("detached removal", { path: tag.path });
        const oldScopes = db
          .prepare("SELECT scopes FROM auth_sessions")
          .get().scopes;
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["filesystem:read"]',
        );
        await create("missing write scope", { newRefName: "z" }, "Failure");
        await remove("remove permission", { path: repo }, "Failure");
        await create("schema before permission", { path: false }, "Failure");
        db.prepare("UPDATE auth_sessions SET scopes=?").run(oldScopes);
        const settings = async (p) => {
          const r = await rpc("server.updateSettings", { patch: p });
          assert.equal(r._tag, "Success", JSON.stringify([p, r]));
        };
        await settings({ worktreesDirectory: "relative" });
        await create(
          "invalid configured root",
          { newRefName: "bad-root" },
          "Failure",
        );
        refs("bad root did not create branch");
        await settings({ worktreesDirectory: "~/custom" });
        const custom = (
          await create("configured root", { newRefName: "custom" })
        ).worktree;
        assert(custom.path.startsWith(path.join(base, "custom") + "/"));
        await settings({ worktreesDirectory: "" });
        git(repo, "remote", "add", "origin", repo);
        git(repo, "update-ref", "refs/remotes/origin/spare", "spare");
        const tracked = (
          await create("track remote", {
            refName: "origin/spare",
            newRefName: "tracked",
            baseRefName: "origin/spare",
          })
        ).worktree;
        check(
          "remote config",
          git(repo, "config", "--get-regexp", "^branch.tracked"),
        );
        await remove("tracked removal", { path: tracked.path });
        await writeFile(
          path.join(repo, "t3.json"),
          '{"worktreeSparsePatternsPath":"./patterns"}',
        );
        await writeFile(path.join(repo, "patterns"), "/src/\n");
        git(repo, "add", "t3.json", "patterns");
        git(repo, "commit", "-m", "sparse");
        await writeFile(path.join(repo, "patterns"), "/notes\n");
        const sparse = (
          await create("patterns read from revision", { newRefName: "sparse" })
        ).worktree;
        check("sparse files", (await readdir(sparse.path)).sort());
        check("sparse mode", git(sparse.path, "sparse-checkout", "list"));
        await remove("sparse remove", { path: sparse.path });
        await writeFile(
          path.join(repo, "t3.json"),
          '{"worktreeSparsePatternsPath":"../missing"}',
        );
        git(repo, "add", "t3.json");
        git(repo, "commit", "-m", "bad-patterns");
        await create(
          "missing sparse file before branch creation",
          { newRefName: "never-created" },
          "Failure",
        );
        refs("failed sparse request clean");
        await writeFile(path.join(repo, "t3.json"), "{}");
        git(repo, "add", "t3.json");
        git(repo, "commit", "-m", "full");
        const parallel = await Promise.all(
          [0, 1].map(() =>
            rpc("vcs.createWorktree", {
              cwd: repo,
              path: null,
              refName: "main",
              newRefName: "shared",
            }),
          ),
        );
        assert.deepEqual(parallel.map((v) => v._tag).sort(), [
          "Failure",
          "Success",
        ]);
        const failed = parallel.find((v) => v._tag === "Failure").cause[0]
          .error;
        assert.equal(failed.exitCode, 128);
        assert(failed.stderrLength > 0);
        check("competing requests", [
          parallel.find((v) => v._tag === "Success").value,
          failed.operation,
          failed.detail,
        ]);
        regs("competing requests owned one worktree");
        const hook = path.join(repo, ".git/hooks/post-checkout");
        await writeFile(hook, "#!/bin/sh\nexit 7\n");
        await chmod(hook, 0o755);
        await create(
          "failed post-checkout hook",
          { newRefName: "hooked" },
          "Failure",
        );
        const hooked = stable(repo, "hooked");
        check("failed hook kept checkout", [
          git(hooked, "branch", "--show-current"),
          await readFile(path.join(hooked, "notes"), "utf8"),
        ]);
        regs("failed hook released lock");
        await unlink(hook);
        await remove("remove checkout after hook failure", { path: hooked });
        const leaf = path.join(base, "leaf"),
          middle = path.join(base, "middle");
        for (const cwd of [leaf, middle]) {
          await mkdir(cwd);
          git(cwd, "init", "-b", "main");
          await writeFile(path.join(cwd, "data"), path.basename(cwd));
          git(cwd, "add", ".");
          git(
            cwd,
            "-c",
            "user.name=Fixture",
            "-c",
            "user.email=test@local",
            "commit",
            "-m",
            "data",
          );
        }
        async function attach(cwd, src, dir) {
          await writeFile(
            path.join(cwd, ".gitmodules"),
            '[submodule "' +
              dir +
              '"]\n  path = ' +
              dir +
              "\n  url = " +
              src +
              "\n",
          );
          git(cwd, "add", ".gitmodules");
          git(
            cwd,
            "update-index",
            "--add",
            "--cacheinfo",
            "160000",
            git(src, "rev-parse", "HEAD"),
            dir,
          );
          git(
            cwd,
            "-c",
            "user.name=Fixture",
            "-c",
            "user.email=test@local",
            "commit",
            "-m",
            "submodule",
          );
        }
        await attach(middle, leaf, "nested");
        await attach(repo, middle, "dep");
        const present = (f) =>
          readFile(f, "utf8").catch((e) => {
            if (e.code === "ENOENT") return null;
            throw e;
          });
        for (const [mode, override, want] of [
          ["none", null, [null, null]],
          ["top-level", null, ["middle", null]],
          ["none", "recursive", ["middle", "leaf"]],
        ]) {
          await writeFile(
            path.join(repo, "t3.json"),
            JSON.stringify({ worktreeSubmodules: mode }),
          );
          git(repo, "add", "t3.json");
          git(repo, "commit", "-m", mode);
          await settings({ worktreeSubmodules: override });
          const { worktree: sub } = await create(
            "submodule create " + mode + override,
            { newRefName: "sub-" + mode + "-" + override },
          );
          const observed = await Promise.all(
            ["dep/data", "dep/nested/data"].map((p) =>
              present(path.join(sub.path, p)),
            ),
          );
          assert.deepEqual(observed, want, "submodule mode " + mode + override);
          check("submodule content " + mode + override, observed);
          await remove("submodule forced removal " + mode + override, {
            path: sub.path,
            force: true,
          });
        }
        await writeFile(path.join(custom.path, "notes"), "persisted");
      },
      {
        GIT_ALLOW_PROTOCOL: "file",
        GIT_CONFIG_NOSYSTEM: "1",
        GIT_CONFIG_GLOBAL: path.join(base, "unused"),
      },
    );
    await withServer(binary, base, async (_db, _, c) => {
      const locate = git(repo, "worktree", "list", "--porcelain")
        .split("\n\n")
        .find((x) => x.includes("branch refs/heads/custom"))
        .split("\n")[0]
        .slice(9);
      check(
        "disk after restart",
        await readFile(path.join(locate, "notes"), "utf8"),
      );
      check(
        "remove after restart",
        await firstFrame(c, "vcs.removeWorktree", {
          cwd: repo,
          path: locate,
          force: true,
        }),
      );
      check(
        "registrations after restart",
        git(repo, "worktree", "list", "--porcelain", "-z"),
      );
    });
    if (ref) assert.equal(records.length, ref.length);
    return records;
  } finally {
    await rm(base, { recursive: true, force: true });
  }
}
try {
  const reference = await exercise(official);
  await exercise(go, reference);
  console.log(reference.length + " matching Git worktree observations");
} finally {
  await rm(temp, { recursive: true, force: true });
}
