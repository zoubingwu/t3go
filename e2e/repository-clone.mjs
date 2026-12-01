// Compare the synchronous clone RPC using a local GitHub API and real Git object transfers.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { existsSync } from "node:fs";
import {
  chmod,
  symlink,
  mkdir,
  mkdtemp,
  readFile,
  realpath,
  rm,
  writeFile,
} from "node:fs/promises";
import http from "node:http";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";

async function exercise(binary) {
  const d = await realpath(await mkdtemp("/tmp/t3-clone-")),
    home = d + "/home",
    work = d + "/src",
    bare = d + "/remote.git",
    cmdlog = d + "/calls";
  const env = {
    PATH: d + ":/usr/bin:/bin",
    FIX: d,
    GH_TOKEN: "fixture",
    GH_HOST: "github.com",
    GH_REPO: "",
    GIT_CONFIG_GLOBAL: d + "/config",
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_ALLOW_PROTOCOL: "file:ssh",
    GH_CONFIG_DIR: d + "/gh",
    GIT_SSH_COMMAND: d + "/ssh",
    GIT_SSH_VARIANT: "ssh",
    GIT_AUTHOR_DATE: "2024-02-01T00:00:00Z",
    GIT_COMMITTER_DATE: "2024-02-01T00:00:00Z",
  };
  const git = (cwd, ...args) =>
    execFileSync("/usr/bin/git", ["-C", cwd, ...args], {
      env: { ...process.env, ...env },
      stdio: "pipe",
      encoding: "utf8",
    }).trim();
  const repo = {
    full_name: "Org/Repo",
    html_url: "https://github.com/Org/Repo",
    ssh_url: "git@github.com:Org/Repo.git",
  };
  let status = 200;
  const apiCalls = [],
    results = [];
  const api = http.createServer((req, res) => {
    apiCalls.push(req.url);
    res.statusCode = status;
    res.end(JSON.stringify(repo));
  });
  try {
    for (const p of [home, work]) await mkdir(p);
    await writeFile(
      env.GIT_CONFIG_GLOBAL,
      '[user]\n name = Test\n email = test@example.local\n[init]\n defaultBranch = main\n[url "file://' +
        bare +
        '"]\n insteadOf = https://github.com/Org/Repo\n',
    );
    await writeFile(
      d + "/gh",
      '#!/bin/sh\n[ "$1 $2" = "config get" ] && echo "$FIX/socket"\n',
      { mode: 0o755 },
    );
    await writeFile(
      d + "/ssh",
      `#!/bin/sh
printf '%s|%s|%s\\n' "$GIT_PROGRESS_DELAY" "$GIT_TERMINAL_PROMPT" "$LANGUAGE" >> "$FIX/calls"
if [ -e "$FIX/deadline" ];then echo "waiting for repository" >&2;exec sleep 140;fi
if [ -e "$FIX/slow" ];then touch "$FIX/begun";while [ ! -e "$FIX/release" ];do sleep 0.05;done;fi
if [ -e "$FIX/error" ];then cat "$FIX/error" >&2;exit 1;fi
if [ -f "$FIX/denied" ];then echo "git@github.com: Permission denied (publickey)." >&2;exit 128;fi
exec /usr/bin/git upload-pack "$FIX/remote.git"
`,
      { mode: 0o755 },
    );
    git(work, "init", "-q");
    await writeFile(work + "/note", "hello");
    git(work, "add", "note");
    git(work, "commit", "-qm", "initial");
    git(work, "clone", "-q", "--bare", work, bare);
    await writeFile(cmdlog, "");
    api.listen(d + "/socket");
    await once(api, "listening");
    const method = "sourceControl.cloneRepository";
    const run = async (auth, label, payload) => {
      const i = apiCalls.length,
        k = (await readFile(cmdlog, "utf8")).length;
      const out = await firstFrame(auth, method, payload),
        v = out.value;
      const snapshot = v
        ? {
            head: git(v.cwd, "rev-parse", "HEAD"),
            origin: git(v.cwd, "config", "remote.origin.url"),
            note: await readFile(v.cwd + "/note", "utf8"),
          }
        : null;
      results.push([
        label,
        JSON.parse(
          JSON.stringify([
            out,
            snapshot,
            apiCalls.slice(i),
            (await readFile(cmdlog, "utf8")).slice(k),
          ]).replaceAll(d, "<fixture>"),
        ),
      ]);
      return out;
    };
    const input = { provider: "github", repository: "Org/Repo" };
    await withServer(
      binary,
      home,
      async (db, url, auth) => {
        const clone = (label, extra = {}) =>
          run(auth, label, {
            ...input,
            destinationPath: d + "/outputs/" + label,
            ...extra,
          });
        await run(auth, "invalid", {});
        await clone("new nested directory");
        await clone("HTTPS", { protocol: "https" });
        await mkdir(d + "/empty");
        await clone("existing empty", {
          destinationPath: d + "/empty",
          protocol: "ssh",
        });
        await clone("occupied directory", { destinationPath: d + "/empty" });
        await clone("ordinary file", { destinationPath: work + "/note" });
        await clone("parent is a file", {
          destinationPath: work + "/note/checkout",
        });
        await symlink(d + "/loop", d + "/loop");
        await clone("cyclic link", { destinationPath: d + "/loop/checkout" });
        await mkdir(d + "/restricted");
        await chmod(d + "/restricted", 0);
        try {
          await clone("permission denied probing destination", {
            destinationPath: d + "/restricted/checkout",
          });
        } finally {
          await chmod(d + "/restricted", 0o700);
        }

        await clone("relative destination", { destinationPath: "relative" });
        await clone("home destination", { destinationPath: "~/under-home" });
        await clone("protocol nullable", { protocol: null });
        await clone("invalid protocol", { protocol: "git" });
        await clone("invalid protocol number", { protocol: 3 });
        await clone("invalid provider", { provider: "none" });
        await clone("nullable provider and source", {
          provider: null,
          repository: null,
          remoteUrl: bare,
        });
        await run(auth, "no source", { destinationPath: d + "/unused/new" });
        assert(existsSync(d + "/unused"));
        await run(auth, "unknown provider", {
          provider: "unknown",
          repository: "repo",
          destinationPath: d + "/unknown",
        });
        await clone("lookup overrides manual remote", {
          remoteUrl: "file:///unused",
        });
        await run(auth, "direct clone", {
          remoteUrl: bare,
          destinationPath: d + "/direct",
        });
        await run(auth, "local file URL", {
          remoteUrl: "file://" + bare,
          destinationPath: d + "/file-url",
        });
        const credentialURL =
          "https://login:SECRET@github.com/Org/Repo?auth=HIDDEN";
        git(
          work,
          "config",
          "--global",
          "--add",
          "url.file://" + bare + ".insteadOf",
          credentialURL,
        );
        const privateClone = await run(auth, "redacted URL on success", {
          remoteUrl: credentialURL,
          destinationPath: d + "/credentials",
        });
        assert.equal(
          privateClone.value.remoteUrl,
          "https://github.com/Org/Repo",
        );
        status = 404;
        await clone("repository lookup fails");
        status = 200;
        await writeFile(d + "/denied", "");
        await clone("auto HTTPS fallback");
        await clone("explicit SSH failure", { protocol: "ssh" });
        await run(auth, "rewrite direct SCP", {
          remoteUrl: "git@github.com:Org/Repo",
          destinationPath: d + "/scp-fallback",
        });
        await run(auth, "direct custom port", {
          remoteUrl: "ssh://git@github.com:2222/Org/Repo",
          destinationPath: d + "/custom-port",
        });
        await run(auth, "SSH and HTTPS both fail", {
          remoteUrl: "git@github.com:Not/Here",
          destinationPath: d + "/both-fail",
        });
        await rm(d + "/denied");
        await writeFile(
          d + "/error",
          [
            "Cloning into 'folder'...",
            "remote: Counting objects: 100% (2/2), done.",
            "Receiving objects: 100% (2/2)\r".repeat(10000),
            "first",
            "second",
            "third",
            "fourth",
            "fatal: unable to access 'https://user@more:SECRET@example.invalid/path?auth=HIDDEN' and extra 'HIDDEN': denied",
          ].join("\n"),
        );
        const failed = await clone("last four redacted errors");
        assert.equal(failed._tag, "Failure");
        assert(!JSON.stringify(failed).match(/SECRET|HIDDEN/));
        await rm(d + "/error");
        await clone("retry failed destination", {
          destinationPath: d + "/outputs/last four redacted errors",
        });
        const original = db
          .prepare("SELECT scopes FROM auth_sessions")
          .get().scopes;
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["orchestration:read"]',
        );
        await clone("denied before touching parent", {
          destinationPath: d + "/private/dir",
        });
        assert(!existsSync(d + "/private"));
        db.prepare("UPDATE auth_sessions SET scopes=?").run(original);
        const ws = await connect(auth);
        try {
          await writeFile(d + "/slow", "");
          const slow = ws.stream(method, {
            remoteUrl: repo.ssh_url,
            destinationPath: d + "/slow-clone",
          });
          await until(() => {
            if (slow.exit())
              throw Error("early clone exit " + JSON.stringify(slow.exit()));
            return existsSync(d + "/begun");
          }, "clone process " + binary);
          await run(auth, "independent clone while SSH waits", {
            remoteUrl: bare,
            destinationPath: d + "/parallel",
          });
          slow.stop();
          await until(slow.exit, "cancel clone");
          await writeFile(d + "/release", "");
          await rm(d + "/slow");
          await run(auth, "clone after cancellation", {
            remoteUrl: bare,
            destinationPath: d + "/slow-clone",
          });
          const token = await mcpClient(auth, "full-access");
          await rm(d + "/begun");
          await rm(d + "/release");
          await writeFile(d + "/slow", "");
          const mcp = outsideCall(auth.base, token, "t3_project_clone", {
            ...input, protocol: "ssh", destinationPath: d + "/mcp-clone",
          });
          await until(() => existsSync(d + "/begun"), "MCP GitHub clone started");
          await writeFile(d + "/deadline", "");
          const started = Date.now();
          const timeout = await ws.call(
            method,
            {
              remoteUrl: repo.ssh_url,
              destinationPath: d + "/deadline-clone",
            },
            150000,
          );
          assert(Date.now() - started >= 119000);
          assert.match(timeout.cause[0].error.detail, /timed out/);
          results.push(["clone deadline", timeout]);
          await writeFile(d + "/release", "");
          const reply = await mcp;
          assert.equal(reply.isError, false, reply.content[0].text);
          assert.equal(await readFile(d + "/mcp-clone/note", "utf8"), "hello");
          assert.equal(reply.structuredContent.repository.nameWithOwner, "Org/Repo");
          results.push(["MCP named GitHub clone beyond RPC deadline",
            [reply.content[0].text.replaceAll(d, "<fixture>"), JSON.parse(JSON.stringify(reply.structuredContent).replaceAll(d, "<fixture>"))]]);
          await rm(d + "/slow");
          await rm(d + "/deadline");
          await run(auth, "retry after deadline", {
            remoteUrl: bare,
            destinationPath: d + "/deadline-clone",
          });
        } finally {
          ws.close();
        }
      },
      env,
    );
    await withServer(
      binary,
      home,
      async (db, url, auth) => {
        await run(auth, "nonempty checkout after restart", {
          ...input,
          destinationPath: d + "/direct",
        });
      },
      env,
    );
    return results;
  } finally {
    if (api.listening) {
      api.close();
      await once(api, "close");
    }
    await rm(d, { recursive: true, force: true });
  }
}
const [a, b] = process.argv.slice(2).map((x) => path.resolve(x));
const [expected, actual] = await Promise.all([exercise(a), exercise(b)]);
assert.equal(actual.length, expected.length);
for (let i = 0; i < actual.length; i++)
  assert.deepEqual(actual[i], expected[i], expected[i][0]);
console.log(
  expected.length + " synchronous Git clone RPC and checkout scenarios matched",
);
