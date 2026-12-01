// Exercise the GitHub API and Git transport separately without leaving the temporary directory.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import {
  mkdtemp,
  mkdir,
  readFile,
  realpath,
  rm,
  writeFile,
} from "node:fs/promises";
import http from "node:http";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

async function exercise(binary) {
  const d = await realpath(await mkdtemp("/tmp/t3-gh-co-"));
  const cwd = d + "/repo",
    base = d + "/server";
  const env = {
    ...process.env,
    HOME: d,
    FIX: d,
    PATH: d + ":/usr/bin:/bin",
    GH_TOKEN: "checkout-fixture",
    GITHUB_TOKEN: "",
    GH_HOST: "",
    GH_REPO: "",
    GH_CONFIG_DIR: d,
    XDG_CONFIG_HOME: d,
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_CONFIG_GLOBAL: d + "/gitconfig",
    GIT_ALLOW_PROTOCOL: "ssh:file",
    GIT_SSH_COMMAND: d + "/ssh",
    GIT_SSH_VARIANT: "ssh",
    GIT_AUTHOR_DATE: "2024-02-03T00:00:00Z",
    GIT_COMMITTER_DATE: "2024-02-03T00:00:00Z",
  };
  const git = (...args) =>
    execFileSync("git", ["-C", cwd, ...args], {
      env,
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
    }).trimEnd();
  const observed = [],
    requests = [],
    statusRequests = [];
  let pr,
    repositoryStatus = 200,
    repositoryOverride,
    secondRead,
    blockedRead,
    reads;
  const api = http.createServer(async (req, res) => {
    const send = (v) => {
      res.setHeader("Content-Type", "application/json");
      res.end(JSON.stringify(v));
    };
    let text = "";
    for await (const buf of req) text += buf;
    const body = text ? JSON.parse(text) : null;
    // Status refreshes run independently and can overlap the next command. They list
    // all matching PRs; checkout's branch queries ask for one open PR in this fixture.
    if (
      !req.url.includes("state=all") &&
      !(
        body?.operationName === "PullRequestsByHead" &&
        body.variables._0_first > 1
      )
    ) {
      requests.push([req.url, body?.operationName, body?.variables]);
    } else {
      statusRequests.push([req.url, body?.operationName, body?.variables]);
    }
    if (body?.operationName === "PullRequestByNumber") {
      if (
        blockedRead &&
        body.variables.number === 10 &&
        ++blockedRead.count === 2
      ) {
        await blockedRead.release.promise;
      }
      send({
        data: {
          repository: {
            pullRequest:
              reads++ === 1 && secondRead !== undefined ? secondRead : pr,
          },
        },
      });
    } else if (body?.operationName === "PullRequestsByHead") {
      send({ data: { _0_repository: { pullRequests: { nodes: [pr] } } } });
    } else if (req.url.includes("/pulls?")) {
      send([
        {
          number: 8,
          title: pr.title,
          html_url: pr.url,
          base: { ref: "main", repo: { full_name: "Org/Repo" } },
          head: {
            ref: pr.headRefName,
            sha: pr.headRefOid,
            repo: {
              name: "Repo",
              full_name: "Org/Repo",
              owner: { type: "User", login: "Org" },
            },
          },
          state: "open",
          updated_at: pr.updatedAt,
          closed_at: null,
          merged_at: null,
        },
      ]);
    } else {
      const fork = req.url.toLowerCase().includes("/fork/");
      const project = fork ? "Fork/Repo" : "Org/Repo";
      res.statusCode = repositoryStatus;
      send(
        repositoryOverride ?? {
          full_name: project,
          html_url: "https://github.com/" + project,
          ssh_url: "git@github.com:" + project + ".git",
          default_branch: "main",
        },
      );
    }
  });
  try {
    await mkdir(cwd);
    await mkdir(base);
    await writeFile(
      env.GIT_CONFIG_GLOBAL,
      "[init]\n defaultBranch = main\n[user]\n name = Fixture\n email = test@localhost\n",
    );
    await writeFile(
      d + "/gh",
      '#!/bin/sh\ncase "$1 $2" in "config get") echo "$FIX/socket";; *) exit 1;; esac\n',
      { mode: 0o755 },
    );
    await writeFile(
      d + "/ssh",
      '#!/bin/sh\nif [ -f "$FIX/ssh-failure" ]; then cat "$FIX/ssh-failure" >&2; exit 1; fi\ncase "$*" in *Fork/Repo*|*fork/repo*) exec git upload-pack "$FIX/fork.git";; *Org/Repo*|*org/repo*) exec git upload-pack "$FIX/origin.git";; *) exit 2;; esac\n',
      { mode: 0o755 },
    );
    git("init", "-q");
    const commit = async (msg) => {
      await writeFile(cwd + "/note", msg + "\n");
      git("add", "note");
      git("commit", "-qm", msg);
      return git("rev-parse", "HEAD");
    };
    const ancestor = await commit("base");
    git("checkout", "-qb", "topic");
    await writeFile(cwd + "/incoming", "from PR");
    git("add", "incoming");
    const target = await commit("review");
    git("clone", "--bare", "-q", cwd, d + "/origin.git");
    git("clone", "--bare", "-q", cwd, d + "/fork.git");
    git(
      "--git-dir",
      d + "/origin.git",
      "update-ref",
      "refs/pull/8/head",
      target,
    );
    git("--git-dir", d + "/fork.git", "update-ref", "refs/heads/main", target);
    git("checkout", "-q", "main");
    git("branch", "-D", "topic");
    git("remote", "add", "origin", "git@github.com:Org/Repo.git");
    const normal = {
      number: 8,
      title: "Review",
      url: "https://github.com/Org/Repo/pull/8",
      baseRefName: "main",
      headRefName: "topic",
      headRefOid: target,
      state: "OPEN",
      isDraft: false,
      mergedAt: null,
      closedAt: null,
      updatedAt: "2024-02-04T00:00:00Z",
      isCrossRepository: false,
      headRepository: null,
      headRepositoryOwner: null,
    };
    const fork = {
      ...normal,
      isCrossRepository: true,
      headRefName: "main",
      headRepository: { name: "Repo", nameWithOwner: "Fork/Repo" },
      headRepositoryOwner: { __typename: "User", login: "Fork" },
    };
    pr = normal;
    api.listen(d + "/socket");
    await once(api, "listening");
    const scenario = async (
      auth,
      label,
      expected = "Success",
      reference = "#8",
      mode = "local",
    ) => {
      requests.length = 0;
      reads = 0;
      const out = await firstFrame(auth, "git.preparePullRequestThread", {
        cwd,
        mode,
        reference,
      });
      assert.equal(out._tag, expected, label + JSON.stringify(out));
      const state = {
        out,
        requests: requests.slice(),
        branch: git("branch", "--show-current"),
        head: git("rev-parse", "HEAD"),
        heads: git(
          "for-each-ref",
          "--format=%(refname) %(objectname) %(upstream)",
          "refs/heads",
        ),
        remotes: git("remote", "-v"),
        status: git("status", "--porcelain"),
        note: await readFile(cwd + "/note", "utf8"),
        fetchMapping: git("config", "--get-all", "remote.origin.fetch"),
        marker: git("config", "--local", "--list")
          .split("\n")
          .filter((x) => x.includes(".t3-pull-request=")),
      };
      if (out.value?.worktreePath) {
        const { worktreePath, branch } = out.value;
        const hash = createHash("sha256")
          .update(cwd + "/.git\0" + branch)
          .digest("hex")
          .slice(0, 16);
        assert.equal(
          worktreePath,
          path.join(
            base,
            "worktrees",
            path.basename(cwd),
            branch.replaceAll("/", "-").slice(0, 23) + "-" + hash,
          ),
        );
        state.worktree = {
          head: git("-C", worktreePath, "rev-parse", "HEAD"),
          branch: git("-C", worktreePath, "branch", "--show-current"),
          files: git("-C", worktreePath, "ls-files"),
        };
        state.out = {
          ...out,
          value: { ...out.value, worktreePath: "<managed-worktree>" },
        };
      }
      observed.push([
        label,
        JSON.parse(JSON.stringify(state).replaceAll(d, "<repo>")),
      ]);
      return out;
    };
    await withServer(
      binary,
      base,
      async (db, http, auth) => {
        await writeFile(cwd + "/incoming", "local work");
        await scenario(auth, "untracked file would be overwritten", "Failure");
        assert.equal(await readFile(cwd + "/incoming", "utf8"), "local work");
        assert.equal(git("branch", "--show-current"), "main");
        assert.equal(git("rev-parse", "topic"), target);
        await rm(cwd + "/incoming");
        git("branch", "-D", "topic");
        await scenario(auth, "new local branch");
        assert.equal(git("rev-parse", "HEAD"), target);
        git("checkout", "-q", "main");
        git("branch", "-f", "topic", ancestor);
        await scenario(auth, "existing branch fast forwards");
        const ahead = await commit("local change after review");
        const localAhead = await scenario(auth, "existing branch ahead of PR");
        assert.equal(localAhead.value.isOnPullRequestHead, false);
        assert.equal(git("rev-parse", "HEAD"), ahead);
        git("checkout", "-q", "main");
        git("branch", "-f", "topic", target);

        await scenario(
          auth,
          "same head by explicit URL",
          "Success",
          normal.url,
        );
        await scenario(auth, "branch lookup", "Success", "topic");
        await scenario(auth, "owner branch lookup", "Success", "Org:topic");
        await writeFile(cwd + "/note", "mine\n");
        await scenario(auth, "dirty checkout", "Failure");
        git("restore", "note");
        git("checkout", "-q", "main");
        git("checkout", "-q", "-B", "topic", ancestor);
        await commit("independent");
        git("checkout", "-q", "main");
        await scenario(auth, "diverged existing branch", "Failure");
        git("checkout", "-q", "main");
        git("branch", "-D", "topic");
        await writeFile(cwd + "/untracked", "keep");
        await scenario(auth, "retains untracked file");
        assert.equal(await readFile(cwd + "/untracked", "utf8"), "keep");
        await rm(cwd + "/untracked");
        git("checkout", "-q", "main");
        pr = { ...normal, headRefName: "deleted", isCrossRepository: true };
        await scenario(auth, "missing fork falls back to pull ref");
        assert.equal(git("rev-parse", "HEAD"), target);
        git("checkout", "-q", "main");
        pr = fork;
        git("remote", "add", "Fork", "git@github.com:unrelated/repo.git");
        await scenario(auth, "fork default branch collision");
        assert.equal(git("branch", "--show-current"), "Fork/main");
        assert.equal(git("rev-parse", "main"), ancestor);
        await scenario(auth, "reuse fork");
        git("checkout", "-q", "main");
        repositoryStatus = 404;
        await scenario(auth, "missing base repository", "Failure");
        repositoryStatus = 200;
        repositoryOverride = {};
        await scenario(auth, "invalid repository", "Failure");
        repositoryOverride = {
          full_name: "Org/Repo",
          html_url: "  ",
          ssh_url: "git@github.com:Org/Repo.git",
        };
        await scenario(auth, "blank repository URL", "Failure");
        repositoryOverride = {
          full_name: "Org/Repo",
          html_url: "https://github.com/Org/Repo",
          ssh_url: "git@github.com:Org/Repo.git",
          default_branch: 7,
        };
        await scenario(auth, "invalid default branch", "Failure");
        repositoryOverride = undefined;
        pr = normal;
        secondRead = null;
        await scenario(auth, "PR gone on second read", "Failure");
        secondRead = undefined;
        // The manager returns the initial PR and checks its SHA after the second read checks out a different branch.
        secondRead = { ...normal, headRefName: "renamed-after-first-read" };
        const renamed = await scenario(auth, "head changed on second read");
        assert.equal(renamed.value.branch, "renamed-after-first-read");
        assert.equal(renamed.value.pullRequest.headBranch, "topic");
        secondRead = undefined;
        git("checkout", "-q", "main");
        git(
          "config",
          "--replace-all",
          "remote.origin.fetch",
          "+refs/heads/main:refs/remotes/origin/main",
        );
        await scenario(auth, "narrow fetch config");
        assert(
          git("config", "--get-all", "remote.origin.fetch").includes(
            "refs/heads/topic*",
          ),
        );
        git("checkout", "-q", "main");
        git("worktree", "add", "-q", d + "/other", "topic");
        await scenario(auth, "branch occupied by worktree", "Failure");
        git("worktree", "remove", d + "/other");
        pr = { ...normal, headRefName: "gone", number: 900 };
        await scenario(auth, "missing branch and pull ref", "Failure");
        for (const [label, message] of [
          [
            "SSH authentication refused",
            "git@github.com: Permission denied (publickey).",
          ],
          ["host key refused", "Host key verification failed."],
          ["unavailable remote", "remote: Permission denied (publickey)"],
        ]) {
          await writeFile(d + "/ssh-failure", message + "\n");
          await scenario(auth, label, "Failure");
        }
        await rm(d + "/ssh-failure");
        pr = normal;
        const ws = await connect(auth);
        blockedRead = { count: 0, release: Promise.withResolvers() };
        try {
          const pending = ws.stream("git.preparePullRequestThread", {
            cwd,
            mode: "local",
            reference: "10",
          });
          await until(() => blockedRead.count >= 2, "second PR read");
          const concurrent = await ws.call("git.resolvePullRequest", {
            cwd,
            reference: "8",
          });
          assert.equal(concurrent._tag, "Success");
          pending.stop();
          const interrupted = await until(
            pending.exit,
            "cancelled github checkout",
          );
          assert.deepEqual(
            interrupted.cause.map((x) => x._tag),
            ["Interrupt"],
          );
          blockedRead.release.resolve();
          const retry = await ws.call("git.preparePullRequestThread", {
            cwd,
            mode: "local",
            reference: "8",
          });
          assert.equal(retry._tag, "Success");
          observed.push([
            "interrupt and reuse connection",
            {
              concurrent,
              retry,
              head: git("rev-parse", "HEAD"),
              branches: git("branch", "--list"),
            },
          ]);
        } finally {
          blockedRead.release.resolve();
          ws.close();
        }
        const scopes = db
          .prepare("SELECT scopes FROM auth_sessions")
          .get().scopes;
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["orchestration:read"]',
        );
        await scenario(auth, "read-only pairing", "Failure");
        assert.equal(requests.length, 0);
        db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
      },
      env,
    );
    await withServer(
      binary,
      base,
      async (db, http, auth) => {
        statusRequests.length = 0;
        await scenario(auth, "restart checkout");
        const background = await until(
          () => statusRequests[0],
          "background PR status after checkout " + binary,
        );
        observed.push(["post-checkout PR status request", background]);
        pr = normal;
        git("checkout", "-q", "main");
        if (git("branch", "--list", "topic")) git("branch", "-D", "topic");
        const standalone = (label, expected = "Success") =>
          scenario(auth, label, expected, "8", "worktree");
        const initial = await standalone(
          "create independent worktree from hosted PR ref",
        );
        assert.equal(initial.value.isOnPullRequestHead, true);
        assert.equal(
          git("-C", initial.value.worktreePath, "rev-parse", "HEAD"),
          target,
        );
        const reuse = await standalone("reuse independent PR worktree");
        assert.equal(reuse.value.worktreePath, initial.value.worktreePath);
        git("worktree", "remove", initial.value.worktreePath);
        pr = fork;
        const other = await standalone("fork worktree keeps main checked out");
        assert.equal(other.value.branch, "t3code/pr-8/main");
        assert.equal(
          git("-C", other.value.worktreePath, "rev-parse", "HEAD"),
          target,
        );
        git("worktree", "remove", other.value.worktreePath);
        git("branch", "-D", other.value.branch);
        repositoryStatus = 404;
        const fallback = await standalone(
          "hosted PR ref after source repository lookup fails",
        );
        git("worktree", "remove", fallback.value.worktreePath);
        git("branch", "-D", fallback.value.branch);
        git(
          "--git-dir",
          d + "/origin.git",
          "update-ref",
          "-d",
          "refs/pull/8/head",
        );
        await standalone(
          "fork clone lookup and PR-ref fetch both fail",
          "Failure",
        );
      },
      env,
    );
    return observed;
  } finally {
    if (api.listening) {
      api.close();
      await once(api, "close");
    }
    await rm(d, { recursive: true, force: true });
  }
}

const [a, b] = process.argv.slice(2).map((v) => path.resolve(v));
const expected = await exercise(a),
  actual = await exercise(b);
for (let i = 0; i < expected.length; i++)
  assert.deepEqual(actual[i], expected[i], expected[i][0]);
console.log(
  expected.length +
    " GitHub checkout scenarios matched RPCs, API calls and local repositories",
);
