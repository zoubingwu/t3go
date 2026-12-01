// Compare live WebSocket snapshots with the actual checkout, branch, and prepared run.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync } from "node:fs";
import { mkdtemp, mkdir, realpath, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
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
    return await withServer(binary, dir, async (db, http, auth) => {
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
        const sleeping = subscribe("not-involved");
        const first = subscribe("normal");
        await until(
          () => first.list.length && sleeping.list.length,
          "initial snapshots",
        );
        assert.deepEqual(first.list, [null]);
        for (const id of ["normal", "cancel", "shared", "fail", "async"]) {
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
          const request = await launch(id, strategy, message);
          assert.equal(request._tag, "Success");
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
            if (["cancel", "shared", "async"].includes(id)) {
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
            { cancel: "cancelled", shared: "cancelled", fail: "failed" }[id] ??
              "done",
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
          }
          if (id !== "normal") stream.stop();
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
    });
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
