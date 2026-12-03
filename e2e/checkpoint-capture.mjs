// Drive a real Git worktree through the two released server entry points.
import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, readFileSync } from "node:fs";
import {
  mkdir,
  mkdtemp,
  realpath,
  readFile,
  writeFile,
  rm,
} from "node:fs/promises";
import os from "node:os";
import { createRequire } from "node:module";
import { DatabaseSync } from "node:sqlite";
import path from "node:path";
import { connect, firstFrame, withServer, until } from "./server-fixture.mjs";

const released = process.argv.slice(2);
assert.equal(released.length, 2);
const realGit = execFileSync("sh", ["-c", "command -v git"], {
  encoding: "utf8",
}).trim();

const turnDiff = "orchestration.getTurnDiff",
  fullDiff = "orchestration.getFullThreadDiff";
async function compareQueries(c, kind) {
  const cp = { threadId: "cp", fromTurnCount: 0, toTurnCount: 1 };
  const first = await c.call(turnDiff, cp);
  assert.equal(first._tag, "Success", JSON.stringify(first.cause));
  const result = first.value;
  const full = await c.call(fullDiff, { threadId: "cp", toTurnCount: 1 });
  assert.deepEqual(first, full);
  const digest = (text) => createHash("sha256").update(text).digest("hex");
  if (kind === "plain") {
    assert.equal(result.diff, "");
    assert.equal(result.repositories, undefined);
  } else assert.ok(result.diff.includes("diff --git"));
  if (kind === "large") {
    assert.ok(result.diff.endsWith("\n\n[truncated]"));
    assert.ok(Buffer.byteLength(result.diff) <= 10_000_000);
  }
  if (kind === "switch") assert.ok(!result.diff.includes("branch-file"));
  if (kind === "pull") assert.ok(!result.diff.includes("unrelated-upstream"));
  if (kind === "multi")
    assert.deepEqual(
      result.repositories.map((r) => r.name),
      ["active", "dirty", "sub"],
    );
  const hashes = (v) => ({
    ...v,
    diff: digest(v.diff),
    repositories: v.repositories?.map((r) => ({ ...r, diff: digest(r.diff) })),
  });
  const seen = { diff: hashes(result) };
  const second = await c.call(turnDiff, { ...cp, ignoreWhitespace: false });
  assert.equal(second._tag, "Success");
  seen.exact = hashes(second.value);
  if (kind === "git") {
    for (const [key, tag, args] of [
      ["next", turnDiff, { ...cp, fromTurnCount: 1, toTurnCount: 2 }],
      ["all", fullDiff, { threadId: "cp", toTurnCount: 2 }],
      ["missing", fullDiff, { threadId: "unknown", toTurnCount: 1 }],
      [
        "zero",
        turnDiff,
        { threadId: "unknown", fromTurnCount: 2, toTurnCount: 2 },
      ],
      ["badRange", turnDiff, { ...cp, fromTurnCount: 2 }],
      ["unavailable", turnDiff, { ...cp, toTurnCount: 3 }],
      ["invalid", turnDiff, { ...cp, ignoreWhitespace: null }],
    ]) {
      seen[key] = await c.call(tag, args);
    }
  }
  return seen;
}
async function inspectTurnInBrowser(auth, upstream) {
  const { chromium } = createRequire(
    path.resolve(upstream, "node_modules/.pnpm/node_modules/package.json"),
  )("playwright");
  const browser = await chromium.launch({
    executablePath: process.env.CHROMIUM_EXECUTABLE,
  });
  try {
    const context = await browser.newContext({
      viewport: { width: 1600, height: 1050 },
    });
    await context.route("**/*", (r) =>
      new URL(r.request().url()).origin === auth.base
        ? r.continue()
        : r.abort(),
    );
    const eq = auth.cookie.indexOf("=");
    await context.addCookies([
      {
        name: auth.cookie.slice(0, eq),
        value: auth.cookie.slice(eq + 1),
        url: auth.base,
        httpOnly: true,
      },
    ]);
    const page = await context.newPage();
    page.setDefaultTimeout(10000);
    const requests = [];
    page.on("websocket", (ws) =>
      ws.on("framesent", ({ payload }) => {
        const f = JSON.parse(payload);
        if (f.tag === fullDiff) requests.push(f.payload);
      }),
    );
    await page.goto(auth.base, { waitUntil: "domcontentloaded" });
    await page.getByText("Capture", { exact: true }).first().click();
    await page.getByText("second prompt", { exact: true }).first().waitFor();
    await page
      .getByRole("button", { name: /^Changes/ })
      .last()
      .click();
    await page.getByRole("button", { name: /^Diff scope:/ }).click();
    await page.getByRole("menuitem", { name: "Turn", exact: true }).hover();
    await page.getByRole("menuitemradio", { name: /Turn 1/ }).click();
    await page.getByText("tracked", { exact: true }).first().waitFor();
    await page
      .getByRole("button", { name: "Expand tracked", exact: true })
      .click();
    await page.getByText("extra", { exact: true }).first().waitFor();
    return await until(
      () => requests.find((p) => p.threadId === "cp" && p.toTurnCount === 1),
      "turn patch from embedded client",
    );
  } finally {
    await browser.close();
  }
}
async function workflow(binary, kind, tmp) {
  const isRepo = kind !== "plain",
    sparse = kind === "sparse",
    lfs = kind === "lfs",
    multi = kind === "multi",
    ignoredSubdir = kind === "ignored";
  await mkdir(tmp, { recursive: true });
  const cwd = path.join(tmp, "workspace"),
    bin = path.join(tmp, "bin"),
    home = path.join(tmp, "home");
  const gate = path.join(tmp, "turn"),
    captureGate = path.join(tmp, "capture"),
    log = path.join(tmp, "native");
  const seen = {};
  const git = (...args) =>
    execFileSync(realGit, ["-C", cwd, ...args], { encoding: "utf8" }).trimEnd();
  const file = (name, value) => writeFile(path.join(cwd, name), value);
  try {
    for (const dir of [cwd, bin, home]) await mkdir(dir);
    await writeFile(
      path.join(bin, "codex"),
      "#!" +
        process.execPath +
        "\n" +
        (await readFile(
          new URL("./fixtures/codex-attachments.mjs", import.meta.url),
          "utf8",
        )),
      { mode: 0o755 },
    );
    if (isRepo) {
      if (ignoredSubdir) git("-C", tmp, "init", "-q");
      else git("init", "-q");
      const filter = path.join(bin, "checkpoint-filter");
      await writeFile(
        filter,
        `#!/bin/sh
if [ -n "$GIT_QUARANTINE_PATH" ] && [ -f "${gate}" ]; then
  : > "${captureGate}.enter"
  while [ ! -f "${captureGate}" ]; do sleep 0.05; done
fi
cat
`,
        { mode: 0o755 },
      );
      git("config", "filter.fixture.clean", '"' + filter + '"');
      await file(".gitattributes", "tracked filter=fixture\n");
      git("config", "user.name", "Fixture");
      git("config", "user.email", "fixture@example.test");
      await file(".gitignore", "ignored\n");
      await file("tracked", "head\n");
      await file("removed", "delete me\n");
      if (sparse) {
        await mkdir(path.join(cwd, "other"));
        await file("other/excluded", "unchanged out of cone\n");
        await mkdir(path.join(cwd, "selected"));
        await file("selected/visible", "visible\n");
      }
      if (lfs) {
        git("config", "lfs.storage", "alternate cache ");
        git("config", "filter.lfs.clean", "git-lfs clean -- %f");
        git("config", "filter.lfs.required", "true");
        await file(
          ".gitattributes",
          "tracked filter=fixture\nlarge filter=lfs\n",
        );
      }
      git("add", ".");
      git("commit", "-qm", "initial");
      if (kind === "switch") {
        const original = git("branch", "--show-current");
        git("switch", "-qc", "feature");
        await file("branch-file", "feature only\n");
        git("add", "branch-file");
        git("commit", "-qm", "feature commit");
        git("switch", "-q", original);
      }

      if (ignoredSubdir) {
        await writeFile(path.join(tmp, ".gitignore"), "/workspace/\n");
        git("-C", tmp, "add", ".gitignore");
        git("-C", tmp, "commit", "-qm", "ignore workspace");
        await file("forced", "staged\n");
        git("add", "-f", "forced");
        await file("forced", "before forced\n");
      }
      if (sparse)
        git("sparse-checkout", "set", "--cone", "--sparse-index", "selected");
      await file("tracked", "index\n");
      git("add", "-f", "tracked");
      await file("tracked", "before\n");
      await file("ignored", "ignored before\n");
      if (kind === "pull") {
        const upstream = path.join(tmp, "upstream");
        git("clone", "-q", "--no-local", cwd, upstream);
        git("-C", upstream, "config", "user.name", "Remote");
        git("-C", upstream, "config", "user.email", "remote@example.test");
        git("remote", "add", "origin", upstream);
      }
      if (multi) {
        for (const name of ["active", "dirty", "idle", "sub"]) {
          const p = path.join(cwd, name);
          await mkdir(p);
          const sub = (...args) => git("-C", p, ...args);
          sub("init", "-q");
          sub("config", "user.name", "Fixture");
          sub("config", "user.email", "fixture@example.test");
          await file(name + "/content", "head\n");
          sub("add", ".");
          sub("commit", "-qm", "folder");
        }
        await file(
          ".gitmodules",
          '[submodule "sub"]\n path = sub\n url = ../sub\n',
        );
        git("-c", "advice.addEmbeddedRepo=false", "add", ".gitmodules", "sub");
        git("commit", "--only", "-qm", "pin submodule", ".gitmodules", "sub");
        await file("dirty/content", "changes before turn\n");
      }
    }
    const env = {
      PATH: bin + path.delimiter + process.env.PATH,
      T3GO_FIXTURE_GATE: gate,
      T3GO_FIXTURE_NEXT_GATE: gate + ".next",
      T3GO_FIXTURE_LOG: log,
    };
    await withServer(
      binary,
      home,
      async (db, http, auth) => {
        const c = await connect(auth);
        try {
          const ok = async (tag, p) => {
            const r = await c.call(tag, p);
            assert.equal(r._tag, "Success", JSON.stringify(r));
            return r.value;
          };
          await ok("projects.mutate", {
            type: "project.create",
            commandId: "p",
            projectId: "p",
            title: "Checkpoints",
            workspaceRoot: cwd,
          });
          await ok("orchestration.launchThread", {
            threadId: "cp",
            commandId: "launch",
            projectId: "p",
            title: "Capture",
            modelSelection: { instanceId: "codex", model: "fixture" },
            runtimeMode: "auto",
            interactionMode: "default",
            workspaceStrategy: { type: "root" },
            initialMessage: {
              messageId: "hello",
              text: "first prompt",
              attachments: [],
            },
          });
          const status = (ordinal) =>
            db
              .prepare(
                "SELECT status FROM orchestration_v2_projection_runs WHERE ordinal=?",
              )
              .get(ordinal)?.status;
          const capture = (ordinal) =>
            db
              .prepare(
                "SELECT status FROM orchestration_v2_effect_outbox WHERE effect_id=?",
              )
              .get("effect:checkpoint.capture:run:thread:cp:ordinal:" + ordinal)
              ?.status;
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE status='running'",
                )
                .get(),
            "native turn started",
          );
          if (isRepo) {
            const baseline = git(
              "for-each-ref",
              "--format=%(refname)",
              "refs/t3/orchestration-v2/checkpoints",
            );
            assert.ok(baseline.endsWith("/ordinal/0"));
            seen.before = git("show", baseline + ":./tracked");
            assert.equal(seen.before, "before");
            await file("tracked", "after\nextra\n");
            await rm(path.join(cwd, "removed"));
            await file("tab\tfile", "new\n");
            await file("ignored", "new secret\n");
            if (kind === "switch") git("switch", "-q", "feature");
            if (kind === "pull") {
              const upstream = path.join(tmp, "upstream");
              await writeFile(
                path.join(upstream, "unrelated-upstream"),
                "remote only\n",
              );
              git("-C", upstream, "add", ".");
              git("-C", upstream, "commit", "-qm", "import upstream change");
              git("fetch", "-q", "origin");
              git("merge", "-q", "--ff-only", "FETCH_HEAD");
            }
            if (kind === "large")
              await file("large", "\u5f88\u957f\u7684\u884c\n".repeat(820000));
            if (ignoredSubdir) await file("forced", "after forced\n");
            if (lfs) await file("large", "fixture LFS data\n");
            if (multi) {
              for (const name of ["active", "dirty", "sub"])
                await file(name + "/content", "after\nchange\n");
            }
          }
          await writeFile(gate, "go");
          if (isRepo) {
            await until(
              () => existsSync(captureGate + ".enter"),
              "Git snapshot after turn",
            );
            seen.ending = [status(1), capture(1)];
            await ok("orchestration.dispatchCommand", {
              type: "message.dispatch",
              threadId: "cp",
              commandId: "send",
              messageId: "next",
              text: "second prompt",
              createdBy: "user",
              creationSource: "web",
              dispatchMode: { type: "queue_after_active" },
              attachments: [],
            });
            seen.queued = status(2);
            assert.equal(seen.queued, "queued");
            assert.equal(
              readFileSync(log, "utf8")
                .split("\n")
                .filter((x) => x.startsWith('["turn/start"')).length,
              1,
            );
            if (kind === "stop") {
              await ok("orchestration.dispatchCommand", {
                type: "thread.stop",
                threadId: "cp",
                commandId: "stop",
                reason: "stop while saving",
              });
              await writeFile(captureGate, "go");
              await until(
                () => capture(1) === "succeeded",
                "checkpoint after Stop",
              );
              seen.finalStates = [status(1), status(2)];
              assert.deepEqual(seen.finalStates, ["interrupted", "queued"]);
              seen.items = db
                .prepare(
                  "SELECT type,json_extract(payload_json,'$.parentItemId') parent,json_extract(payload_json,'$.message') message FROM orchestration_v2_projection_turn_items WHERE type IN ('run_interrupt_request','run_interrupt_result') ORDER BY ordinal",
                )
                .all();
              seen.events = db
                .prepare(
                  "SELECT event_type FROM orchestration_events WHERE command_id LIKE 'command:effect:checkpoint.capture:%' ORDER BY sequence",
                )
                .all();
              seen.diff = await c.call(turnDiff, {
                threadId: "cp",
                fromTurnCount: 0,
                toTurnCount: 1,
              });
              assert.equal(seen.diff._tag, "Failure");
              return;
            }
            if (kind === "crash" || kind === "legacy") {
              process.kill(auth.pid, "SIGKILL");
              return;
            }
            await writeFile(captureGate, "go");
          }
          await until(
            () => capture(1) === "succeeded",
            "committed first checkpoint",
          );
          if (isRepo) {
            await until(() => status(2) === "running", "second turn");
            await writeFile(gate + ".next", "go");
            await until(() => capture(2) === "succeeded", "second capture");
          }
          seen.queries = await compareQueries(c, kind);
          if (kind === "git" && process.env.T3GO_CHECKPOINT_BROWSER)
            seen.browser = await inspectTurnInBrowser(
              auth,
              process.env.T3GO_CHECKPOINT_BROWSER,
            );
          if (kind === "git") {
            const q = { threadId: "cp", fromTurnCount: 0, toTurnCount: 1 };
            const ref = db
              .prepare(
                "SELECT json_extract(payload_json,'$.ref') ref FROM orchestration_v2_projection_checkpoints WHERE app_run_ordinal=1",
              )
              .get().ref;
            const oid = git("rev-parse", ref);
            git("update-ref", "-d", ref);
            try {
              seen.missingGitRef = await c.call(turnDiff, q);
              assert.equal(seen.missingGitRef._tag, "Failure");
            } finally {
              git("update-ref", ref, oid);
            }
            db.exec(
              "UPDATE orchestration_v2_projection_runs SET status='invalid' WHERE ordinal=2",
            );
            try {
              seen.corrupt = await c.call(fullDiff, q);
              assert.equal(seen.corrupt._tag, "Failure");
            } finally {
              db.exec(
                "UPDATE orchestration_v2_projection_runs SET status='completed' WHERE ordinal=2",
              );
            }
            const scopes = db
              .prepare(
                "SELECT scopes FROM auth_sessions WHERE revoked_at IS NULL LIMIT 1",
              )
              .get().scopes;
            try {
              db.prepare("UPDATE auth_sessions SET scopes=?").run("[]");
              seen.denied = await firstFrame(auth, turnDiff, {
                threadId: "cp",
                fromTurnCount: 0,
                toTurnCount: 0,
              });
            } finally {
              db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
            }
          }
          seen.checkpoints = db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_checkpoints ORDER BY ordinal_within_scope,scope_id",
            )
            .all()
            .map((r) => {
              const p = JSON.parse(r.payload_json);
              assert.ok(Date.parse(p.capturedAt));
              delete p.capturedAt;
              return p;
            });
          seen.runs = db
            .prepare(
              "SELECT run_id,status,json_extract(payload_json,'$.checkpointId') checkpoint FROM orchestration_v2_projection_runs ORDER BY ordinal",
            )
            .all();
          seen.events = db
            .prepare(
              "SELECT command_id,event_type,metadata_json,json_extract(payload_json,'$.ordinal') ordinal FROM orchestration_events WHERE command_id LIKE 'command:effect:checkpoint.capture:%' ORDER BY sequence",
            )
            .all()
            .map((r) => ({ ...r, metadata_json: JSON.parse(r.metadata_json) }));
          seen.receipts = db
            .prepare(
              "SELECT command_id,command_type,status FROM orchestration_command_receipts WHERE command_type='checkpoint.capture' ORDER BY rowid",
            )
            .all();
          seen.items = db
            .prepare(
              "SELECT turn_item_id,ordinal,json_extract(payload_json,'$.checkpointId') id FROM orchestration_v2_projection_turn_items WHERE type='checkpoint' ORDER BY ordinal",
            )
            .all();
          if (isRepo) {
            const cp = seen.checkpoints.find((p) => p.appRunOrdinal === 1);
            if (multi) {
              seen.folders = db
                .prepare(
                  "SELECT scope_id,kind,parent_scope_id,ordinal_within_parent,advances_app_run_count,payload_json FROM orchestration_v2_projection_checkpoint_scopes WHERE kind='manual' ORDER BY scope_id",
                )
                .all()
                .map((r) => {
                  const p = JSON.parse(r.payload_json);
                  assert.ok(Date.parse(p.createdAt));
                  delete p.createdAt;
                  return { ...r, payload_json: p };
                });
              assert.deepEqual(
                seen.folders.map((r) => r.payload_json.label),
                ["active", "dirty", "sub"],
              );
              seen.baselines = [];
              for (const { payload_json: scope } of seen.folders) {
                const checkpoints = seen.checkpoints.filter(
                  (p) => p.scopeId === scope.id,
                );
                assert.equal(checkpoints.length, 2);
                assert.deepEqual(checkpoints[1].files, [
                  {
                    path: "content",
                    kind: "modified",
                    additions: 2,
                    deletions: 1,
                  },
                ]);
                const baseline = git(
                  "-C",
                  scope.cwd,
                  "show",
                  checkpoints[0].ref + ":content",
                );
                assert.equal(
                  baseline,
                  scope.label === "dirty" ? "changes before turn" : "head",
                );
                seen.baselines.push(baseline);
              }
              assert.equal(
                git(
                  "-C",
                  path.join(cwd, "idle"),
                  "for-each-ref",
                  "--format=%(refname)",
                  "refs/t3",
                ),
                "",
              );
            }
            if (kind === "switch") {
              const parents = git("log", "-1", "--format=%P", cp.ref).split(
                " ",
              );
              assert.equal(parents.length, 2);
              seen.landed = git("log", "-1", "--format=%s", parents[0]);
              assert.equal(seen.landed, "feature commit");
              seen.turnStart = git("show", parents[1] + ":tracked");
              assert.equal(seen.turnStart, "before");
            }
            seen.tree = git("ls-tree", "-r", "--name-only", cp.ref);
            seen.index = git("show", ":./tracked");
            assert.equal(seen.index, "index");
            seen.head = git("show", "HEAD:./tracked");
            assert.equal(seen.head, "head");
            seen.content = git("show", cp.ref + ":./tracked");
            seen.author = git("log", "-1", "--format=%an <%ae>", cp.ref);
            assert.equal(cp.status, "ready");
            assert.deepEqual(
              cp.files.map((f) => f.path),
              ignoredSubdir
                ? ["workspace/forced", "workspace/removed", "workspace/tracked"]
                : [
                    ...(lfs || kind === "large" ? ["large"] : []),
                    "removed",
                    "tab\tfile",
                    "tracked",
                  ],
            );
            if (sparse) {
              assert.equal(existsSync(path.join(cwd, "other/excluded")), false);
              seen.outsideCone = git("show", cp.ref + ":other/excluded");
              assert.equal(seen.outsideCone, "unchanged out of cone");
            }
            if (lfs) {
              const pointer = git("show", cp.ref + ":large");
              const oid = pointer.match(/oid sha256:([0-9a-f]{64})/)[1];
              seen.pointer = pointer;
              seen.lfsContents = readFileSync(
                path.join(
                  cwd,
                  ".git",
                  "alternate cache ",
                  "objects",
                  oid.slice(0, 2),
                  oid.slice(2, 4),
                  oid,
                ),
                "utf8",
              );
              assert.equal(seen.lfsContents, "fixture LFS data\n");
            }
          } else
            assert.ok(seen.checkpoints.every((p) => p.status === "missing"));
        } finally {
          await writeFile(captureGate, "go");
          c.close();
        }
      },
      env,
    );
    if (kind === "stop") return seen;
    if (kind === "crash" || kind === "legacy") {
      if (kind === "legacy") {
        const db = new DatabaseSync(path.join(home, "userdata/statev2.sqlite"));
        try {
          for (const [table, id] of [
            ["runs", "ordinal=1"],
            ["nodes", "run_id='run:thread:cp:ordinal:1'"],
          ]) {
            db.exec(
              "UPDATE orchestration_v2_projection_" +
                table +
                " SET status='waiting', completed_at=NULL, payload_json=json_set(payload_json,'$.status','waiting','$.completedAt',NULL) WHERE " +
                id,
            );
          }
        } finally {
          db.close();
        }
      }
      await withServer(
        binary,
        home,
        async (db) => {
          const effect = () =>
            db
              .prepare(
                "SELECT status,attempt_count,lease_owner FROM orchestration_v2_effect_outbox WHERE effect_type='checkpoint.capture'",
              )
              .get();
          await until(
            () => effect()?.status === "succeeded",
            "reclaimed capture after process loss",
          );
          seen.recoveredEffect = effect();
          assert.equal(seen.recoveredEffect.attempt_count, 2);
          seen.held = db
            .prepare(
              "SELECT status,json_extract(payload_json,'$.queueHeld') held FROM orchestration_v2_projection_runs WHERE ordinal=2",
            )
            .get();
          assert.deepEqual({ ...seen.held }, { status: "queued", held: 1 });
          const cp = JSON.parse(
            db
              .prepare(
                "SELECT payload_json FROM orchestration_v2_projection_checkpoints WHERE app_run_ordinal=1",
              )
              .get().payload_json,
          );
          seen.content = git("show", cp.ref + ":./tracked");
          assert.equal(seen.content, "after\nextra");
          seen.events = db
            .prepare(
              "SELECT event_type FROM orchestration_events WHERE command_id LIKE 'command:effect:checkpoint.capture:%' ORDER BY sequence",
            )
            .all();
          assert.deepEqual(
            seen.events.map((e) => e.event_type),
            [
              "checkpoint.captured",
              "checkpoint.captured",
              "turn-item.updated",
              "run.updated",
              ...(kind === "legacy" ? ["node.updated"] : []),
            ],
          );
        },
        env,
      );
      return seen;
    }
    const offline = new DatabaseSync(
      path.join(home, "userdata/statev2.sqlite"),
    );
    try {
      offline.exec(
        "UPDATE orchestration_v2_effect_outbox SET status='pending',completed_at=NULL,available_at='2000-01-01T00:00:00.000Z' WHERE effect_type='checkpoint.capture'",
      );
    } finally {
      offline.close();
    }
    await withServer(
      binary,
      home,
      async (db, http, auth) => {
        await until(
          () =>
            !db
              .prepare(
                "SELECT 1 FROM orchestration_v2_effect_outbox WHERE effect_type='checkpoint.capture' AND status!='succeeded'",
              )
              .get(),
          "replay after restart",
        );
        seen.replay = db
          .prepare(
            "SELECT count(*) n FROM orchestration_events WHERE command_id LIKE 'command:effect:checkpoint.capture:%'",
          )
          .get().n;
        assert.equal(seen.replay, seen.events.length);
        if (kind === "git") {
          const c = await connect(auth);
          try {
            assert.deepEqual(await compareQueries(c, kind), seen.queries);
          } finally {
            c.close();
          }
        }
      },
      env,
    );
    return seen;
  } finally {
    await rm(tmp, { recursive: true, force: true });
  }
}
const hasLFS =
  spawnSync(realGit, ["lfs", "version"], { stdio: "ignore" }).status === 0;
for (const repo of [
  "legacy",
  "stop",
  "switch",
  "pull",
  "large",
  "ignored",
  "crash",
  "multi",
  "plain",
  "git",
  "sparse",
  ...(hasLFS ? ["lfs"] : []),
]) {
  const tmp = await realpath(
    await mkdtemp(path.join(os.tmpdir(), "checkpoint-e2e-")),
  );
  const expected = await workflow(released[0], repo, tmp),
    actual = await workflow(released[1], repo, tmp);
  for (const key of Object.keys(expected))
    assert.deepEqual(actual[key], expected[key], key);
  console.log(
    repo +
      " workspace matched " +
      Object.keys(expected).length +
      " observations",
  );
}
