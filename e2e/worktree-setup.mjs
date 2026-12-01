// Compare live WebSocket snapshots with the actual checkout, branch, and prepared run.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync } from "node:fs";
import {
  mkdtemp,
  mkdir,
  readFile,
  realpath,
  rm,
  writeFile,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { addRun, set } from "./queue-fixture.mjs";
import { connect, until, withServer } from "./server-fixture.mjs";

const binaries = process.argv.slice(2);
assert.equal(binaries.length, 2);

async function exercise(binary) {
  const dir = await realpath(
    await mkdtemp(path.join(os.tmpdir(), "t3go-setup-")),
  );
  const root = path.join(dir, "repo");
  const git = (...args) =>
    execFileSync("git", ["-C", root, ...args], {
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
    }).trim();
  try {
    await mkdir(root);
    git("init", "-b", "main");
    git(
      "-c",
      "user.name=Setup",
      "-c",
      "user.email=test@local",
      "commit",
      "--allow-empty",
      "-m",
      "base",
    );
    const bin = path.join(dir, "bin"),
      log = path.join(dir, "provider.ndjson");
    await mkdir(bin);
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
    const env = {
      PATH: bin + path.delimiter + process.env.PATH,
      CODEX_HOME: path.join(dir, "codex-home"),
      T3GO_FIXTURE_LOG: log,
    };
    const visit = async (db, http, auth) => {
      const c = await connect(auth),
        results = {};
      const launch = (id, strategy, message) =>
        c.call("orchestration.launchThread", {
          threadId: id,
          projectId: "p",
          commandId: "launch-" + id,
          title: id,
          modelSelection: { instanceId: "codex", model: "fixture" },
          runtimeMode: "auto",
          interactionMode: "default",
          workspaceStrategy: strategy,
          ...(message && {
            initialMessage: {
              messageId: "msg-" + id,
              text: "hello",
              attachments: [],
            },
          }),
        });
      const subscribe = (id) =>
        c.stream("subscribeWorktreeSetup", { threadId: id });
      const cancel = (id) => c.call("worktreeSetup.cancel", { threadId: id });
      try {
        assert.equal(
          (
            await c.call("projects.mutate", {
              type: "project.create",
              projectId: "p",
              title: "p",
              workspaceRoot: root,
              commandId: "p",
            })
          )._tag,
          "Success",
        );
        results.idle = await cancel("unknown");
        for (const invalid of [{}, { threadId: null }, { threadId: "  " }]) {
          results["cancel " + JSON.stringify(invalid)] = await c.call(
            "worktreeSetup.cancel",
            invalid,
          );
          const sub = c.stream("subscribeWorktreeSetup", invalid);
          await until(() => sub.exit(), "invalid subscribe");
          results["subscribe " + JSON.stringify(invalid)] = sub.exit();
        }
        const retry = (threadId, runId, commandId) =>
          c.call("orchestration.dispatchCommand", {
            type: "prepared-run.retry",
            threadId,
            runId,
            commandId,
          });
        results.missingRetry = await retry("absent", "missing", "no-thread");
        const sleeping = subscribe("not-involved");
        const first = subscribe("normal");
        await until(
          () => first.list.length && sleeping.list.length,
          "initial snapshots",
        );
        assert.deepEqual(first.list, [null]);
        for (const id of [
          "normal",
          "cancel",
          "shared",
          "fail",
          "async",
          "multi",
        ]) {
          const stream = id === "normal" ? first : subscribe(id);
          const command =
            'printf "line1\\nline2\\nline3\\nline4\\n"; touch "$T3CODE_PROJECT_ROOT/started-' +
            id +
            '"; while [ ! -f "$T3CODE_PROJECT_ROOT/release-' +
            id +
            '" ]; do sleep 0.1; done; exit ' +
            (id === "fail" ? 7 : 0);
          if (id !== "normal") {
            const script = {
              id: "prepare",
              name: "Prepare",
              icon: "play",
              async: id === "async",
              runOnWorktreeCreate: true,
              command,
            };
            assert.equal(
              (
                await c.call("server.updateSettings", {
                  patch: {
                    projectSettingsOverrides: {
                      p: { defaultProjectScripts: [script] },
                    },
                  },
                })
              )._tag,
              "Success",
            );
          }
          const message = ["cancel", "fail"].includes(id);
          const strategy = { type: "worktree", baseRef: "main", branch: id };
          const peer = path.join(root, "peer");
          if (id === "multi") {
            git("clone", root, peer);
            strategy.repositories = [{ path: peer }];
          }
          const request = await launch(id, strategy, message);
          assert.equal(request._tag, "Success", JSON.stringify(request));
          if (id !== "normal") {
            await until(
              () => existsSync(path.join(root, "started-" + id)),
              "running setup script " + id,
            );
            const running = await until(
              () =>
                stream.list.findLast(
                  (v) =>
                    v?.phase === "running" &&
                    v.setupScript &&
                    v.stages[3].tail.includes("line4"),
                ),
              "observed script output",
            );
            const late = subscribe(id);
            await until(() => late.list.length, "reconnected snapshot");
            assert.equal(late.list[0].threadId, id);
            assert.ok(late.list[0].sequence >= running.sequence);
            late.stop();
            assert.equal(running.setupScript.command, command);
            if (id === "shared") {
              assert.equal(
                (
                  await launch(
                    "member",
                    {
                      type: "existing_worktree",
                      worktreePath: running.worktreePath,
                      branch: id,
                    },
                    false,
                  )
                )._tag,
                "Success",
              );
            }
            if (["cancel", "shared", "async", "multi"].includes(id)) {
              if (id === "async")
                await until(
                  () => stream.list.some((v) => v?.stages[4].status === "done"),
                  "agent released",
                );
              const r = await cancel(id);
              assert.equal(r.value.cancelled, id !== "async");
              results[id + " cancelled"] = r;
            }
            await writeFile(path.join(root, "release-" + id), "go");
          }
          const final = await until(
            () => stream.list.find((v) => v && v.phase !== "running"),
            "final setup " + id,
          );
          assert.equal(
            final.phase,
            {
              cancel: "cancelled",
              shared: "cancelled",
              multi: "cancelled",
              fail: "failed",
            }[id] ?? "done",
          );
          const snapshot = JSON.parse(
            JSON.stringify(final, (k, v) =>
              typeof v === "string" && /^\d{4}-\d\d-\d\dT/.test(v) ? "TIME" : v,
            ),
          );
          const checkout = final.worktreePath;
          snapshot.worktreePath = checkout ? "PATH" : null;
          if (id !== "normal") {
            // Prompt redraws depend on the interactive shell; each retained line still advances the sequence.
            assert.deepEqual(snapshot.stages[3].tail, [
              "line1",
              "line2",
              "line3",
              "line4",
            ]);
            assert.ok(final.sequence > 9);
            delete snapshot.sequence;
          }
          assert.ok(
            stream.list
              .filter(Boolean)
              .every((v, i, a) => i === 0 || v.sequence > a[i - 1].sequence),
          );
          const replay = subscribe(id);
          await until(() => replay.list.length, "completed replay");
          assert.deepEqual(replay.list[0], final);
          replay.stop();
          results[id + " snapshot"] = snapshot;
          results[id + " binding"] = db
            .prepare(
              "SELECT json_extract(payload_json,'$.branch') branch, json_extract(payload_json,'$.worktreePath') IS NOT NULL bound FROM orchestration_v2_projection_threads WHERE thread_id=?",
            )
            .get(id);
          results[id + " checkout"] = [
            existsSync(checkout),
            git("branch", "--list", id) !== "",
          ];
          if (id === "multi") {
            assert.equal(snapshot.stages[1].detail, "peer (1 of 1)");
            results.multiBranch = git("-C", peer, "branch", "--list", id);
            assert.equal(results.multiBranch, "");
            assert.deepEqual(results[id + " checkout"], [false, false]);
            await rm(peer, { recursive: true });
          }
          results[id + " terminal cancel"] = await cancel(id);
          if (message) {
            await until(
              () =>
                db
                  .prepare(
                    "SELECT status FROM orchestration_v2_projection_runs WHERE thread_id=?",
                  )
                  .get(id)?.status === "failed",
              "settled failed run",
            );
            results[id + " failed run"] = db
              .prepare(
                "SELECT json_extract(payload_json,'$.failure.message') AS message FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='error'",
              )
              .all(id);
            const run = db
              .prepare(
                "SELECT run_id AS id FROM orchestration_v2_projection_runs WHERE thread_id=?",
              )
              .get(id);
            const commandId = "retry-" + id;
            if (id === "cancel") {
              for (const field of ["archivedAt", "deletedAt"]) {
                const column =
                  field === "archivedAt" ? "archived_at" : "deleted_at";
                const update = db.prepare(
                  "UPDATE orchestration_v2_projection_threads SET " +
                    column +
                    "=?, payload_json=json_set(payload_json,?,?) WHERE thread_id=?",
                );
                const at = new Date().toISOString();
                update.run(at, "$." + field, at, id);
                results[field + " retry"] = await retry(
                  id,
                  run.id,
                  "retry-" + field,
                );
                assert.equal(results[field + " retry"]._tag, "Failure");
                update.run(null, "$." + field, null, id);
              }
              addRun(db, id, "next", 2, "queued", { queueHeld: true });
              addRun(db, id, "busy", 3, "running");
              results.busyRun = await retry(id, run.id, "busy-run");
              assert.equal(results.busyRun._tag, "Failure");
              db.prepare(
                "DELETE FROM orchestration_v2_projection_runs WHERE run_id='busy'",
              ).run();
            }
            await rm(path.join(root, "release-" + id));
            const accepted = await retry(id, run.id, commandId);
            assert.equal(accepted._tag, "Success", JSON.stringify(accepted));
            assert.ok(accepted.value.sequence > 0);
            const eventRows = db
              .prepare(
                "SELECT event_type,metadata_json,payload_json FROM orchestration_events WHERE command_id=? ORDER BY sequence",
              )
              .all(commandId);
            results[id + " retry events"] = eventRows.map((row) => {
              const v = JSON.parse(row.payload_json);
              return [
                row.event_type,
                JSON.parse(row.metadata_json),
                v.id,
                v.status,
                v.title,
                v.completedAt != null,
                "output" in v,
                "exitCode" in v,
              ];
            });
            if (id === "cancel")
              assert.equal(eventRows.at(-1).event_type, "run.updated");
            const active = await until(
              () =>
                stream.list.findLast(
                  (v) =>
                    v?.phase === "running" &&
                    v.sequence > final.sequence &&
                    v.setupScript &&
                    v.stages
                      .find((st) => st.id === "setup-script")
                      ?.tail.includes("line4"),
                ),
              "retry preparing " + id,
            );
            results[id + " retry stages"] = [
              active.baseRef,
              active.branch,
              active.worktreePath !== null,
              active.stages.map((v) => v.id),
            ];
            assert.deepEqual(await retry(id, run.id, commandId), accepted);
            const rejected = await retry(id, run.id, commandId + "-busy");
            assert.equal(rejected._tag, "Failure");
            results[id + " retry rejection"] = rejected;
            results[id + " retry rejected replay"] = await retry(
              id,
              run.id,
              commandId + "-busy",
            );
            if (id === "cancel")
              assert.equal((await cancel(id)).value.cancelled, true);
            await writeFile(path.join(root, "release-" + id), "go");
            const ended = await until(
              () =>
                stream.list.findLast(
                  (v) =>
                    v?.sequence > active.sequence &&
                    ["failed", "cancelled"].includes(v.phase),
                ),
              "retry finished",
            );
            await until(
              () =>
                db
                  .prepare(
                    "SELECT status FROM orchestration_v2_projection_runs WHERE run_id=?",
                  )
                  .get(run.id).status === "failed",
              "retried run settled",
            );
            results[id + " retry completion"] = [
              ended.phase,
              ended.error,
              db
                .prepare(
                  "SELECT count(*) n FROM orchestration_v2_projection_run_attempts WHERE run_id=?",
                )
                .get(run.id).n,
              existsSync(checkout),
            ];
            if (id === "fail") {
              // Restore an agent-origin message in an Auto thread. Its failed setup script
              // must be skipped on retry, while the original input still reaches the provider.
              set(db, "messages", "message_id", "msg-" + id, {
                createdBy: "agent",
                creationSource: "mcp",
                senderThreadId: "normal",
              });
              await rm(path.join(root, "started-" + id));
              const recovered = await retry(id, run.id, commandId + "-recover");
              assert.equal(
                recovered._tag,
                "Success",
                JSON.stringify(recovered),
              );
              await until(
                () =>
                  db
                    .prepare(
                      "SELECT status FROM orchestration_v2_projection_runs WHERE run_id=?",
                    )
                    .get(run.id).status === "completed",
                "provider finished recovered run",
              );
              assert.equal(existsSync(path.join(root, "started-" + id)), false);
              const sent = (await readFile(log, "utf8"))
                .trim()
                .split("\n")
                .map((line) => JSON.parse(line))
                .filter((v) => v[0] === "turn/start");
              assert.equal(sent.length, 1);
              results.recovered = [
                sent[0],
                db
                  .prepare(
                    "SELECT status FROM orchestration_v2_projection_turn_items WHERE run_id=? AND type='error'",
                  )
                  .get(run.id).status,
              ];
            }
          }
          if (id !== "normal") stream.stop();
        }
        const modules = path.join(dir, "module.git");
        git("clone", "--bare", root, modules);
        const sha = git("rev-parse", "HEAD");
        const commit = () =>
          git(
            "-c",
            "user.name=Setup",
            "-c",
            "user.email=test@local",
            "commit",
            "-m",
            "module configuration",
          );
        await writeFile(
          path.join(dir, ".gitconfig"),
          '[protocol "file"]\n  allow = always\n',
        );
        await writeFile(
          path.join(root, ".gitmodules"),
          '[submodule "child"]\n path = child\n url = ' + modules + "\n",
        );
        git("add", ".gitmodules");
        git("update-index", "--add", "--cacheinfo", "160000," + sha + ",child");
        git(
          "-c",
          "user.name=Setup",
          "-c",
          "user.email=test@local",
          "commit",
          "-m",
          "add module",
        );
        await writeFile(
          path.join(root, ".git/hooks/post-checkout"),
          "#!/bin/sh\nprintf 'Updating files: 85%% (17/20)\\r' >&2\n",
          { mode: 0o755 },
        );
        for (const kind of [
          "disabled",
          "configured",
          "enabled",
          "unavailable",
        ]) {
          if (kind === "configured" || kind === "enabled") {
            await writeFile(
              path.join(root, "t3.json"),
              JSON.stringify({
                worktreeSubmodules:
                  kind === "configured" ? "none" : "recursive",
              }),
            );
            git("add", "t3.json");
            commit();
          } else if (kind === "unavailable") {
            await writeFile(
              path.join(root, ".gitmodules"),
              '[submodule "child"]\n path = child\n url = ' +
                path.join(dir, "missing") +
                "\n",
            );
            git("add", ".gitmodules");
            commit();
            git("config", "submodule.child.url", path.join(dir, "missing"));
          }
          const patch = {
            defaultProjectScripts: [],
            worktreeSubmodules: kind === "disabled" ? "none" : null,
          };
          assert.equal(
            (
              await c.call("server.updateSettings", {
                patch: { projectSettingsOverrides: { p: patch } },
              })
            )._tag,
            "Success",
          );
          const id = "modules-" + kind;
          const stream = subscribe(id);
          assert.equal(
            (
              await launch(
                id,
                { type: "worktree", branch: id, baseRef: "main" },
                false,
              )
            )._tag,
            "Success",
          );
          const final = await until(
            () => stream.list.find((v) => v?.phase === "done"),
            "submodules " + kind,
          );
          const checkout = final.stages.find((v) => v.id === "checkout");
          const module = final.stages.find((v) => v.id === "submodules");
          const expected =
            kind === "enabled"
              ? "done"
              : kind === "unavailable"
                ? "warning"
                : "skipped";
          assert.equal(module.status, expected);
          assert.equal(checkout.percent, 85);
          results[id + " checkout"] = checkout.percent;
          results[id + " stage"] = {
            status: module.status,
            detail: module.detail?.replace(final.worktreePath, "PATH"),
            started: module.startedAt !== null,
            ended: module.endedAt !== null,
          };
          results[id + " files"] = existsSync(
            path.join(final.worktreePath, "child", ".git"),
          );
          stream.stop();
        }
        assert.deepEqual(sleeping.list, [null]);
        for (let i = 0; i < 350 && first.list.at(-1) !== null; i++)
          await delay(100);
        assert.equal(first.list.at(-1), null);
        results.expired = true;
        first.stop();
        sleeping.stop();
        return results;
      } finally {
        c.close();
      }
    };
    return await withServer(binary, dir, visit, env);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const [reference, actual] = await Promise.all(binaries.map(exercise));
for (const [key, value] of Object.entries(reference))
  assert.deepEqual(actual[key], value, key);
console.log(
  Object.keys(reference).length + " worktree setup observations matched",
);
