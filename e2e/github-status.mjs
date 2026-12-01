// Compare the status returned to a paired client and the GitHub API queries used to derive it.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { mkdtemp, mkdir, realpath, rm, writeFile } from "node:fs/promises";
import http from "node:http";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

async function exercise(binary) {
  const d = await realpath(await mkdtemp("/tmp/t3-pr-status-")),
    cwd = d + "/repo",
    base = d + "/server";
  const env = {
    HOME: d,
    FIX: d,
    PATH: d + ":/usr/bin:/bin",
    GIT_CONFIG_GLOBAL: d + "/config",
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_ALLOW_PROTOCOL: "file",
    GH_TOKEN: "local-status",
    GH_HOST: "",
    GH_REPO: "",
    GH_CONFIG_DIR: d,
    XDG_CONFIG_HOME: d,
    GIT_AUTHOR_DATE: "2024-07-01T12:00:00Z",
    GIT_COMMITTER_DATE: "2024-07-01T12:00:00Z",
  };
  const git = (...args) =>
    execFileSync("git", ["-C", cwd, ...args], {
      env: { ...process.env, ...env },
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
    }).trimEnd();
  let rows = [],
    openRows = [],
    fault = false,
    failedHead,
    gate;
  const calls = [],
    observed = [];
  const api = http.createServer(async (req, res) => {
    let raw = "";
    for await (const chunk of req) raw += chunk;
    const body = raw ? JSON.parse(raw) : null;
    calls.push([
      req.method,
      req.url,
      body?.operationName ?? null,
      body?.variables ?? null,
    ]);
    res.setHeader("Content-Type", "application/json");
    if (fault) {
      res.writeHead(502);
      res.end("{}");
      return;
    }
    if (body) {
      const data = {},
        errors = [];
      for (const k of Object.keys(body.variables).filter((x) =>
        x.endsWith("_head"),
      )) {
        const prefix = k.slice(0, -4);
        if (body.variables[k] === failedHead) {
          data[prefix + "repository"] = null;
          errors.push({
            message: "Unavailable",
            type: "NOT_FOUND",
            path: [prefix + "repository"],
          });
          continue;
        }
        const open = body.variables[prefix + "states"].length === 1;
        data[prefix + "repository"] = {
          pullRequests: { nodes: open ? openRows : rows },
        };
      }
      const payload = JSON.stringify(
        errors.length ? { data, errors } : { data },
      );
      if (gate && !gate.entered) {
        gate.entered = true;
        await gate.release.promise;
      }
      res.end(payload);
      return;
    }
    const open = req.url.includes("state=open");
    res.end(
      JSON.stringify(
        (open ? openRows : rows).map((pr) => ({
          number: pr.number,
          title: pr.title,
          html_url: pr.url,
          state: pr.state.toLowerCase() === "open" ? "open" : "closed",
          merged_at: pr.state === "MERGED" ? pr.updatedAt : null,
          closed_at: null,
          updated_at: pr.updatedAt,
          draft: pr.isDraft,
          base: { ref: pr.baseRefName, repo: { full_name: "Org/Repo" } },
          head: {
            ref: pr.headRefName,
            sha: pr.headRefOid,
            repo: pr.headRepository
              ? {
                  name: "Repo",
                  full_name: pr.headRepository.nameWithOwner,
                  owner: { login: pr.headRepositoryOwner.login, type: "User" },
                }
              : null,
          },
        })),
      ),
    );
  });
  try {
    await mkdir(base);
    await mkdir(cwd);
    await writeFile(
      env.GIT_CONFIG_GLOBAL,
      "[init]\n defaultBranch = main\n[user]\n name = Fixture\n email = test@localhost\n",
    );
    await writeFile(
      d + "/gh",
      '#!/bin/sh\ncase "$1 $2" in "config get") echo "$FIX/socket";; *) exit 1;; esac\n',
      { mode: 0o755 },
    );
    git("init", "-q");
    await writeFile(cwd + "/note", "base\n");
    git("add", "note");
    git("commit", "-qm", "base");
    const ancestor = git("rev-parse", "HEAD");
    git("checkout", "-qb", "topic");
    await writeFile(cwd + "/note", "topic\n");
    git("commit", "-qam", "topic");
    const tip = git("rev-parse", "HEAD");
    git("remote", "add", "origin", "git@github.com:Org/Repo.git");
    git("update-ref", "refs/remotes/origin/main", ancestor);
    git("update-ref", "refs/remotes/origin/topic", tip);
    git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main");
    git("branch", "--set-upstream-to", "origin/topic", "topic");
    git("branch", "--set-upstream-to", "origin/main", "main");
    function pr(
      n,
      state = "OPEN",
      owner = "Org",
      head = "topic",
      overrides = {},
    ) {
      return {
        number: n,
        title: "Review " + n,
        url: "https://github.com/Org/Repo/pull/" + n,
        baseRefName: "main",
        headRefName: head,
        headRefOid: tip,
        state,
        isDraft: false,
        mergedAt: state === "MERGED" ? "2024-07-01T00:00:00Z" : null,
        closedAt: null,
        updatedAt: "2024-06-01T03:01:02+03:00",
        isCrossRepository: owner !== "Org",
        headRepository: owner
          ? { name: "Repo", nameWithOwner: owner + "/Repo" }
          : null,
        headRepositoryOwner: owner
          ? { __typename: "User", login: owner }
          : null,
        ...overrides,
      };
    }
    async function status(auth, label, expected, opts = {}) {
      calls.length = 0;
      const out = await firstFrame(auth, "vcs.refreshStatus", { cwd, ...opts });
      assert.equal(out._tag, "Success", label + JSON.stringify(out));
      const {
        refName,
        pr,
        aheadCount,
        behindCount,
        aheadOfDefaultCount,
        hasUpstream,
      } = out.value;
      assert.equal(
        pr?.number ?? null,
        expected,
        label + " [" + binary + "] " + JSON.stringify({ pr, calls }),
      );
      observed.push([
        label,
        {
          refName,
          pr,
          aheadCount,
          behindCount,
          aheadOfDefaultCount,
          hasUpstream,
          calls: calls.slice(),
        },
      ]);
      return out.value;
    }
    api.listen(d + "/socket");
    await once(api, "listening");
    await withServer(
      binary,
      base,
      async (db, url, auth) => {
        rows = [
          pr(1, "CLOSED"),
          pr(2, "OPEN", "Fork"),
          pr(3, "OPEN", "Org", "topic", { isDraft: true }),
          pr(4, "MERGED", "Org", "topic", {
            updatedAt: "2025-01-01T00:00:00Z",
          }),
        ];
        await status(auth, "prefer matching open draft", 3);
        rows = [
          pr(5, "OPEN", "Org", "topic", { updatedAt: "2023-01-01" }),
          pr(6, "OPEN"),
          pr(6, "OPEN", "Org", "topic", { title: "replaced" }),
        ];
        await status(auth, "newest open and duplicate number", 6);
        fault = true;
        await status(auth, "last successful PR during outage", 6);
        fault = false;
        rows = [
          pr(11, "CLOSED"),
          pr(12, "MERGED", "Org", "topic", { updatedAt: "2025-01-01" }),
        ];
        assert.equal(
          (await status(auth, "merged into default at same SHA", 12))
            .aheadOfDefaultCount,
          0,
        );
        rows = [pr(13, "MERGED", "Org", "topic", { baseRefName: "release" })];
        await status(auth, "merged into different base", 13);
        rows = [pr(14, "MERGED", "Org", "topic", { headRefOid: ancestor })];
        await status(auth, "branch advanced after merge", 14);
        rows = Array.from({ length: 100 }, (_, i) =>
          pr(i + 1, "OPEN", "Other"),
        );
        openRows = [pr(201, "OPEN", "Org", "topic", { isDraft: true })];
        await status(auth, "full page hides own open PR", 201);
        rows = [
          pr(15, "OPEN", "Org", "other"),
          pr(16, "OPEN", "Org", "topic", {
            headRepository: { name: "Else", nameWithOwner: "Org/Else" },
          }),
        ];
        await status(auth, "ignore unrelated heads and repos", null);
        rows = [pr(17)];
        await status(auth, "explicit refresh after missing", 17);
        await status(auth, "local-only refresh keeps cached remote", 17, {
          localOnly: true,
        });
        git("checkout", "-q", "main");
        rows = [pr(18, "MERGED", "Org", "main")];
        await status(auth, "default branch hides merged", null);
        rows = [pr(19, "OPEN", "Org", "main")];
        await status(auth, "default branch open", 19);
        git("checkout", "-qb", "unpublished");
        rows = [pr(20, "OPEN", "Org", "unpublished")];
        await status(auth, "unpublished branch", null);
        git("branch", "--set-upstream-to", "origin/main", "unpublished");
        await status(auth, "only tracks base", null);
        git("update-ref", "refs/remotes/origin/unpublished", ancestor);
        await status(auth, "own tracking ref overrides base", 20);
        git("checkout", "-q", "topic");
        git("branch", "--unset-upstream");
        rows = [pr(21)];
        await status(auth, "infer unique published remote", 21);
        rows = [pr(22, "MERGED")];
        const shipped = await status(auth, "merged without upstream", 22);
        assert.equal(shipped.aheadCount, 0);
        assert.equal(shipped.hasUpstream, false);
        rows = [pr(23, "MERGED", "Org", "topic", { headRefOid: ancestor })];
        assert(
          (await status(auth, "unpublished commits after merge", 23))
            .aheadCount > 0,
        );
        git("remote", "add", "fork", "git@github.com:Fork/Repo.git");
        git("update-ref", "refs/remotes/fork/topic", tip);
        rows = [pr(24), pr(25, "OPEN", "Fork")];
        await status(auth, "two exact remotes do not imply fork ownership", 24);
        const orphan = git(
          "commit-tree",
          git("rev-parse", "HEAD^{tree}"),
          "-m",
          "unrelated",
        );
        git("update-ref", "refs/remotes/origin/topic", orphan);
        git("update-ref", "refs/remotes/fork/topic", ancestor);
        await status(auth, "infer only remote ancestor", 25);
        git("branch", "--set-upstream-to", "main", "topic");
        await status(auth, "local upstream keeps local branch identity", 24);
        git("branch", "--unset-upstream");
        git("update-ref", "refs/remotes/origin/topic", ancestor);
        await status(auth, "two remote ancestors are ambiguous", 24);
        git("update-ref", "refs/remotes/origin/topic", tip);
        git("update-ref", "refs/remotes/fork/topic", tip);
        git("branch", "--set-upstream-to", "fork/topic");
        rows = [
          pr(30),
          pr(31, "OPEN", "Fork"),
          pr(32, "OPEN", "Fork", "topic", { isCrossRepository: false }),
        ];
        await status(auth, "fork identity", 31);
        fault = true;
        git("remote", "set-url", "fork", "git@github.com:Other/Repo.git");
        await status(auth, "changed fork during outage", null);
        git("remote", "set-url", "fork", "git@github.com:Fork/Repo.git");
        await status(auth, "fallback after restoring same fork", 31);
        fault = false;
        git("remote", "set-url", "fork", "git@github.com:Fork/Repo.git");
        git("branch", "--set-upstream-to", "origin/topic");
        rows = [pr(33)];
        await status(auth, "returned to origin", 33);
        const ws = await connect(auth);
        try {
          const sub = ws.stream("subscribeVcsStatus", {
            cwd,
            includeRemote: true,
          });
          await until(
            () => sub.list.some((v) => v.remote?.pr?.number === 33),
            "PR snapshot",
          );
          rows = [pr(34)];
          await status(auth, "explicit refresh publishes new PR", 34);
          const event = await until(
            () =>
              sub.list.find(
                (v) =>
                  v._tag === "remoteUpdated" && v.remote?.pr?.number === 34,
              ),
            "PR event",
          );
          observed.push(["remote subscription", event.remote]);
          sub.stop();
        } finally {
          ws.close();
        }
      },
      env,
    );
    fault = true;
    await withServer(
      binary,
      base,
      async (db, url, auth) => {
        await status(auth, "restart forgets stale PR", null);
        fault = false;
        const other = d + "/parallel";
        git("worktree", "add", "-q", "-b", "parallel", other, "topic");
        git("update-ref", "refs/remotes/origin/parallel", tip);
        git("branch", "--set-upstream-to", "origin/parallel", "parallel");
        rows = [pr(71), pr(72, "OPEN", "Org", "parallel")];
        const ws = await connect(auth);
        try {
          for (const failing of [undefined, "parallel"]) {
            failedHead = failing;
            calls.length = 0;
            const statuses = await Promise.all(
              [cwd, other].map((cwd) => ws.call("vcs.refreshStatus", { cwd })),
            );
            assert(statuses.every((x) => x._tag === "Success"));
            const actual = statuses.map((x) => x.value.pr?.number);
            assert.deepEqual(actual, [71, 72]);
            const batches = calls
              .filter((x) => x[2] === "PullRequestsByHead")
              .map((x) =>
                Object.entries(x[3])
                  .filter(([k]) => k.endsWith("_head"))
                  .map(([, head]) => head)
                  .sort(),
              );
            assert.deepEqual(batches, [["parallel", "topic"]]);
            observed.push([
              failing
                ? "only failed branch keeps cached PR"
                : "batch independent worktrees",
              { actual, batches },
            ]);
            rows = [pr(71), pr(73, "OPEN", "Org", "parallel")];
          }
          calls.length = 0;
          failedHead = undefined;
          rows = [pr(74)];
          gate = { entered: false, release: Promise.withResolvers() };
          try {
            const running = ws.stream("vcs.refreshStatus", { cwd });
            await until(() => gate.entered, "provider lookup in flight");
            const followers = Array.from({ length: 8 }, () =>
              ws.call("vcs.refreshStatus", { cwd }),
            );
            const local = await ws.call("vcs.refreshStatus", {
              cwd,
              localOnly: true,
            });
            assert.equal(local._tag, "Success");
            assert.equal(local.value.pr.number, 71);
            running.stop();
            const interrupted = await until(
              running.exit,
              "interrupted status request",
            );
            assert.deepEqual(
              interrupted.cause.map((c) => c._tag),
              ["Interrupt"],
            );
            rows = [pr(75)];
            gate.release.resolve();
            const completed = (await Promise.all(followers)).map(
              (x) => x.value.pr.number,
            );
            assert.deepEqual(completed, Array(8).fill(75));
            assert.equal(calls.length, 2);
            observed.push([
              "overlapping readers share next refresh",
              { completed, local: local.value.pr.number, calls: calls.slice() },
            ]);
          } finally {
            gate.release.resolve();
            gate = undefined;
          }
        } finally {
          ws.close();
        }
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
const [a, b] = process.argv.slice(2).map((x) => path.resolve(x));
const expected = await exercise(a),
  actual = await exercise(b);
assert.deepEqual(actual.length, expected.length);
for (let i = 0; i < expected.length; i++)
  assert.deepEqual(actual[i], expected[i], expected[i][0]);
console.log(
  expected.length +
    " GitHub branch status scenarios matched RPCs, subscriptions and provider queries",
);
