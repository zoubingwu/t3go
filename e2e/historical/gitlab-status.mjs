// Historical comparison for the GitLab-enabled port.
// Exercise GitLab's status lookup through a paired client, real Git refs, and a local glab process.
import assert from "node:assert/strict";
import { existsSync, readdirSync } from "node:fs";
import { execFileSync } from "node:child_process";
import {
  mkdtemp,
  mkdir,
  realpath,
  rm,
  writeFile,
  readFile,
  readdir,
} from "node:fs/promises";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { connect, firstFrame, until, withServer } from "../server-fixture.mjs";

async function exercise(binary) {
  const d = await realpath(await mkdtemp("/tmp/t3-mr-status-")),
    cwd = d + "/repo",
    base = d + "/data",
    pages = d + "/pages",
    log = d + "/commands";
  const env = {
    HOME: d,
    FIX: d,
    PATH: d + ":/usr/bin:/bin",
    GIT_CONFIG_GLOBAL: d + "/config",
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_ALLOW_PROTOCOL: "file",
    GITLAB_HOST: "gitlab.fixture.invalid",
    GITLAB_TOKEN: "test-token",
    GITLAB_ACCESS_TOKEN: "test-access",
    OAUTH_TOKEN: "test-oauth",
    GIT_AUTHOR_DATE: "2024-01-02T00:00:00Z",
    GIT_COMMITTER_DATE: "2024-01-02T00:00:00Z",
  };
  const git = (...args) =>
    execFileSync("git", ["-C", cwd, ...args], {
      env: { ...process.env, ...env },
      encoding: "utf8",
      stdio: "pipe",
    }).trimEnd();
  try {
    for (const dir of [cwd, base, pages]) await mkdir(dir);
    await writeFile(log, "");
    await writeFile(
      env.GIT_CONFIG_GLOBAL,
      "[init]\n defaultBranch = main\n[user]\n name = Fixture\n email = test@localhost\n",
    );
    await writeFile(
      d + "/glab",
      `#!/bin/sh
if [ "$1" = mr ] && [ "$2" = view ]; then touch "$FIX/view-started"; exit 1; fi
printf '%s|%s|%s|%s\\n' "$*" "$GITLAB_TOKEN" "$GITLAB_ACCESS_TOKEN" "$OAUTH_TOKEN" >> "$FIX/commands"
case "$1" in
 api) id=\${2#projects/}; if [ -d "$FIX/gate" ]; then touch "$FIX/gate/$id"; while [ ! -f "$FIX/release" ]; do sleep 0.05; done; fi; if [ -f "$FIX/project-$id" ]; then cat "$FIX/project-$id"; else exit 1; fi;;
 mr)
  if [ "$2" != list ]; then exit 1; fi
  shift 2
  state=open; page=1
  while [ "$#" -gt 0 ]; do
   case "$1" in --source-branch) shift 2;; --all) state=all; shift;; --per-page) size=$2; shift 2;; --page) page=$2;shift 2;; --output) shift 2;; *) exit 1;; esac
  done
  if [ -f "$FIX/fail" ]; then echo "HTTP 429" >&2; exit 1; fi
  if [ -f "$FIX/pages/$state-$size-$page" ]; then cat "$FIX/pages/$state-$size-$page"; else echo '[]'; fi;;
 *) exit 1;;
esac
`,
      { mode: 0o755 },
    );
    git("init", "-q");
    await writeFile(cwd + "/note", "base");
    git("add", "note");
    git("commit", "-qm", "base");
    const baseSHA = git("rev-parse", "HEAD");
    git("checkout", "-qb", "topic");
    await writeFile(cwd + "/note", "review");
    git("commit", "-qam", "review");
    const tip = git("rev-parse", "HEAD");
    git(
      "remote",
      "add",
      "origin",
      "git@gitlab.fixture.invalid:Team/Sub/Repo.git",
    );
    git("update-ref", "refs/remotes/origin/topic", tip);
    git("update-ref", "refs/remotes/origin/main", baseSHA);
    git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main");
    git("branch", "--set-upstream-to", "origin/topic");
    git("branch", "--set-upstream-to", "origin/main", "main");
    const observed = [];
    const mr = (iid, over = {}) => ({
      iid,
      title: "Review " + iid,
      web_url:
        "https://gitlab.fixture.invalid/Team/Sub/Repo/-/merge_requests/" + iid,
      source_branch: "topic",
      target_branch: "main",
      sha: tip,
      state: "opened",
      updated_at: "2024-02-01T03:04:05+02:00",
      ...over,
    });
    const page = (items, size = 100, n = 1, state = "all") =>
      writeFile(
        pages + "/" + state + "-" + size + "-" + n,
        typeof items === "string" ? items : JSON.stringify(items),
      );
    const set = async (items) => {
      for (const name of await readdir(pages)) await rm(pages + "/" + name);
      await page(items);
    };
    const status = async (auth, label, n, extra = {}) => {
      const offset = (await readFile(log, "utf8")).length;
      const res = await firstFrame(auth, "vcs.refreshStatus", {
        cwd,
        ...extra,
      });
      assert.equal(res._tag, "Success", label);
      const { pr, aheadCount, aheadOfDefaultCount, hasUpstream, refName } =
        res.value;
      const calls = (await readFile(log, "utf8"))
        .slice(offset)
        .trim()
        .split("\n")
        .filter(Boolean);
      assert.equal(
        pr?.number ?? null,
        n,
        label + " " + binary + " " + JSON.stringify({ pr, calls }),
      );
      // Project requests in one page run in parallel. Keep the listing which caused each group.
      const commands = [];
      for (const c of calls) {
        if (c.startsWith("mr list")) commands.push([c, []]);
        else commands.at(-1)[1].push(c);
      }
      for (const pair of commands) pair[1].sort();
      observed.push([
        label,
        { pr, aheadCount, aheadOfDefaultCount, hasUpstream, refName, commands },
      ]);
      return { pr, commands, aheadOfDefaultCount };
    };
    await withServer(
      binary,
      base,
      async (db, url, auth) => {
        await set([
          {},
          mr(1, { state: "closed" }),
          mr(2, {
            source_project: { path_with_namespace: "Team/Other/Repo" },
            target_project: { path_with_namespace: "Team/Sub/Repo" },
          }),
          mr(3, { work_in_progress: true }),
          mr(4, { state: "merged", updated_at: "2025-01-01" }),
        ]);
        const own = await status(auth, "nested project picks open draft", 3);
        assert(own.pr.isDraft);
        assert(
          own.commands[0][0].includes("test-token|test-access|test-oauth"),
        );
        await set([
          mr(5, { updated_at: null }),
          mr(6, { updated_at: null, title: " first " }),
          mr(5, { updated_at: null, title: "replacement" }),
        ]);
        await status(auth, "stable undated duplicates", 5);
        await set([mr(7, { state: "merged" })]);
        assert.equal(
          (await status(auth, "merged review at current HEAD", 7))
            .aheadOfDefaultCount,
          0,
        );
        await set([mr(8, { state: "merged", sha: baseSHA })]);
        await status(auth, "branch advanced after merge", 8);
        await set([mr(9, { source_project_id: 7, target_project_id: 8 })]);
        await status(auth, "unqualified lookup skips fork metadata", null);
        await set([mr(10)]);
        await status(auth, "new MR becomes visible", 10);
        await writeFile(d + "/fail", "");
        await status(auth, "keep last known MR on CLI failure", 10);
        await rm(d + "/fail");
        await set("not-json");
        await status(auth, "keep last known MR on malformed list", 10);
        await set("  \n");
        await status(auth, "empty stdout clears cached MR", null);
        await set([mr(11)]);
        await status(auth, "cached snapshot seed", 11);
        const local = await status(auth, "local status has no CLI call", 11, {
          localOnly: true,
        });
        assert.deepEqual(local.commands, []);
        git("checkout", "-q", "main");
        await set([mr(12, { state: "merged", source_branch: "main" })]);
        await status(auth, "closed history on default branch", null);
        git("checkout", "-qb", "private");
        await set([mr(13, { source_branch: "private" })]);
        assert.deepEqual(
          (await status(auth, "unpublished branch", null)).commands,
          [],
        );
        git("checkout", "-q", "topic");
        git(
          "remote",
          "add",
          "fork",
          "git@gitlab.fixture.invalid:Team/Other/Repo.git",
        );
        git("update-ref", "refs/remotes/fork/topic", tip);
        git("branch", "--set-upstream-to", "fork/topic");
        const fork = (iid, id, over = {}) =>
          mr(iid, { source_project_id: id, target_project_id: 99, ...over });
        await writeFile(
          d + "/project-7",
          JSON.stringify({ path_with_namespace: "Team/Other/Repo" }),
        );
        await writeFile(
          d + "/project-8",
          JSON.stringify({ path_with_namespace: "Team/Else/Repo" }),
        );
        await set([
          fork(14, 7, { state: "closed" }),
          fork(15, 8),
          fork(16, 7, { draft: true }),
          fork(17, 9),
        ]);
        const enriched = await status(
          auth,
          "fork project IDs, duplicates and unavailable IDs",
          16,
        );
        assert.equal(enriched.commands[0][1].length, 3);
        await set(
          Array.from({ length: 100 }, (_, i) =>
            mr(i + 30, {
              state: "closed",
              source_project: { pathWithNamespace: "Team/Else/Repo" },
            }),
          ),
        );
        await page([fork(140, 7)], 100, 1, "open");
        const more = await status(
          auth,
          "full page then open-only fallback",
          140,
        );
        assert.equal(more.commands.length, 2);
        assert.equal(more.pr.updatedAt, null);
        await page([fork(141, 7, { state: "closed" })], 100, 1, "open");
        assert.equal(
          (await status(auth, "open fallback supplies open state", 141)).pr
            .state,
          "open",
        );
        await set(
          Array.from({ length: 13 }, (_, i) => fork(300 + i, 1000 + i)),
        );
        for (let i = 0; i < 13; i++)
          await writeFile(
            d + "/project-" + (1000 + i),
            JSON.stringify({ path_with_namespace: "Team/Other/Repo" }),
          );
        await mkdir(d + "/gate");
        let parallelView;
        const lookup = status(
          auth,
          "four simultaneous glab processes for thirteen fork projects",
          300,
        );
        try {
          await Promise.race([
            lookup.then(() => {
              throw Error("lookup completed while gate held");
            }),
            (async () => {
              for (
                let i = 0;
                i < 60 && readdirSync(d + "/gate").length < 4;
                i++
              )
                await delay(50);
              parallelView = firstFrame(auth, "git.resolvePullRequest", {
                cwd,
                reference: "31",
              });
              await Promise.race([parallelView, delay(250)]);
              assert.equal(
                existsSync(d + "/view-started"),
                false,
                "direct lookup shares the four glab slots",
              );

              const active = readdirSync(d + "/gate").map(Number);
              assert.equal(
                active.length,
                4,
                binary + " active projects " + active,
              );
              assert(active.every((id) => id >= 1000 && id < 1008));
            })(),
          ]);
        } finally {
          await writeFile(d + "/release", "");
          await Promise.all([lookup, parallelView]);
          await rm(d + "/gate", { recursive: true });
        }
        assert.equal((await parallelView)._tag, "Failure");
        assert(existsSync(d + "/view-started"));
        observed.push([
          "direct MR lookup resumes after the project queries release a process slot",
          true,
        ]);

        const large = "x".repeat(8_000_100);
        await set(large);
        await page(large, 50);
        await page(
          [
            {},
            ...Array.from({ length: 24 }, (_, i) =>
              fork(i + 200, 7, { state: "closed" }),
            ),
          ],
          25,
        );
        await page([fork(240, 7)], 25, 2);
        const paged = await status(
          auth,
          "oversized list restarts and counts raw entries",
          240,
        );
        assert.equal(paged.commands.length, 4);
        assert.equal(paged.commands.flatMap((c) => c[1]).length, 1);
        await set("[]");
        await status(auth, "missing fork has no match", null);
        await set([fork(250, 7)]);
        await status(auth, "prime last known result before output cap", 250);
        for (const size of [100, 50, 25, 12, 6, 3, 1]) await page(large, size);
        const tooLarge = await status(auth, "single oversize record", 250);
        assert.equal(tooLarge.commands.length, 7);
        git(
          "remote",
          "set-url",
          "fork",
          "git@gitlab.other.invalid:Another/Repo.git",
        );
        await set([fork(241, 8)]);
        const redacted = await status(
          auth,
          "other host withholds environment tokens",
          null,
        );
        assert(redacted.commands[0].every((x) => !String(x).includes("test-")));
        git("branch", "--set-upstream-to", "origin/topic");
        git("remote", "remove", "fork");
        await set([mr(242)]);
        await status(auth, "restore primary remote", 242);
        const ws = await connect(auth);
        try {
          const sub = ws.stream("subscribeVcsStatus", {
            cwd,
            includeRemote: true,
          });
          await until(
            () => sub.list.some((v) => v.remote?.pr?.number === 242),
            "status subscription",
          );
          await set([mr(243, { draft: true })]);
          await status(auth, "refresh notifies subscribers", 243);
          const event = await until(
            () =>
              sub.list.find(
                (v) =>
                  v._tag === "remoteUpdated" && v.remote?.pr?.number === 243,
              ),
            "updated MR",
          );
          observed.push(["MR event", event.remote]);
          sub.stop();
        } finally {
          ws.close();
        }
      },
      env,
    );
    await writeFile(d + "/fail", "");
    await withServer(
      binary,
      base,
      async (db, url, auth) =>
        await status(auth, "restart forgets cached result", null),
      env,
    );
    return observed;
  } finally {
    await rm(d, { recursive: true, force: true });
  }
}
const [a, b] = process.argv.slice(2).map((x) => path.resolve(x));
const expected = await exercise(a),
  actual = await exercise(b);
assert.equal(actual.length, expected.length);
for (let i = 0; i < expected.length; i++)
  assert.deepEqual(actual[i], expected[i], expected[i][0]);
console.log(
  expected.length +
    " GitLab branch status scenarios matched RPCs, subscriptions and glab commands",
);
