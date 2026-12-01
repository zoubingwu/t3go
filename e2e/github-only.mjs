// The current release scopes hosted PR operations to GitHub while preserving regular Git.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  mkdtemp,
  mkdir,
  realpath,
  writeFile,
  readFile,
  rm,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { firstFrame, withServer } from "./server-fixture.mjs";

const binary = path.resolve(process.argv.at(-1));
const root = await realpath(
  await mkdtemp(path.join(os.tmpdir(), "t3-github-only-")),
);
const base = path.join(root, "server");
const log = path.join(root, "cli.log");
const hosts = [
  ["gitlab", "gitlab.com"],
  ["forgejo", "codeberg.org"],
  ["bitbucket", "bitbucket.org"],
  ["azure-devops", "dev.azure.com"],
  ["gitcafe", "git.cafe"],
  ["cursor-origin", "origin.cursor.com"],
  ["tanstack-source", "source.tanstack.com"],
];
try {
  await mkdir(base);
  await writeFile(log, "");
  const env = {
    PATH: root + ":/usr/bin:/bin",
    LOG: log,
    GIT_ALLOW_PROTOCOL: "file",
    GIT_CONFIG_GLOBAL: root + "/config",
    GIT_CONFIG_NOSYSTEM: "1",
  };
  await writeFile(
    env.GIT_CONFIG_GLOBAL,
    "[user]\n name = Fixture\n email = example@localhost\n",
  );
  for (const name of ["gh", "glab", "fj", "gt"])
    await writeFile(
      path.join(root, name),
      '#!/bin/sh\necho "$0" >> "$LOG"\nexit 1\n',
      { mode: 0o755 },
    );
  await withServer(
    binary,
    base,
    async (db, url, auth) => {
      for (const [provider, host] of hosts) {
        const cwd = path.join(root, provider);
        await mkdir(cwd);
        const git = (...args) =>
          execFileSync("git", ["-C", cwd, ...args], {
            env: { ...process.env, ...env },
            stdio: "pipe",
            encoding: "utf8",
          }).trim();
        git("init", "-q", "-b", "main");
        git("commit", "-qm", "base", "--allow-empty");
        git("checkout", "-qb", "topic");
        git("remote", "add", "origin", "https://" + host + "/org/repo.git");
        git("update-ref", "refs/remotes/origin/topic", "HEAD");
        git("branch", "--set-upstream-to", "origin/topic");
        const lookup = await firstFrame(
          auth,
          "sourceControl.lookupRepository",
          { provider, repository: "org/repo", cwd },
        );
        assert.equal(lookup._tag, "Failure");
        assert.match(lookup.cause[0].error.detail, /GitHub only/);
        const clone = await firstFrame(auth, "sourceControl.cloneRepository", {
          provider,
          repository: "org/repo",
          destinationPath: path.join(root, provider + "-clone"),
        });
        assert.equal(clone._tag, "Failure");
        assert.match(clone.cause[0].error.detail, /GitHub only/);
        for (const mode of ["lookup", "local", "worktree"]) {
          const method =
            mode === "lookup"
              ? "git.resolvePullRequest"
              : "git.preparePullRequestThread";
          const payload = {
            cwd,
            reference: "#1",
            ...(mode === "lookup" ? {} : { mode }),
          };
          const res = await firstFrame(auth, method, payload);
          assert.equal(res._tag, "Failure", JSON.stringify(res));
          const error = res.cause[0].error;
          assert.equal(error.provider, provider);
          assert.match(error.detail, /GitHub only/);
        }
        const res = await firstFrame(auth, "vcs.refreshStatus", { cwd });
        assert.equal(res._tag, "Success");
        assert.equal(res.value.refName, "topic");
        assert.equal(res.value.hasUpstream, true);
        assert.equal(res.value.pr, null);
        assert.equal(git("branch", "--show-current"), "topic");
        assert.equal(
          git("worktree", "list", "--porcelain").split("worktree ").length,
          2,
        );
      }
      assert.equal(await readFile(log, "utf8"), "");
    },
    env,
  );
  console.log(
    "Seven excluded hosts retained Git status and skipped PR provider commands",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
