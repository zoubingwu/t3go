// Historical comparison for the GitLab-enabled port.
// Exercise the released GitLab checkout RPC against real commits and a local SSH upload-pack.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync } from "node:fs";
import {
  mkdtemp,
  mkdir,
  writeFile,
  readFile,
  realpath,
  rm,
  symlink,
} from "node:fs/promises";
import path from "node:path";
import { createHash } from "node:crypto";
import os from "node:os";
import { firstFrame, withServer, connect, until } from "../server-fixture.mjs";
import { at, thread, runRow } from "../thread-fixture.mjs";

async function exercise(binary) {
  const d = await realpath(await mkdtemp(path.join(os.tmpdir(), "t3-pr-co-")));
  const base = d + "/server",
    cwd = d + "/repo",
    nested = cwd + "/nested",
    log = d + "/calls",
    mrfile = d + "/mr";
  const env = {
    ...process.env,
    HOME: d,
    PATH: d + ":/usr/bin:/bin",
    GIT_CONFIG_GLOBAL: d + "/config",
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_ALLOW_PROTOCOL: "file:ssh",
    GIT_SSH_COMMAND: d + "/ssh",
    GIT_SSH_VARIANT: "ssh",
    FIX: d,
    GH_TOKEN: "",
    GITHUB_TOKEN: "",
    GITLAB_TOKEN: "",
    GITLAB_ACCESS_TOKEN: "",
    OAUTH_TOKEN: "",
    XDG_CONFIG_HOME: d,
    GIT_AUTHOR_DATE: "2024-02-01T00:00:00Z",
    GIT_COMMITTER_DATE: "2024-02-01T00:00:00Z",
  };
  const git = (...args) =>
    execFileSync("git", ["-C", cwd, ...args], {
      env,
      stdio: ["ignore", "pipe", "pipe"],
      encoding: "utf8",
    }).trimEnd();
  const records = [];
  const save = (label, v) =>
    records.push([
      label,
      JSON.parse(JSON.stringify(v).replaceAll(d, "<fixture>")),
    ]);
  try {
    await mkdir(cwd);
    await mkdir(base);
    await mkdir(nested);
    await symlink(cwd, d + "/alias", "dir");
    await writeFile(
      env.GIT_CONFIG_GLOBAL,
      "[init]\n defaultBranch = main\n[user]\n name = Example\n email = example@localhost\n",
    );
    await writeFile(log, "");
    await writeFile(
      d + "/ssh",
      `#!/bin/sh
case "$*" in *git-upload-pack*) exec git upload-pack "$FIX/origin.git";; *) exit 2;; esac
`,
      { mode: 0o755 },
    );
    await writeFile(
      d + "/glab",
      `#!/bin/sh
case "$1:$2" in
mr:view)
 printf 'view|%s\\n' "$6" >> "$FIX/calls"
 if [ "$6" = invisible ]; then echo '404' >&2; exit 1; fi
 cat "$FIX/mr";;
mr:checkout)
 printf 'checkout|%s\\n' "$4" >> "$FIX/calls"
 case "$4" in missing) echo '404' >&2; exit 1;; hold) touch "$FIX/begun"; while [ ! -f "$FIX/release" ]; do sleep 0.05; done;; esac
 if [ "$4" = detached ]; then git checkout -q --detach "$TARGET"; else git checkout -q local-review; fi;;
api:projects/3) printf 'project|3\\n' >> "$FIX/calls"; echo '{"path_with_namespace":"fork/team/repo"}';;
api:*) printf 'api|%s\\n' "$2" >> "$FIX/calls"; cat "$FIX/urls";;
*) exit 1;;
esac
`,
      { mode: 0o755 },
    );
    git("init", "-q");
    await writeFile(cwd + "/note", "base\n");
    git("add", "note");
    git("commit", "-qm", "base");
    const ancestor = git("rev-parse", "HEAD");
    git("checkout", "-qb", "feature");
    await writeFile(cwd + "/note", "review\n");
    git("commit", "-qam", "review");
    const target = git("rev-parse", "HEAD");
    env.TARGET = target;
    git("clone", "-q", "--bare", cwd, d + "/origin.git");
    git("checkout", "-q", "main");
    git("checkout", "-qb", "diverged");
    await writeFile(cwd + "/diverged", "mine\n");
    git("add", "diverged");
    git("commit", "-qm", "independent");
    const diverged = git("rev-parse", "HEAD");
    git("checkout", "-q", "main");
    git("branch", "local-review", ancestor);
    git("remote", "add", "origin", "git@gitlab.invalid:team/repo.git");
    const summary = {
      iid: 7,
      title: "Review",
      web_url: "https://gitlab.invalid/team/repo/-/merge_requests/7",
      source_branch: "feature",
      target_branch: "main",
      state: "opened",
      sha: target,
    };
    const mr = async (p = {}) =>
      writeFile(mrfile, JSON.stringify({ ...summary, ...p }));
    await mr();
    const forkURLs = {
      path_with_namespace: "fork/team/repo",
      web_url: "https://gitlab.invalid/fork/team/repo",
      http_url_to_repo: "https://gitlab.invalid/fork/team/repo.git",
      ssh_url_to_repo: "git@gitlab.invalid:fork/team/repo.git",
    };
    await writeFile(d + "/urls", JSON.stringify(forkURLs));
    const reset = (commit = ancestor) => {
      git("checkout", "-q", "main");
      git("branch", "-f", "local-review", commit);
    };
    const call = async (auth, p = {}) =>
      firstFrame(auth, "git.preparePullRequestThread", {
        cwd,
        reference: "#7",
        mode: "local",
        ...p,
      });
    const scenario = async (auth, label, p = {}, expected = "Success") => {
      const before = (await readFile(log, "utf8")).length;
      const out = await call(auth, p);
      assert.equal(out._tag, expected, label + JSON.stringify(out));
      save(label, out);
      if (label === "clean fast-forward" || label === "fork path resolution") {
        const ref =
          "refs/remotes/" +
          (label === "clean fast-forward" ? "origin" : "fork-1") +
          "/main";
        await until(
          () => git("for-each-ref", "--format=%(refname)", ref) === ref,
          "post-checkout fetch of " + ref,
        );
      }
      save(label + " repository", {
        branch: git("rev-parse", "--abbrev-ref", "HEAD"),
        head: git("rev-parse", "HEAD"),
        refs: git(
          "for-each-ref",
          "--format=%(refname) %(objectname) %(upstream)",
        ),
        status: git("status", "--porcelain"),
        workFile: await readFile(cwd + "/note", "utf8"),
        remote: git("remote", "-v"),
        checkedOutPR: git("config", "--local", "--list")
          .split("\n")
          .filter((line) => line.includes(".t3-pull-request=")),
        fetch: git("config", "--get-all", "remote.origin.fetch"),
        calls: (await readFile(log, "utf8")).slice(before),
      });
      return out.value;
    };
    await withServer(
      binary,
      base,
      async (db, http, auth) => {
        for (const [label, p] of Object.entries({
          invalidMode: { mode: "other" },
          blankRef: { reference: " " },
          missingRepo: { cwd: d },
          wrongThread: { threadId: 9 },
        }))
          await scenario(auth, label, p, "Failure");
        await scenario(auth, "clean fast-forward");
        assert.equal(git("rev-parse", "HEAD"), target);
        await scenario(auth, "already on target", { threadId: "test" });
        await writeFile(cwd + "/untracked", "keep");
        assert.equal(
          (await scenario(auth, "on target with untracked file"))
            .isOnPullRequestHead,
          true,
        );
        assert.equal(await readFile(cwd + "/untracked", "utf8"), "keep");
        await rm(cwd + "/untracked");
        await scenario(auth, "nullable optional thread", { threadId: null });
        reset();
        await writeFile(cwd + "/note", "dirty\n");
        await scenario(auth, "tracked dirty", {}, "Failure");
        git("add", "note");
        await scenario(auth, "staged", {}, "Failure");
        git("restore", "--source=HEAD", "--staged", "--worktree", "note");
        reset();
        await writeFile(cwd + "/untracked", "keep");
        assert.equal(
          (await scenario(auth, "untracked blocks fast-forward"))
            .isOnPullRequestHead,
          false,
        );
        await rm(cwd + "/untracked");
        reset(diverged);
        assert.equal(
          (await scenario(auth, "diverged")).isOnPullRequestHead,
          false,
        );
        reset();
        await mr({ sha: target.slice(0, 9) });
        await scenario(auth, "abbreviated SHA", { cwd: nested });
        reset();
        await mr({ sha: "x" });
        await scenario(auth, "invalid SHA");
        reset();
        await mr({ sha: "cafebabefeed" });
        await scenario(auth, "missing commit");
        reset();
        await mr();
        await scenario(
          auth,
          "lookup failure",
          { reference: "invisible" },
          "Failure",
        );
        await mr({ source_branch: "deleted-at-origin" });
        assert.equal(
          (await scenario(auth, "absent upstream branch")).isOnPullRequestHead,
          true,
        );
        reset();
        await mr();
        await scenario(auth, "detached checkout", { reference: "detached" });
        reset();
        await scenario(
          auth,
          "checkout failure",
          { reference: "missing" },
          "Failure",
        );
        git(
          "config",
          "--replace-all",
          "remote.origin.fetch",
          "+refs/heads/main:refs/remotes/origin/main",
        );
        await scenario(auth, "narrow fetch mapping");
        reset();
        git("remote", "add", "fork", "git@gitlab.invalid:unrelated/repo.git");
        await mr({ source_project_id: 3, target_project_id: 9 });
        await scenario(auth, "fork path resolution");
        assert.equal(
          git("config", "--get", "remote.fork-1.url"),
          forkURLs.ssh_url_to_repo,
        );
        reset();
        await mr({ source_project: { path_with_namespace: "fork/team/repo" } });
        await scenario(auth, "reuse fork");
        reset();
        git("remote", "set-url", "fork-1", "git@gitlab.com:Fork/team/repo.git");
        await writeFile(
          d + "/urls",
          JSON.stringify({
            ...forkURLs,
            ssh_url_to_repo:
              "ssh://git@altssh.gitlab.com:443/fork/team/repo.git",
          }),
        );
        await scenario(auth, "reuse GitLab alternate SSH host");
        assert.equal(
          git(
            "branch",
            "--list",
            "local-review",
            "--format=%(upstream:remotename)",
          ),
          "fork-1",
        );
        reset();
        await writeFile(d + "/urls", "{}");
        await scenario(auth, "fork lookup failure");
        reset();
        await mr();
        await scenario(auth, "after failure");
        reset();
        const ws = await connect(auth);
        try {
          const slow = ws.call("git.preparePullRequestThread", {
            cwd,
            reference: "hold",
            mode: "local",
          });
          await until(() => existsSync(d + "/begun"), "first checkout");
          const second = ws.call("vcs.switchRef", {
            cwd: d + "/alias/nested",
            refName: "main",
          });
          await new Promise((r) => setTimeout(r, 150));
          await writeFile(d + "/release", "");
          const out = await Promise.all([slow, second]);
          assert(out.every((v) => v._tag === "Success"));
          save("concurrent checkout", out);
          save("shared final ref", git("branch", "--show-current"));
          assert.equal(git("branch", "--show-current"), "main");
        } finally {
          ws.close();
        }
        const original = db
          .prepare("SELECT scopes FROM auth_sessions")
          .get().scopes;
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["orchestration:read"]',
        );
        await scenario(auth, "denied", {}, "Failure");
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["source-control:write"]',
        );
        await scenario(auth, "write scope with optional thread", {
          threadId: "a",
        });
        await scenario(
          auth,
          "worktree and thread scope",
          { mode: "worktree", threadId: "a" },
          "Failure",
        );
        db.prepare("UPDATE auth_sessions SET scopes=?").run(original);
        const project = await firstFrame(auth, "projects.mutate", {
          type: "project.create",
          commandId: "add-repo",
          projectId: "p",
          title: "Project",
          workspaceRoot: nested,
        });
        assert.equal(project._tag, "Success", JSON.stringify(project));
        thread(db, "busy");
        runRow(db, "busy", "run", 1, "running", at, null);
        await scenario(auth, "busy checkout", {}, "Failure");
      },
      env,
    );
    await withServer(
      binary,
      base,
      async (db, http, auth) => {
        db.exec(
          "DELETE FROM orchestration_v2_projection_runs WHERE thread_id='busy'",
        );
        await scenario(auth, "reopen checkout");
        await mr();
        const worktreeMode = { mode: "worktree" };
        git("checkout", "-q", "feature");
        await scenario(
          auth,
          "worktree branch occupied by main checkout",
          worktreeMode,
          "Failure",
        );
        git("checkout", "-q", "main");
        const wt = d + "/already-checked-out";
        git("worktree", "add", "-q", wt, "feature");
        const workGit = (...args) => git("-C", wt, ...args);
        const remoteGit = (...args) =>
          git("--git-dir", d + "/origin.git", ...args);
        const hosted = "refs/merge-requests/7/head";
        remoteGit("update-ref", hosted, target);
        const reuse = async (label, onTarget, expectedBranch = "feature") => {
          const result = await scenario(auth, label, worktreeMode);
          assert.equal(result.worktreePath, wt);
          assert.equal(result.branch, expectedBranch);
          assert.equal(result.isOnPullRequestHead, onTarget);
          save(label + " worktree", {
            head: workGit("rev-parse", "HEAD"),
            status: workGit("status", "--porcelain"),
            branch: workGit("branch", "--show-current"),
            contents: await readFile(wt + "/note", "utf8"),
          });
        };
        await reuse("reuse worktree already at review head", true);
        workGit("reset", "--hard", ancestor);
        await writeFile(wt + "/untracked", "mine");
        await reuse("untracked file prevents moving reused checkout", false);
        await rm(wt + "/untracked");
        await reuse("fast-forward reused checkout", true);
        workGit("reset", "--hard", diverged);
        await reuse("preserve unpublished divergent commit", false);
        workGit("reset", "--hard", target);
        remoteGit("update-ref", hosted, ancestor);
        await reuse("rewritten upstream retains recovery ref", true);
        assert.equal(workGit("rev-parse", "refs/t3code/pre-refresh"), target);
        remoteGit("update-ref", "-d", hosted);
        await reuse("fallback to matching tracking branch", true);
        await mr({ source_project_id: 3, target_project_id: 5 });
        await reuse(
          "unrelated worktree on bare fork branch",
          false,
          "t3code/pr-7/feature",
        );
        git("branch", "t3code", "main");
        await reuse(
          "fork branch namespace collision",
          false,
          "t3code-pr-7-feature",
        );
        git("branch", "t3code-pr-7-feature/child", "main");
        await reuse(
          "fork flat branch namespace collision",
          false,
          "t3code-pr-7-feature-2",
        );

        git("worktree", "remove", wt);
        const checkoutNew = async (
          label,
          branch,
          sha,
          onTarget = true,
          extra = {},
        ) => {
          const out = await call(auth, { mode: "worktree", ...extra });
          assert.equal(out._tag, "Success", label + " " + JSON.stringify(out));
          const { worktreePath, ...fields } = out.value;
          const hash = createHash("sha256")
            .update(cwd + "/.git\0" + branch)
            .digest("hex")
            .slice(0, 16);
          assert.equal(
            worktreePath,
            path.join(
              base,
              "worktrees",
              "repo",
              branch.replaceAll("/", "-").slice(0, 23) + "-" + hash,
            ),
          );
          assert.equal(fields.branch, branch);
          assert.equal(fields.isOnPullRequestHead, onTarget);
          assert.equal(git("-C", worktreePath, "rev-parse", "HEAD"), sha);
          save(label, {
            ...fields,
            files: git("-C", worktreePath, "ls-files"),
            upstream: git(
              "for-each-ref",
              "--format=%(upstream)",
              "refs/heads/" + branch,
            ),
          });
          return worktreePath;
        };
        await mr();
        git("branch", "-f", "feature", ancestor);
        remoteGit("update-ref", hosted, target);
        let newPath = await checkoutNew(
          "create from a stale local branch",
          "feature",
          target,
        );
        git("worktree", "remove", newPath);
        git("branch", "-f", "feature", diverged);
        newPath = await checkoutNew(
          "preserve unpublished history in new worktree",
          "feature",
          diverged,
          false,
        );
        git("worktree", "remove", newPath);
        git("branch", "-D", "feature");
        newPath = await checkoutNew(
          "materialize from hosted change request ref",
          "feature",
          target,
        );
        git("worktree", "remove", newPath);
        git("branch", "-D", "feature");
        remoteGit("update-ref", "-d", hosted);
        newPath = await checkoutNew(
          "open same-repo branch fallback",
          "feature",
          target,
        );
        git("worktree", "remove", newPath);
        git("branch", "-D", "feature");
        await mr({ state: "closed" });
        await scenario(
          auth,
          "closed MR with no published head",
          worktreeMode,
          "Failure",
        );
        await mr({
          web_url: "https://gitlab.invalid/other/repo/-/merge_requests/7",
        });
        await scenario(
          auth,
          "foreign project cannot use same-named origin branch",
          worktreeMode,
          "Failure",
        );
        await mr({ source_project_id: 3, target_project_id: 5 });
        await scenario(
          auth,
          "fork clone URL lookup failure",
          worktreeMode,
          "Failure",
        );
        await writeFile(d + "/urls", JSON.stringify(forkURLs));
        newPath = await checkoutNew(
          "materialize fork branch after both namespace collisions",
          "t3code-pr-7-feature-2",
          target,
        );
        git("worktree", "remove", newPath);

        const script = {
          id: "prepare",
          name: "Prepare",
          icon: "play",
          runOnWorktreeCreate: true,
          command: `printf '%s|%s\\n' "$T3CODE_PROJECT_ROOT" "$T3CODE_WORKTREE_PATH" >> "$T3CODE_PROJECT_ROOT/../setups"`,
        };
        const project = await firstFrame(auth, "projects.mutate", {
          type: "project.create",
          commandId: "setup-project",
          projectId: "setup-project",
          title: "Setup",
          workspaceRoot: cwd,
          scripts: [script],
        });
        assert.equal(project._tag, "Success", JSON.stringify(project));
        await mr();
        remoteGit("update-ref", hosted, target);
        const input = { threadId: "setup-thread" };
        newPath = await checkoutNew(
          "new worktree starts selected project setup",
          "feature",
          target,
          true,
          input,
        );
        const setupLines = () =>
          existsSync(d + "/setups")
            ? readFileSync(d + "/setups", "utf8")
                .trim()
                .split("\n")
            : [];
        await until(
          () => setupLines().length === 1,
          "project setup for new checkout " + binary,
        );
        assert.equal(setupLines()[0], cwd + "|" + newPath);
        await checkoutNew(
          "opening worktree again retains its setup shell",
          "feature",
          target,
          true,
          input,
        );
        git("-C", newPath, "reset", "--hard", ancestor);
        await checkoutNew(
          "advancing a reused worktree starts setup again",
          "feature",
          target,
          true,
          input,
        );
        await until(
          () => setupLines().length >= 2,
          "setup after fast-forward " + binary,
        );
        assert.deepEqual(setupLines(), Array(2).fill(cwd + "|" + newPath));
        save(
          "project setup receives both directories and runs exactly twice",
          setupLines().length,
        );
      },
      env,
    );
    return records;
  } finally {
    await rm(d, { recursive: true, force: true });
  }
}
const [release, go] = process.argv.slice(2).map((p) => path.resolve(p));
const expected = await exercise(release),
  actual = await exercise(go);
assert.equal(actual.length, expected.length);
for (let i = 0; i < expected.length; i++)
  assert.deepEqual(actual[i], expected[i], expected[i][0]);
console.log(
  expected.length + " GitLab checkout RPC and repository observations matched",
);
