// Historical comparison for the GitLab-enabled port.
// Exercise the released server and native RPC through the same local Git and glab processes.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  mkdtemp,
  mkdir,
  readFile,
  realpath,
  rename,
  rm,
  writeFile,
} from "node:fs/promises";
import os from "node:os";
import { existsSync } from "node:fs";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { connect, firstFrame, until, withServer } from "../server-fixture.mjs";

async function exercise(binary) {
  const dir = await realpath(await mkdtemp(path.join(os.tmpdir(), "t3go-pr-")));
  const log = path.join(dir, "commands");
  const cli = path.join(dir, "glab");
  const base = path.join(dir, "server");
  const git = (cwd, ...args) =>
    execFileSync("git", ["-C", cwd, ...args], {
      env: {
        ...process.env,
        GIT_CONFIG_GLOBAL: "/dev/null",
        GIT_CONFIG_NOSYSTEM: "1",
      },
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
    });
  const result = [];
  const record = (name, value) =>
    result.push([
      name,
      JSON.parse(JSON.stringify(value).replaceAll(dir, "<fixture>")),
    ]);
  const env = {
    PATH: dir + ":/usr/bin:/bin",
    XDG_CONFIG_HOME: dir,
    GH_CONFIG_DIR: dir,
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_ALLOW_PROTOCOL: "file",
    GITLAB_HOST: "https://gitlab.invalid/",
    GITLAB_TOKEN: "fixture",
    GITLAB_ACCESS_TOKEN: "fixture",
    OAUTH_TOKEN: "fixture",
    FIXTURE_DIR: dir,
    GH_TOKEN: "",
    GITHUB_TOKEN: "",
  };
  try {
    await mkdir(base);
    await writeFile(log, "");
    await writeFile(
      cli,
      `#!/bin/sh
case "$1" in mr|api) ;; *) exit 1;; esac
{
  printf '%s' "$GITLAB_TOKEN,$GITLAB_ACCESS_TOKEN,$OAUTH_TOKEN"
  for arg in "$@"; do printf '|%s' "$arg"; done
  printf '\\n'
} >> "$FIXTURE_DIR/commands"
case "$1" in api) echo 'no such project' >&2; exit 1;; esac
case "$6" in
  slow) echo "$$" > "$FIXTURE_DIR/slow-pid"; exec sleep 20;;
  auth) echo '404 INVALID_GRANT' >&2; exit 1;;
  rate) echo 'HTTP 429' >&2; exit 1;;
  missing|*/missing*) echo '404' >&2; exit 22;;
  failure) echo 'private server output' >&2; exit 3;;
esac
cat "$FIXTURE_DIR/response"
`,
      { mode: 0o755 },
    );
    const mr = {
      iid: 7,
      title: "  标题  ",
      web_url: " https://gitlab.invalid/team/repo/-/merge_requests/7 ",
      target_branch: " main ",
      source_branch: " topic/分支 ",
    };
    const reply = (v) =>
      writeFile(path.join(dir, "response"), JSON.stringify(v));
    await reply(mr);
    const repo = async (name, remotes = {}) => {
      const cwd = path.join(dir, name);
      await mkdir(cwd);
      git(cwd, "init", "-q");
      for (const [name, url] of Object.entries(remotes))
        git(cwd, "remote", "add", name, url);
      return cwd;
    };
    const remote = "ssh://git@gitlab.invalid/team/repo.git";
    const main = await repo("work", { origin: remote });
    const mixedOrigin = await repo("origin", {
      origin: remote,
      spare: "git@github.com:example/repo.git",
    });
    const second = await repo("second", {
      upstream: remote,
      local: path.join(dir, "local.git"),
    });
    const empty = await repo("empty");
    const plain = path.join(dir, "plain");
    await mkdir(plain);
    await withServer(
      binary,
      base,
      async (db, http, auth) => {
        const check = async (label, p, expected = "Success") => {
          const out = await firstFrame(auth, "git.resolvePullRequest", p);
          assert.equal(out._tag, expected, label + ": " + JSON.stringify(out));
          record(label, out);
          return out.value?.pullRequest;
        };
        for (const [label, p] of Object.entries({
          empty: {},
          partial: { cwd: main },
          nullRef: { cwd: main, reference: null },
          emptyRef: { cwd: main, reference: "  " },
          wrongCwd: { cwd: 3, reference: "x" },
          nonGit: { cwd: plain, reference: "x" },
          missingCwd: { cwd: plain + "/none", reference: "x" },
        }))
          await check(label, p, "Failure");
        for (const ref of [
          " #7 ",
          "https://fixture:fake@host.invalid/path?q=x#secret",
          "x\ny\u0001z",
          "字".repeat(290),
        ])
          await check(
            "unknown " + ref,
            { cwd: empty, reference: ref },
            "Failure",
          );
        await check("number", { cwd: " " + main + " ", reference: " #007 " });
        await check("option as data", { cwd: main, reference: "--repo" });
        for (const state of [" MERGED ", "closed", "reopened", null]) {
          await reply({
            ...mr,
            state,
            updated_at: "2025-04-08T10:15:15Z",
            draft: true,
          });
          assert.equal(
            (await check("state " + state, { cwd: main, reference: "feature" }))
              .state,
            ["merged", "closed"].includes(state?.trim().toLowerCase())
              ? state.trim().toLowerCase()
              : "open",
          );
        }
        await check("foreign URL", {
          cwd: main,
          reference: "https://other.invalid/x/-/merge_requests/1",
        });
        await check("same host URL", {
          cwd: main,
          reference: "https://gitlab.invalid/team/repo/-/merge_requests/2",
        });
        await check("origin among foreign hosts", {
          cwd: mixedOrigin,
          reference: "#7",
        });
        await check("known non-origin", { cwd: second, reference: "7" });
        await reply({ ...mr, source_project_id: 3, target_project_id: 4 });
        await check("fork lookup failure still resolves", {
          cwd: main,
          reference: "7",
        });
        await reply({
          ...mr,
          source_project_id: 3,
          target_project_id: 4,
          source_project: { namespace: { path: "team" } },
        });
        await check("fork with known path", { cwd: main, reference: "7" });
        const ws = await connect(auth);
        try {
          const slow = ws.stream("git.resolvePullRequest", {
            cwd: main,
            reference: "slow",
          });
          const marker = path.join(dir, "slow-pid");
          await until(() => existsSync(marker), "glab start");
          const pid = Number(await readFile(marker, "utf8"));
          const fast = await ws.call("git.resolvePullRequest", {
            cwd: main,
            reference: "parallel",
          });
          assert.equal(fast._tag, "Success");
          record("parallel lookup", fast);
          slow.stop();
          const exit = await until(slow.exit, "cancelled lookup");
          record(
            "cancel",
            exit.cause.map((c) => c._tag),
          );
          assert.equal(exit.cause[0]._tag, "Interrupt");
          await until(() => {
            try {
              process.kill(pid, 0);
              return false;
            } catch (e) {
              return e.code === "ESRCH";
            }
          }, "cancelled glab exit");
        } finally {
          ws.close();
        }
        for (const ref of [
          "auth",
          "rate",
          "missing",
          "https://gitlab.invalid/team/missing?view=all",
          "failure",
        ])
          await check(ref, { cwd: main, reference: ref }, "Failure");
        for (const [label, body] of Object.entries({
          invalid: "bad",
          missingKey: "{}",
          notObject: "null",
          invalidNumber: JSON.stringify({ ...mr, iid: 0 }),
          invalidDate: JSON.stringify({ ...mr, updated_at: "oops" }),
          oversized: JSON.stringify({ ...mr, title: "x".repeat(1_000_100) }),
          invalidBoolean: JSON.stringify({ ...mr, draft: "yes" }),
          blankTitle: JSON.stringify({ ...mr, title: "  " }),
          nested: JSON.stringify({ ...mr, source_project: { namespace: 123 } }),
        })) {
          await writeFile(path.join(dir, "response"), body);
          await check(label, { cwd: main, reference: "7" }, "Failure");
        }
        await reply({ ...mr, updated_at: null, state: null });
        await check("nullable timestamp", { cwd: main, reference: "7" });
        git(
          main,
          "remote",
          "set-url",
          "origin",
          "ssh://git@gitlab.other.invalid/team/repo.git",
        );
        await check("cached provider changed host", {
          cwd: main,
          reference: "changed-host",
        });
        git(main, "remote", "set-url", "origin", remote);
        await check("restored host", { cwd: main, reference: "restored-host" });
        await check(
          "prime empty cache",
          { cwd: empty, reference: "7" },
          "Failure",
        );
        git(empty, "remote", "add", "origin", remote);
        await check("cached empty", { cwd: empty, reference: "7" }, "Failure");
        await delay(5300);
        await check("expired cache", { cwd: empty, reference: "7" });
        const scopes = db
          .prepare("SELECT scopes FROM auth_sessions")
          .get().scopes;
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["orchestration:read"]',
        );
        await check("read scope", { cwd: main, reference: "7" });
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["filesystem:read"]',
        );
        await check("no read scope", { cwd: main, reference: "7" }, "Failure");
        await check(
          "decode before auth",
          { cwd: main, reference: "" },
          "Failure",
        );
        db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
        await rename(cli, cli + ".disabled");
        await check("missing CLI", { cwd: main, reference: "foo" }, "Failure");
        await check(
          "missing CLI with URL",
          { cwd: main, reference: "https://gitlab.invalid/team/path?view=all" },
          "Failure",
        );
        await check(
          "quoted CLI argument",
          { cwd: main, reference: "can't \\find\t路径" },
          "Failure",
        );
        await rename(cli + ".disabled", cli);
        assert.equal(git(main, "status", "--porcelain"), "");
      },
      env,
    );
    await withServer(
      binary,
      base,
      async (db, http, auth) => {
        const out = await firstFrame(auth, "git.resolvePullRequest", {
          cwd: empty,
          reference: "7",
        });
        assert.equal(out._tag, "Success");
        record("restart", out);
      },
      env,
    );
    const lines = (await readFile(log, "utf8")).trimEnd().split("\n");
    assert(
      lines.includes(
        ",,|mr|view|--output|json|--|https://other.invalid/x/-/merge_requests/1",
      ),
    );
    assert(
      lines.includes("fixture,fixture,fixture|mr|view|--output|json|--|007"),
    );
    assert(lines.includes(",,|mr|view|--output|json|--|7"));
    assert.equal(lines.filter((l) => l.includes("|api|projects/3")).length, 1);
    assert(lines.includes(",,|mr|view|--output|json|--|changed-host"));
    assert(
      lines.includes(
        "fixture,fixture,fixture|mr|view|--output|json|--|restored-host",
      ),
    );
    record("child arguments and token isolation", lines);
    return result;
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const [release, go] = process.argv.slice(2).map((p) => path.resolve(p));
const expected = await exercise(release),
  actual = await exercise(go);
for (let i = 0; i < expected.length; i++)
  assert.deepEqual(actual[i], expected[i], expected[i][0]);
console.log(expected.length + " PR lookup comparisons passed");
