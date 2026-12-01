// Compare rewind admission, native history, working files and persistent audit records.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  mkdtemp,
  mkdir,
  readFile,
  realpath,
  rm,
  symlink,
  writeFile,
} from "node:fs/promises";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import os from "node:os";
import { createRequire } from "node:module";
import { connect, until, withServer } from "./server-fixture.mjs";

async function rewindFromBrowser(auth, files) {
  const { chromium } = createRequire(
    path.resolve(
      process.env.T3GO_CHECKPOINT_BROWSER,
      "node_modules/.pnpm/node_modules/package.json",
    ),
  )("playwright");
  const browser = await chromium.launch({
    executablePath: process.env.CHROMIUM_EXECUTABLE,
  });
  try {
    const context = await browser.newContext({
      viewport: { width: 1600, height: 1000 },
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
    page.setDefaultTimeout(15000);
    const received = [];
    page.on("websocket", (ws) => {
      ws.on("framesent", ({ payload }) => {
        const m = JSON.parse(payload);
        if (m.payload?.type === "checkpoint.rollback") received.push(m);
      });
      ws.on("framereceived", ({ payload }) => {
        if (typeof payload === "string" && payload.includes('"Failure"'))
          received.push(payload.slice(0, 500));
      });
    });
    await page.goto(auth.base, { waitUntil: "domcontentloaded" });
    await page.getByText("Rewind", { exact: true }).first().click();
    const msg = page.getByText("first", { exact: true }).first();
    await msg.waitFor();
    const dismiss = page.getByRole("button", {
      name: /^Dismiss .*provider error/,
    });
    await page.addLocatorHandler(dismiss.first(), async () => {
      await dismiss.first().click();
    });
    await msg.hover();
    await page
      .getByRole("button", { name: "Edit from here", exact: true })
      .first()
      .click();
    const filesButton = page.getByRole("button", {
      name: "Revert files too",
      exact: true,
    });
    assert.equal(await filesButton.isEnabled(), files);
    await (
      files
        ? filesButton
        : page.getByRole("button", { name: "Revert and keep changes" })
    ).click();
    await page
      .waitForFunction(() =>
        [...document.querySelectorAll("[contenteditable=true]")].some((el) =>
          el.textContent.includes("first"),
        ),
      )
      .catch(async (err) => {
        throw Error(
          err.message +
            " " +
            JSON.stringify(received.slice(-10)) +
            " " +
            (await page.locator("body").innerText()).slice(-2800),
        );
      });
    return "first";
  } finally {
    await browser.close();
  }
}

async function run(binary, mode) {
  const files = mode !== "chat",
    linked = mode === "linked",
    task = linked || mode === "task";
  const tmp = await realpath(
    await mkdtemp(path.join(os.tmpdir(), "rewind-e2e-")),
  );
  const root = path.join(tmp, "repo"),
    home = path.join(tmp, "home"),
    bin = path.join(tmp, "bin"),
    history = path.join(tmp, "history"),
    log = path.join(tmp, "native");
  const result = {};
  try {
    for (const dir of [root, bin, home]) await mkdir(dir);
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
    const git = (...args) =>
      execFileSync("git", ["-C", root, ...args], { encoding: "utf8" }).trim();
    git("init", "-q", "-b", "main");
    await writeFile(path.join(root, "file"), "seed");
    git("add", ".");
    git(
      "-c",
      "user.name=Tester",
      "-c",
      "user.email=t@example.net",
      "commit",
      "-qm",
      "seed",
    );
    const project = linked ? path.join(tmp, "plain") : root;
    if (linked) {
      await mkdir(project);
      await writeFile(path.join(project, "file"), "seed");
    }
    const external = path.join(tmp, "external");
    if (task) {
      await mkdir(external);
      git("-C", external, "init", "-q", "-b", "main");
      await writeFile(path.join(external, "peer"), "original");
      git("-C", external, "add", ".");
      git(
        "-C",
        external,
        "-c",
        "user.name=Tester",
        "-c",
        "user.email=t@example.net",
        "commit",
        "-qm",
        "peer",
      );
    }
    let peer,
      work =
        mode === "managed"
          ? path.join(home, "worktrees", "repo", "topic")
          : files
            ? path.join(tmp, "isolated")
            : root;
    if (files && !task) git("worktree", "add", "-q", "-b", "topic", work);
    let strategy = files
      ? { type: "existing_worktree", worktreePath: work, branch: "topic" }
      : { type: "root" };
    const env = {
      PATH: bin + path.delimiter + process.env.PATH,
      T3GO_FIXTURE_HISTORY: history,
      T3GO_FIXTURE_PARAMS: "1",
      T3GO_FIXTURE_LOG: log,
    };
    await withServer(
      binary,
      home,
      async (db, http, auth) => {
        const c = await connect(auth);
        const call = (type, input) =>
          c.call("orchestration.dispatchCommand", {
            type,
            threadId: "r",
            ...input,
          });
        const ok = (r) => {
          assert.equal(r._tag, "Success", JSON.stringify(r));
          return r.value;
        };
        try {
          ok(
            await c.call("projects.mutate", {
              type: "project.create",
              commandId: "p",
              projectId: "p",
              title: "Rewind project",
              workspaceRoot: project,
              ...(task
                ? { trackedFolders: [{ name: "External", path: external }] }
                : {}),
            }),
          );
          if (task) {
            const tree = ok(
              await c.call("vcs.createWorktree", {
                cwd: project,
                path: null,
                refName: "main",
                newRefName: "topic",
              }),
            ).worktree;
            work = tree.path;
            strategy = {
              type: "existing_worktree",
              worktreePath: work,
              branch: tree.refName,
            };
            const folder = ok(
              await c.call("workspace.taskFolder", { worktreePath: work }),
            ).taskFolder;
            peer = folder.repositories.find(
              (r) => r.repositoryPath === external,
            ).worktreePath;
          }
          ok(
            await c.call("orchestration.launchThread", {
              threadId: "r",
              commandId: "launch",
              projectId: "p",
              title: "Rewind",
              modelSelection: { instanceId: "codex", model: "fixture" },
              runtimeMode: "auto",
              interactionMode: "default",
              workspaceStrategy: strategy,
              initialMessage: {
                messageId: "m1",
                text: "first",
                attachments: [],
              },
            }),
          );
          const captured = (n) =>
            db
              .prepare(
                "SELECT 1 FROM orchestration_v2_effect_outbox WHERE effect_type='checkpoint.capture' AND status='succeeded' AND effect_id=?",
              )
              .get("effect:checkpoint.capture:run:thread:r:ordinal:" + n);
          for (let n = 1; n <= 3; n++) {
            if (n > 1) {
              if (peer) await writeFile(path.join(peer, "peer"), "peer " + n);
              await writeFile(path.join(work, "file"), "turn " + n);
              ok(
                await call("message.dispatch", {
                  commandId: "send" + n,
                  messageId: "m" + n,
                  text: "turn " + n,
                  createdBy: "user",
                  creationSource: "web",
                  dispatchMode: { type: "queue_after_active" },
                  attachments: [],
                }),
              );
            }
            await until(() => captured(n), "capture " + n);
          }
          const cp = db
            .prepare(
              "SELECT scope_id scopeId,checkpoint_id checkpointId FROM orchestration_v2_projection_checkpoints WHERE app_run_ordinal=1",
            )
            .get();
          const send = (id, extra) =>
            call("checkpoint.rollback", { commandId: id, ...cp, ...extra });
          for (const [id, fields] of [
            ["unknown", { checkpointId: "missing" }],
            ["scope", { scopeId: "different" }],
            ...(!files ? [["shared", {}]] : []),
          ]) {
            const r = await send(id, fields);
            assert.equal(r._tag, "Failure");
            result[id] = r;
          }
          if (files) {
            const alias = path.join(tmp, "alias");
            await symlink(work, alias, "dir");
            const row = db
              .prepare(
                "SELECT * FROM orchestration_v2_projection_threads WHERE thread_id='r'",
              )
              .get();
            const other = {
              ...JSON.parse(row.payload_json),
              id: "overlap",
              worktreePath: alias,
              activeProviderThreadId: null,
              archivedAt: row.updated_at,
            };
            db.prepare(
              "INSERT INTO orchestration_v2_projection_threads(thread_id,project_id,title,default_provider,provider_instance_id,runtime_mode,interaction_mode,created_at,updated_at,archived_at,payload_json) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
            ).run(
              "overlap",
              "p",
              row.title,
              row.default_provider,
              row.provider_instance_id,
              row.runtime_mode,
              row.interaction_mode,
              row.created_at,
              row.updated_at,
              row.updated_at,
              JSON.stringify(other),
            );
            try {
              const r = await send("archived-overlap", {});
              assert.equal(r._tag, "Failure", JSON.stringify(r));
              result.archivedOverlap = r;
            } finally {
              db.prepare(
                "DELETE FROM orchestration_v2_projection_threads WHERE thread_id='overlap'",
              ).run();
            }
          }
          const replay = await send("unknown", {});
          assert.equal(replay._tag, "Failure");
          result.rejectedReplay = replay;
          await writeFile(path.join(work, "file"), "edits after capture");
          const checkout = linked ? peer : work;
          await writeFile(path.join(checkout, "staged"), "staged content");
          git("-C", checkout, "add", "staged");
          await writeFile(path.join(checkout, "loose"), "loose content");
          git(
            "-C",
            checkout,
            "config",
            "core.excludesFile",
            path.join(tmp, "ignore"),
          );
          await writeFile(path.join(tmp, "ignore"), "keep-local\n");
          await writeFile(path.join(checkout, "keep-local"), "ignored");
          if (peer) await writeFile(path.join(peer, "peer"), "later user edit");
          if (mode === "managed") {
            git("worktree", "remove", "--force", work);
            await mkdir(work);
            await writeFile(path.join(work, "leftover"), "old file");
          }
          const request = ok(
            await send("rewind", files ? {} : { restoreFiles: false }),
          );
          const status = () =>
            db
              .prepare(
                "SELECT status,last_error FROM orchestration_v2_effect_outbox WHERE command_id='rewind'",
              )
              .get();
          await until(
            () => ["succeeded", "failed"].includes(status()?.status),
            "rewind completion",
          );
          assert.equal(status().status, "succeeded", JSON.stringify(status()));
          const repeat = ok(
            await send("rewind", files ? {} : { restoreFiles: false }),
          );
          assert.deepEqual(request, repeat);
          result.runs = db
            .prepare(
              "SELECT ordinal,status FROM orchestration_v2_projection_runs ORDER BY ordinal",
            )
            .all();
          assert.deepEqual(
            result.runs.map((x) => x.status),
            ["completed", "rolled_back", "rolled_back"],
          );
          result.checkpoints = db
            .prepare(
              "SELECT app_run_ordinal,status FROM orchestration_v2_projection_checkpoints ORDER BY ordinal_within_scope",
            )
            .all();
          if (peer) {
            result.peer = await readFile(path.join(peer, "peer"), "utf8");
            assert.equal(result.peer, "original");
            assert.equal(
              await readFile(path.join(external, "peer"), "utf8"),
              "original",
            );
          }
          result.refs = git("for-each-ref", "--format=%(refname)", "refs/t3/");
          assert(!result.refs.includes("/ordinal/2"));
          result.file = await readFile(path.join(work, "file"), "utf8");
          assert.equal(
            result.file,
            files && !linked ? "seed" : "edits after capture",
          );
          result.workStatus = git("-C", checkout, "status", "--porcelain");
          if (mode === "managed") {
            await assert.rejects(readFile(path.join(work, "leftover")), {
              code: "ENOENT",
            });
            result.branch = git("-C", work, "branch", "--show-current");
            assert.equal(result.branch, "topic");
          } else
            assert.equal(
              await readFile(path.join(checkout, "keep-local"), "utf8"),
              "ignored",
            );
          if (files) {
            assert.equal(result.workStatus, "");
            assert.equal(
              await readFile(path.join(root, "file"), "utf8"),
              "seed",
            );
          }
          result.remaining = JSON.parse(await readFile(history)).length;
          assert.equal(result.remaining, 1);
          result.commands = (await readFile(log, "utf8"))
            .trim()
            .split("\n")
            .map(JSON.parse)
            .filter(([m]) => m === "thread/turns/list")
            .map(([, p]) => [p.limit, p.cursor, p.itemsView, p.sortDirection]);
          const events = db
            .prepare(
              "SELECT event_type FROM orchestration_events WHERE sequence>(SELECT min(sequence)-1 FROM orchestration_events WHERE command_id='rewind') ORDER BY sequence",
            )
            .all();
          result.events = events
            .filter((e) => !e.event_type.startsWith("provider-session."))
            .map((e) => e.event_type);
          result.nodes = db
            .prepare(
              "SELECT status FROM orchestration_v2_projection_nodes WHERE run_id IS NOT NULL ORDER BY rowid",
            )
            .all();
          const stale = await send("stale", {
            restoreFiles: false,
            checkpointId: db
              .prepare(
                "SELECT checkpoint_id FROM orchestration_v2_projection_checkpoints WHERE app_run_ordinal=3",
              )
              .get().checkpoint_id,
          });
          assert.equal(stale._tag, "Failure");
          result.stale = stale;
        } finally {
          c.close();
        }
      },
      env,
    );
    if (mode === "managed" || task) return result;
    const persisted = new DatabaseSync(
      path.join(home, "userdata/statev2.sqlite"),
    );
    const checkpoint = persisted
      .prepare(
        "SELECT checkpoint_id checkpointId,scope_id scopeId FROM orchestration_v2_projection_checkpoints WHERE ordinal_within_scope=0",
      )
      .get();
    assert.ok(checkpoint);
    const id = "pending-restart";
    try {
      const previous = persisted
        .prepare(
          "SELECT * FROM orchestration_v2_effect_outbox WHERE command_id='rewind'",
        )
        .get();
      const req = {
        ...JSON.parse(previous.payload_json),
        ...checkpoint,
        restoreFiles: false,
      };
      persisted
        .prepare(
          "INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at,lease_owner) VALUES(?,?,?,?,?,'running',4,?,?,?,?)",
        )
        .run(
          "effect:" + id,
          id,
          "r",
          "provider-thread.rollback",
          JSON.stringify(req),
          previous.available_at,
          previous.created_at,
          previous.updated_at,
          "dead-owner",
        );
      persisted
        .prepare(
          "UPDATE orchestration_v2_projection_threads SET payload_json=json_set(payload_json,'$.rollbackRequestId',?) WHERE thread_id='r'",
        )
        .run(id);
    } finally {
      persisted.close();
    }
    env.T3GO_FIXTURE_LEGACY = "1";
    await withServer(
      binary,
      home,
      async (db, http, auth) => {
        const query = () =>
          db
            .prepare(
              "SELECT status,attempt_count FROM orchestration_v2_effect_outbox WHERE command_id=?",
            )
            .get(id);
        await until(
          () => query()?.status === "failed",
          "failure after restart",
        ).catch((e) => {
          throw Error(e.message + " " + JSON.stringify(query()) + " " + binary);
        });
        result.failureAttempts = query().attempt_count;
        const failure = JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='r'",
            )
            .get().payload_json,
        ).rollbackFailure;
        assert.equal(failure.requestId, id);
        result.failure = failure;
        result.failureReceipt = db
          .prepare(
            "SELECT command_type,status FROM orchestration_command_receipts WHERE command_id=?",
          )
          .get(id + ":rollback-failed");
        result.failureEvents = db
          .prepare(
            "SELECT event_type FROM orchestration_events WHERE command_id=? ORDER BY sequence",
          )
          .all(id + ":rollback-failed");
        assert.equal(JSON.parse(await readFile(history)).length, 1);
        const c = await connect(auth);
        try {
          const replay = await c.call("orchestration.dispatchCommand", {
            type: "checkpoint.rollback",
            threadId: "r",
            commandId: "rewind",
            ...checkpoint,
            restoreFiles: false,
          });
          assert.equal(replay._tag, "Success");
          const refresh = await c.call("orchestration.dispatchCommand", {
            type: "checkpoint.rollback",
            threadId: "r",
            commandId: "again",
            ...checkpoint,
            restoreFiles: false,
          });
          assert.equal(refresh._tag, "Success");
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_effect_outbox WHERE command_id='again' AND status='failed'",
                )
                .get(),
            "exhaust retry budget",
          );
          result.freshAttempts = db
            .prepare(
              "SELECT attempt_count FROM orchestration_v2_effect_outbox WHERE command_id='again'",
            )
            .get().attempt_count;
        } finally {
          c.close();
        }
      },
      env,
    );
    if (process.env.T3GO_CHECKPOINT_BROWSER) {
      delete env.T3GO_FIXTURE_LEGACY;
      await withServer(
        binary,
        home,
        async (db, http, auth) => {
          result.composer = await rewindFromBrowser(auth, files);
          await until(
            () =>
              db
                .prepare(
                  "SELECT count(*) n FROM orchestration_v2_projection_runs WHERE status='rolled_back'",
                )
                .get().n === 3,
            "browser rewind to thread start",
          );
        },
        env,
      );
    }
    return result;
  } finally {
    await rm(tmp, { recursive: true, force: true });
  }
}
const [official, go] = process.argv.slice(2);
for (const mode of ["linked", "task", "chat", "worktree", "managed"]) {
  const expected = await run(official, mode),
    actual = await run(go, mode);
  for (const key of Object.keys(expected))
    assert.deepEqual(actual[key], expected[key], key);
  console.log(
    Object.keys(expected).length + " " + mode + " observations matched",
  );
}
