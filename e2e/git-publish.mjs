// Run the project Git action against an isolated checkout, bare remote and GitHub socket.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { createServer } from "node:http";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { join, resolve } from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";

async function publish(binary) {
  const root = await mkdtemp("/tmp/t3-publish-");
  const cwd = join(root, "repo"),
    remote = join(root, "origin.git"),
    sock = join(root, "gh.sock");
  let pr,
    creates = 0;
  const api = createServer(async (req, res) => {
    let raw = "";
    for await (const data of req) raw += data;
    const body = raw ? JSON.parse(raw) : {};
    let out;
    if (body.operationName === "PullRequestsByHead") {
      const data = {};
      for (const [key, head] of Object.entries(body.variables))
        if (key.endsWith("_head"))
          data[key.replace(/head$/, "repository")] = {
            pullRequests: { nodes: pr && head === pr.headRefName ? [pr] : [] },
          };
      out = { data };
    } else if (req.method === "POST" && req.url.toLowerCase() === "/repos/org/repo/pulls") {
      creates++;
      assert.equal(body.head, "topic");
      assert.equal(body.base, "main");
      assert.equal(body.body, "## Summary\n\nAdded a changelog.");
      pr = {
        number: 17,
        title: body.title,
        url: "https://github.com/Org/Repo/pull/17",
        baseRefName: body.base,
        headRefName: body.head,
        state: "OPEN",
        isDraft: false,
        isCrossRepository: false,
        headRefOid: "a".repeat(40),
        headRepository: null,
        headRepositoryOwner: null,
        mergedAt: null,
        closedAt: null,
        updatedAt: "2026-01-01T00:00:00Z",
      };
      out = { number: 17 };
    } else if (req.url.toLowerCase() === "/repos/org/repo")
      out = { default_branch: "main", full_name: "Org/Repo" };
    else {
      res.writeHead(404);
      res.end("{}");
      return;
    }
    res.writeHead(200, {
      "Content-Type": body.operationName ? "application/graphql-response+json" : "application/json",
    });
    res.end(JSON.stringify(out));
  });
  try {
    api.listen(sock);
    await once(api, "listening");
    const env = await peerProvider(root);
    Object.assign(env, {
      PATH: join(root, "bin") + ":/usr/bin:/bin",
      GH_TOKEN: "local-fixture",
      GITHUB_TOKEN: "",
      GH_HOST: "github.com",
      GH_CONFIG_DIR: root,
      GIT_CONFIG_GLOBAL: "/dev/null",
      GIT_CONFIG_NOSYSTEM: "1",
      GIT_ALLOW_PROTOCOL: "file",
      GIT_AUTHOR_DATE: "2024-01-01T00:00:00Z",
      GIT_COMMITTER_DATE: "2024-01-01T00:00:00Z",
    });
    await writeFile(
      join(root, "bin/gh"),
      '#!/bin/sh\n[ "$1 $2" = "config get" ] && echo "' + sock + '"\n',
      { mode: 0o755 },
    );
    const codex = join(root, "bin/codex");
    const script = await readFile(codex, "utf8");
    const intercept = `
if (process.argv.includes("exec")) {
 const output=process.argv[process.argv.indexOf("--output-last-message")+1];
 const schema=JSON.parse(readFileSync(process.argv[process.argv.indexOf("--output-schema")+1],"utf8"));
 let input="";for await (const chunk of process.stdin) input+=chunk;
 const isPR=!!schema.properties.title;
 if (!input.includes("changelog"))process.exit(3);
 writeFileSync(output, JSON.stringify(isPR?{title:"Add changelog",body:"## Summary\\n\\nAdded a changelog."}:{subject:"Add changelog",body:""}));process.exit(0);
}
if(process.argv.includes("mcp") && process.argv.includes("list")) {console.log("[]"); process.exit(0);}
`;
    await writeFile(codex, script.replace("const version =", intercept + "\nconst version ="));
    await mkdir(cwd);
    await mkdir(join(root, "userdata"));
    await writeFile(
      join(root, "userdata/settings.json"),
      JSON.stringify({ textGenerationModelSelection: { instanceId: "codex", model: "gpt-5.4" } }),
    );
    const git = (...args) =>
      execFileSync("git", ["-C", cwd, ...args], {
        env: { ...process.env, ...env },
        encoding: "utf8",
        stdio: "pipe",
      }).trim();
    git("init", "-q", "-b", "main");
    git("config", "user.name", "Fixture");
    git("config", "user.email", "fixture@example.invalid");
    git("commit", "-qm", "Base", "--allow-empty");
    git("init", "--bare", "-b", "main", remote);
    git("remote", "add", "origin", "https://github.com/Org/Repo.git");
    git("remote", "set-url", "--push", "origin", remote);
    git("push", "-qu", "origin", "main");
    git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main");
    git("switch", "-c", "topic");
    await writeFile(join(cwd, "changelog.md"), "changelog\n");
    return await withServer(
      binary,
      root,
      async (_, get, auth) => {
        const c = await connect(auth),
          observations = [];
        try {
          const threadId = "publish-thread";
          const call = async (method, args) => {
            const reply = await c.call(method, args);
            assert.equal(reply._tag, "Success", JSON.stringify(reply));
            return reply.value;
          };
          await call("projects.mutate", {
            type: "project.create",
            projectId: "project",
            commandId: "project",
            title: "Example",
            workspaceRoot: cwd,
          });
          await call("orchestration.launchThread", {
            threadId,
            projectId: "project",
            commandId: "launch",
            title: "Release notes",
            runtimeMode: "auto",
            interactionMode: "default",
            modelSelection: { instanceId: "codex", model: "gpt-5.4" },
            workspaceStrategy: { type: "root" },
          });
          for (const action of ["commit_push_pr", "create_pr"]) {
            const stream = c.stream("git.runStackedAction", {
              actionId: action,
              cwd,
              action,
              threadId,
            });
            const exit = await until(() => stream.exit(), "Git publication");
            assert.equal(exit._tag, "Success", JSON.stringify({ exit, frames: stream.list }));
            const events = stream.list.map(({ cwd: dir, ...event }) => {
              assert.equal(dir, cwd);
              return event;
            });
            const done = events.at(-1);
            assert.equal(done.kind, "action_finished");
            assert.equal(
              done.result.pr.status,
              action === "create_pr" ? "opened_existing" : "created",
            );
            assert.equal(done.result.pr.number, 17);
            observations.push(events);
          }
          const restored = await call("orchestration.getThreadProjection", { threadId });
          assert.equal(
            restored.thread.pullRequests.filter((p) => p.number === 17 && p.source === "created")
              .length,
            1,
          );
          assert.equal(creates, 1);
          assert.equal(git("log", "-1", "--format=%s"), "Add changelog");
          assert.equal(git("--git-dir", remote, "rev-parse", "topic"), git("rev-parse", "HEAD"));
          assert.equal(git("status", "--porcelain"), "");
          await writeFile(join(cwd, "user.md"), "selected file\n");
          await writeFile(join(cwd, "notes.md"), "unfinished notes\n");
          git("add", "notes.md");
          const selected = c.stream("git.runStackedAction", {
            cwd,
            action: "commit",
            actionId: "selected",
            featureBranch: true,
            commitMessage: "Add user docs",
            filePaths: ["user.md"],
          });
          const exit = await until(() => selected.exit(), "selected files commit");
          assert.equal(exit._tag, "Success", JSON.stringify({ exit, frames: selected.list }));
          assert.equal(git("branch", "--show-current"), "feature/add-user-docs");
          assert.equal(git("diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"), "user.md");
          assert.equal(git("status", "--porcelain"), "?? notes.md");
          observations.push(selected.list.map(({ cwd, ...event }) => event));
          return observations;
        } finally {
          c.close();
        }
      },
      env,
    );
  } finally {
    api.close();
    await rm(root, { recursive: true, force: true });
  }
}
const [official, native] = process.argv.slice(2).map((p) => resolve(p));
const expected = await publish(official);
assert.deepEqual(await publish(native), expected);
console.log("Passed commit, push, PR creation and reopening through the project RPC.");
