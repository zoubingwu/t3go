// Drive the official project clone RPCs through two paired clients and real Git checkouts.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  mkdir,
  mkdtemp,
  readFile,
  realpath,
  rm,
  writeFile,
  readdir,
} from "node:fs/promises";
import { existsSync } from "node:fs";
import path from "node:path";
import http from "node:http";
import { once } from "node:events";
import { setTimeout as delay } from "node:timers/promises";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

async function exercise(binary) {
  const root = await realpath(await mkdtemp("/tmp/t3-project-clone-")),
    home = root + "/home",
    work = root + "/seed",
    dest = root + "/checkout",
    repo = root + "/remote.git";
  const input = {
    projectId: "example",
    title: "Clone project",
    createdAt: "2024-01-02T00:00:00.000Z",
    remoteUrl: "git@github.com:example/clone",
    destinationPath: dest,
  };
  const env = {
    FIX: root,
    PATH: root + ":/usr/bin:/bin",
    GH_HOST: "github.com",
    GH_REPO: "",
    GH_TOKEN: "fixture",
    GH_CONFIG_DIR: root + "/ghconfig",
    GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_SSH_COMMAND: root + "/ssh",
    GIT_SSH_VARIANT: "ssh",
    GIT_ALLOW_PROTOCOL: "file:ssh",
    GIT_AUTHOR_DATE: input.createdAt,
    GIT_COMMITTER_DATE: input.createdAt,
  };
  const git = (cwd, ...args) =>
    execFileSync("/usr/bin/git", ["-C", cwd, ...args], {
      encoding: "utf8",
      env: { ...process.env, ...env },
      stdio: "pipe",
    }).trim();
  const observations = [];
  const save = (label, value) => {
    observations.push([
      label,
      JSON.parse(
        JSON.stringify(value, (k, v) => {
          if (
            ["createdAt", "updatedAt", "deletedAt"].includes(k) &&
            v !== null
          ) {
            assert(Number.isFinite(Date.parse(v)));
            return "<time>";
          }
          return v;
        }).replaceAll(root, "<root>"),
      ),
    ]);
    return value;
  };
  const call = (auth, method, p, label) =>
    firstFrame(auth, method, p).then((v) => save(label, v));
  const start = (a, p, label) => call(a, "projectClone.start", p, label);
  const action = (a, op, id, label) =>
    call(a, "projectClone." + op, { projectId: id }, label);
  const icon = async (auth, label) => {
    const exit = await firstFrame(auth, "assets.createUrl", {
      resource: { _tag: "project-favicon", cwd: dest },
    });
    assert.equal(exit._tag, "Success");
    const response = await fetch(auth.base + exit.value.relativeUrl);
    save(label, [
      exit.value.sourcePath ?? null,
      response.status,
      await response.text(),
    ]);
  };
  const projectRows = (db) =>
    db
      .prepare(
        "select project_id,title,workspace_root from projection_projects where deleted_at is null order by project_id",
      )
      .all();
  const launch = (auth, label) =>
    call(
      auth,
      "orchestration.launchThread",
      {
        commandId: "launch-" + label,
        projectId: "example",
        title: "thread",
        runtimeMode: "auto",
        interactionMode: "default",
        modelSelection: { instanceId: "codex", model: "mock" },
        workspaceStrategy: { type: "root" },
      },
      label,
    );
  const observe = (label, x) => {
    const { startedAt, endedAt, ...rest } = x;
    assert(Number.isFinite(Date.parse(startedAt)));
    assert.equal(endedAt !== null, x.phase !== "running");
    return save(label, rest);
  };
  const gate = Promise.withResolvers();
  let lookupURL = "";
  const api = http.createServer(async (req, res) => {
    lookupURL = req.url;
    await gate.promise;
    res.end(
      JSON.stringify({
        full_name: "org/clone",
        html_url: "https://github.com/org/clone",
        ssh_url: input.remoteUrl,
      }),
    );
  });
  try {
    await mkdir(home);
    await writeFile(
      root + "/gh",
      '#!/bin/sh\n[ "$1 $2" = "config get" ] && echo "$FIX/socket"\n',
      { mode: 0o755 },
    );
    api.listen(root + "/socket");
    await once(api, "listening");
    await mkdir(work);
    git(work, "init", "-qb", "main");
    await writeFile(work + "/note", "from clone");
    await writeFile(work + "/favicon.svg", "<svg>checkout</svg>");
    git(work, "add", "note", "favicon.svg");
    git(
      work,
      "-c",
      "user.name=Test",
      "-c",
      "user.email=t@localhost",
      "commit",
      "-qm",
      "base",
    );
    git(work, "clone", "--bare", "-q", work, repo);
    await writeFile(
      root + "/ssh",
      `#!/bin/sh
if [ -f "$FIX/fail" ]; then echo "fatal: example failure" >&2;exit 1;fi
if [ -f "$FIX/hold" ]; then
 touch "$FIX/begun"
 while [ ! -f "$FIX/progress" ];do sleep .05;done
 printf 'Filtering content:  30%% (3/10), 9 MiB/s\\r' >&2
 while [ -f "$FIX/hold" ];do sleep .05;done
fi
exec /usr/bin/git upload-pack "$FIX/remote.git"
`,
      { mode: 0o755 },
    );
    await withServer(
      binary,
      home,
      async (db, url, auth) => {
        const ws = await connect(auth),
          stream = ws.stream("subscribeProjectClones", {});
        const latest = () =>
          stream.list.at(-1)?.find((x) => x.projectId === "example");
        const phase = (p) =>
          until(
            () => {
              const x = latest();
              return x?.phase === p && x;
            },
            p + " " + binary,
          );
        try {
          save(
            "initial snapshot",
            await until(() => stream.list[0], "initial snapshot"),
          );
          await start(auth, {}, "missing fields");
          await start(auth, { ...input, createdAt: 2 }, "invalid timestamp");
          await action(auth, "retry", "absent", "retry missing");
          await action(auth, "cancel", "absent", "cancel missing");
          const scopes = db
            .prepare("select scopes from auth_sessions")
            .get().scopes;
          db.prepare("update auth_sessions set scopes=?").run(
            '["orchestration:read"]',
          );
          await start(auth, input, "start without write");
          await action(auth, "cancel", "example", "cancel without write");
          await action(auth, "retry", "example", "retry without write");
          assert(!existsSync(dest));
          db.prepare("update auth_sessions set scopes=?").run(
            '["source-control:write"]',
          );
          await call(
            auth,
            "subscribeProjectClones",
            {},
            "subscribe without read",
          );
          db.prepare("update auth_sessions set scopes=?").run(scopes);
          const pending = ws.stream("projectClone.start", {
            ...input,
            provider: "github",
            repository: "org/clone",
            destinationPath: root + "/waiting",
          });
          try {
            await until(
              () => lookupURL === "/repos/org/clone",
              "pending GitHub lookup",
            );
            const queued = ws.stream("projectClone.start", {
              ...input,
              projectId: "queued",
              remoteUrl: repo,
              destinationPath: root + "/queued",
            });
            await delay(100);
            queued.stop();
            await until(queued.exit, "interrupt waiting action");
            assert(queued.exit().cause.some((x) => x._tag === "Interrupt"));
            save("queued interruption", !existsSync(root + "/queued"));
            pending.stop();
            await until(pending.exit, "interrupt lookup");
            save("interrupted lookup creates no project", projectRows(db));
          } finally {
            gate.resolve();
          }
          await writeFile(root + "/hold", "");
          await start(
            auth,
            { ...input, provider: "github", repository: "org/clone" },
            "start with GitHub repository metadata",
          );
          await until(() => existsSync(root + "/begun"), "started " + binary);
          observe("running", await phase("running"));
          save("project exists during transfer", projectRows(db));
          await action(auth, "retry", "example", "retry while running");
          await start(
            auth,
            { ...input, destinationPath: root + "/other" },
            "same project already running",
          );
          await start(
            auth,
            { ...input, projectId: "other" },
            "same nonempty destination",
          );
          await launch(auth, "launch while running");
          await writeFile(dest + "/favicon.svg", "<svg>incomplete</svg>");
          await icon(auth, "favicon withheld during checkout");
          await rm(dest + "/favicon.svg");
          await writeFile(root + "/progress", "");
          observe(
            "checkout progress",
            await until(() => {
              const x = latest();
              return x?.percent === 30 && x;
            }, "30 percent"),
          );
          await mkdir(dest + "/.git/lfs/incomplete", { recursive: true });
          await writeFile(
            dest + "/.git/lfs/incomplete/object",
            Buffer.alloc(1048576),
          );
          observe(
            "LFS byte progress",
            await until(() => {
              const x = latest();
              return x?.detail?.includes("1.0 MiB in progress") && x;
            }, "LFS"),
          );
          for (let i = 0; i < 260 && !latest()?.stalled; i++) await delay(100);
          assert.equal(latest().stalled, true);
          observe("stalled transfer", latest());
          await action(auth, "cancel", "example", "cancel during SSH");
          observe("cancelled", await phase("cancelled"));
          save("contents after cancel", await readdir(dest));
          await action(auth, "cancel", "example", "cancel twice");
          await launch(auth, "launch after cancellation");
          await writeFile(dest + "/keep", "user data");
          await action(
            auth,
            "retry",
            "example",
            "retry protects unrelated file",
          );
          assert.equal(await readFile(dest + "/keep", "utf8"), "user data");
          await rm(dest + "/keep");
          await rm(root + "/hold");
          await writeFile(root + "/fail", "");
          await action(auth, "retry", "example", "retry into failure");
          observe("failed", await phase("failed"));
          await action(auth, "cancel", "example", "cancel failed clone");
          save("project retained after failure", projectRows(db));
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
        save(
          "restart clears clone snapshots",
          await firstFrame(auth, "subscribeProjectClones", {}),
        );
        await action(auth, "retry", "example", "retry forgotten clone");
        save("restart preserves project", projectRows(db));
        await rm(root + "/fail");
        const ws = await connect(auth),
          stream = ws.stream("subscribeProjectClones", {});
        try {
          await start(
            auth,
            {
              ...input,
              projectId: "replacement",
              title: "New title",
              remoteUrl: repo,
            },
            "restart reuses project owner",
          );
          const done = await until(
            () => stream.list.flat().findLast((x) => x.phase === "done"),
            "completed clone",
          );
          observe("done", done);
          assert.equal(done.percent, 100);
          await until(
            () =>
              db
                .prepare(
                  "select 1 from orchestration_events where command_id=?",
                )
                .get("project-clone-done:example"),
            "enrichment mutation",
          );
          await icon(auth, "completed checkout favicon");
          save("project after success", projectRows(db));
          save("checkout contents", [
            git(dest, "rev-parse", "HEAD"),
            await readFile(dest + "/note", "utf8"),
          ]);
          save(
            "durable events",
            db
              .prepare(
                "select event_type,command_id,stream_id from orchestration_events where aggregate_kind='project' order by sequence",
              )
              .all(),
          );
          await action(auth, "cancel", "example", "cancel completed clone");
          await action(auth, "retry", "example", "retry completed clone");
          for (let i = 0; i < 340 && stream.list.at(-1)?.length; i++)
            await delay(100);
          assert.deepEqual(stream.list.at(-1), []);
          save("completed snapshot expires", stream.list.at(-1));
          await call(
            auth,
            "projects.mutate",
            {
              type: "project.delete",
              projectId: "example",
              commandId: "delete-clone",
            },
            "delete project",
          );
          save(
            "successful checkout survives deletion",
            await readFile(dest + "/note", "utf8"),
          );
          await rm(root + "/begun");
          await writeFile(root + "/hold", "");
          const active = {
            ...input,
            projectId: "doomed",
            remoteUrl:
              "ssh://test:EXAMPLE@github.com/example/clone?token=HIDDEN",
            destinationPath: root + "/partial",
          };
          const created = await start(
            auth,
            active,
            "start with private remote",
          );
          assert(!JSON.stringify(created).match(/EXAMPLE|HIDDEN/));
          await until(
            () => existsSync(root + "/begun"),
            "active clone before delete",
          );
          const before = await firstFrame(auth, "subscribeProjectClones", {});
          assert(!JSON.stringify(before).match(/EXAMPLE|HIDDEN/));
          save(
            "active before HTTP delete",
            before.map((x) => [x.projectId, x.phase, x.remoteUrl]),
          );
          const second = {
            ...input,
            projectId: "second",
            destinationPath: root + "/other-active",
          };
          const otherClient = await connect(auth);
          const incoming = otherClient.stream("subscribeProjectClones", {});
          await until(() => incoming.list.length, "observe from second client");
          const extra = await otherClient.call("projectClone.start", second);
          assert.equal(extra._tag, "Success");
          otherClient.close();
          await until(
            () => stream.list.at(-1)?.length === 2,
            "two active clones",
          );
          save(
            "two concurrent clones in insertion order",
            stream.list.at(-1).map((x) => [x.projectId, x.phase]),
          );
          const replies = await Promise.all([
            firstFrame(auth, "projectClone.cancel", { projectId: "second" }),
            firstFrame(auth, "projectClone.cancel", { projectId: "second" }),
          ]);
          save(
            "two racing cancellations",
            replies.map((x) => x.value.applied).sort(),
          );
          assert.deepEqual(replies.map((x) => x.value.applied).sort(), [
            false,
            true,
          ]);
          await start(
            auth,
            { ...second, projectId: "replacement-two" },
            "supersede cancelled clone and reuse its project",
          );
          await action(auth, "cancel", "second", "cancel replacement");
          const activeTime = Date.now();
          await delay(121000);
          const afterBudget = await firstFrame(
            auth,
            "subscribeProjectClones",
            {},
          );
          assert(Date.now() - activeTime >= 120000);
          const phases = afterBudget.map((x) => [
            x.projectId,
            x.phase,
            x.stalled,
          ]);
          assert.deepEqual(phases, [
            ["doomed", "running", true],
            ["second", "cancelled", false],
          ]);
          save("tracked transfer outlives synchronous timeout", phases);
          const deleted = await fetch(auth.base + "/api/projects/mutate", {
            method: "POST",
            headers: {
              cookie: auth.cookie,
              "content-type": "application/json",
              "x-t3-orchestration-protocol": "2",
            },
            body: JSON.stringify({
              type: "project.delete",
              projectId: "doomed",
              commandId: "delete-active",
            }),
          });
          save("delete active project via HTTP", deleted.status);
          assert.equal(deleted.status, 200);
          save(
            "partial checkout discarded",
            await readdir(active.destinationPath),
          );
          save(
            "active clone forgotten",
            (await firstFrame(auth, "subscribeProjectClones", {})).map((x) => [
              x.projectId,
              x.phase,
            ]),
          );
        } finally {
          ws.close();
        }
      },
      env,
    );
    return observations;
  } finally {
    gate.resolve();
    if (api.listening) {
      api.close();
      await once(api, "close");
    }
    await rm(root, { recursive: true, force: true });
  }
}
const binaries = process.argv.slice(2).map((x) => path.resolve(x));
const [upstream, go] = await Promise.all(binaries.map(exercise));
for (let i = 0; i < upstream.length; i++)
  assert.deepEqual(go[i], upstream[i], upstream[i][0]);
assert.equal(go.length, upstream.length);
console.log(
  go.length +
    " project clone RPC, subscription, filesystem and database observations matched",
);
