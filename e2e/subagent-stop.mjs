// Compare single-task Stop with the pinned server, including its durable native request.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, withServer, until, firstFrame } from "./server-fixture.mjs";
import { seedActive, set } from "./queue-fixture.mjs";
import { nativeTree, childTask } from "./native-stop-fixture.mjs";
import { at, item, thread } from "./thread-fixture.mjs";
const [official, go] = process.argv.slice(2);
const root = await mkdtemp(path.join(os.tmpdir(), "t3-subagent-stop-"));
const normalize = (data) =>
  JSON.parse(
    JSON.stringify(data, (_, v) =>
      typeof v === "string" && /^\d{4}-\d\d-\d\dT/.test(v) && v !== at ? "now" : v,
    ),
  );

function seed(db, name, origin) {
  seedActive(db, name, "completed");
  const id = name + "-agent",
    run = "active-" + name;
  nativeTree(db, name, run, false);
  set(db, "subagents", "subagent_id", id, { origin });
  db.prepare("UPDATE orchestration_v2_projection_subagents SET origin=? WHERE subagent_id=?").run(
    origin,
    id,
  );
  set(db, "turn_items", "turn_item_id", id + "-card", { origin });
  const old = {
    origin,
    driver: "codex",
    providerInstanceId: "codex",
    subagentId: id,
    prompt: "previous view",
    result: "preserve old card",
    childThreadId: name + "-child",
  };
  item(db, name, id + "-previous", 3, "subagent", old, run, id);
  childTask(db, name, run, name + "-sibling", name + "-child", "running");
  return {
    type: "subagent.stop",
    commandId: "stop-" + name,
    threadId: name,
    runId: run,
    subagentId: id,
  };
}
function native(db, cmd, session = true) {
  const { threadId: name, subagentId: id } = cmd;
  set(db, "subagents", "subagent_id", id, {
    driver: "claudeAgent",
    providerInstanceId: "claude-one",
    nativeTaskRef: { driver: "claudeAgent", nativeId: "task-123", strength: "strong" },
  });
  set(db, "provider_threads", "provider_thread_id", "pt-" + name, {
    driver: "claudeAgent",
    providerInstanceId: "claude-one",
    providerSessionId: session ? "owning-session" : null,
  });
  db.prepare(
    "UPDATE orchestration_v2_projection_provider_threads SET driver='claudeAgent',provider_instance_id='claude-one',provider_session_id=? WHERE provider_thread_id=?",
  ).run(session ? "owning-session" : null, "pt-" + name);
  for (const ordinal of [1, 2]) {
    const v = {
      id: name + "-turn-" + ordinal,
      providerThreadId: "pt-" + name,
      nodeId: id,
      runAttemptId: null,
      nativeTurnRef: null,
      ordinal,
      status: "running",
      startedAt: at,
      completedAt: null,
    };
    db.prepare(
      "INSERT INTO orchestration_v2_projection_provider_turns(provider_turn_id,thread_id,provider_thread_id,node_id,ordinal,status,started_at,payload_json) VALUES(?,?,?,?,?,'running',?,?)",
    ).run(v.id, name, v.providerThreadId, id, ordinal, at, JSON.stringify(v));
  }
}
function events(db, id) {
  return db
    .prepare(
      "SELECT event_type,stream_id,metadata_json,payload_json FROM orchestration_events WHERE command_id=? ORDER BY sequence",
    )
    .all(id)
    .map((e) => [
      e.event_type,
      e.stream_id,
      JSON.parse(e.metadata_json),
      JSON.parse(e.payload_json),
    ]);
}
async function orphanRepairs(db, dispatch, seen) {
  for (const mode of [
    "thread",
    "thread-corrupt",
    "thread-bad-effect",
    "held",
    "held-corrupt",
    "unheld",
  ]) {
    let parent = "orphans-" + mode;
    const interrupt = ["held", "held-corrupt", "unheld"].includes(mode);
    if (interrupt) {
      seedActive(db, parent, "completed");
      nativeTree(db, parent, "active-" + parent, false);
      parent += "-child";
      db.prepare("DELETE FROM orchestration_v2_projection_provider_turns WHERE thread_id=?").run(
        parent,
      );
    } else thread(db, parent);
    const run = "active-" + parent,
      idleTasks = [];
    const kinds = interrupt
      ? ["idle", "broken"]
      : [
          "idle",
          "no-runs",
          "bound",
          "fork",
          "shared",
          "running",
          "queued",
          "waiting",
          "active-provider",
          "background",
          "pending-input",
          "persistent-tool",
          "waiting-restart",
          "done-restart",
          "different-parent",
          "fork-lineage",
          "gone",
          "broken",
        ];
    for (const [i, kind] of kinds.entries()) {
      const child = parent + "-" + kind,
        task = parent + "-task-" + (kind === "broken" ? "zz-broken" : kind);
      if (kind !== "gone") {
        if (kind === "no-runs") thread(db, child);
        else
          seedActive(
            db,
            child,
            ["running", "queued", "waiting"].includes(kind) ? kind : "completed",
          );
        set(db, "threads", "thread_id", child, {
          lineage: {
            rootThreadId: parent,
            parentThreadId: kind === "different-parent" ? "someone-else" : parent,
            relationshipToParent: kind === "fork-lineage" ? "fork" : "subagent",
          },
          ...(kind === "fork"
            ? { forkedFrom: { type: "node", threadId: parent, nodeId: task } }
            : {}),
        });
      }
      childTask(db, parent, interrupt ? run : null, task, child, "running");
      if (kind === "bound") set(db, "runs", "run_id", "active-" + child, { delegatedTaskId: task });
      if (kind === "shared") {
        const owner = task + "-owner";
        set(db, "runs", "run_id", "active-" + child, { delegatedTaskId: owner });
        childTask(db, parent, null, owner, child, "running");
      }
      if (kind === "active-provider" || kind === "background")
        set(
          db,
          "provider_threads",
          "provider_thread_id",
          "pt-" + child,
          kind === "active-provider"
            ? { status: "active" }
            : { pendingBackgroundTasks: [{ kind: "command", taskId: "linger" }] },
        );
      if (kind === "persistent-tool") {
        item(db, child, child + "-tool", 1, "dynamic_tool", {
          toolName: "monitor",
          input: { persistent: true },
          status: "running",
          completedAt: null,
        });
        db.prepare(
          "UPDATE orchestration_v2_projection_turn_items SET status='running' WHERE turn_item_id=?",
        ).run(child + "-tool");
      }
      if (kind === "pending-input") {
        const rq = {
          id: child + "-request",
          nodeId: "n",
          providerTurnId: null,
          nativeRequestRef: null,
          kind: "user_input",
          status: "pending",
          createdAt: at,
          resolvedAt: null,
          responseCapability: { type: "live", providerSessionId: "old-session" },
        };
        db.prepare(
          "INSERT INTO orchestration_v2_projection_runtime_requests(runtime_request_id,thread_id,node_id,kind,status,created_at,payload_json) VALUES(?,?,?,'user_input','pending',?,?)",
        ).run(rq.id, child, rq.nodeId, at, JSON.stringify(rq));
      }
      if (kind.endsWith("-restart")) {
        db.prepare(
          "INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at) VALUES(?,?,?,'provider-runtime.continue',?, ?,0,?,?,?)",
        ).run(
          "effect:restart-continuation:active-" + child,
          "old",
          child,
          JSON.stringify({ type: "provider-runtime.continue", sourceRunId: "active-" + child }),
          kind === "waiting-restart" ? "pending" : "succeeded",
          "9999-01-01T00:00:00.000Z",
          at,
          at,
        );
      }
      if (kind === "idle" || kind === "broken") {
        const fields = {
          origin: "app_owned",
          driver: "codex",
          providerInstanceId: "codex",
          subagentId: task,
          prompt: "review",
          childThreadId: child,
          result: null,
        };
        item(db, parent, task + "-active", 9000000 + i * 2, "subagent", {
          ...fields,
          status: "running",
          completedAt: null,
        });
        db.prepare(
          "UPDATE orchestration_v2_projection_turn_items SET status='running' WHERE turn_item_id=?",
        ).run(task + "-active");
        item(db, parent, task + "-old", 9000001 + i * 2, "subagent", fields);
      }
      if (["idle", "no-runs", "shared", "done-restart", "broken"].includes(kind))
        idleTasks.push(task);
    }
    const badEffect = "effect:restart-continuation:active-" + parent + "-done-restart";
    if (mode === "thread-bad-effect")
      db.prepare(
        "UPDATE orchestration_v2_effect_outbox SET payload_json='{}' WHERE effect_id=?",
      ).run(badEffect);
    const broken = "active-" + parent + "-broken";
    const brokenRow = db
      .prepare("SELECT payload_json FROM orchestration_v2_projection_runs WHERE run_id=?")
      .get(broken);
    if (mode.endsWith("-corrupt"))
      db.prepare(
        "UPDATE orchestration_v2_projection_runs SET payload_json='{}' WHERE run_id=?",
      ).run(broken);
    if (interrupt)
      db.prepare(
        "INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at) VALUES(?,?,?,'checkpoint.capture',?,'running',1,?,?,?)",
      ).run(
        "busy-" + mode,
        "busy",
        parent,
        JSON.stringify({ type: "checkpoint.capture", runId: run, scopeId: "old" }),
        at,
        at,
        at,
      );
    const commandId = "cleanup-" + mode,
      cmd = interrupt
        ? {
            type: "run.interrupt",
            threadId: parent,
            commandId,
            runId: run,
            holdQueue: mode !== "unheld",
          }
        : { type: "thread.stop", commandId, threadId: parent, stopDelegatedTasks: false };
    const response = await dispatch(cmd);
    if (mode.endsWith("-corrupt"))
      db.prepare("UPDATE orchestration_v2_projection_runs SET payload_json=? WHERE run_id=?").run(
        brokenRow.payload_json,
        broken,
      );
    if (mode === "thread-bad-effect")
      db.prepare("DELETE FROM orchestration_v2_effect_outbox WHERE effect_id=?").run(badEffect);
    seen[commandId] = response;
    assert.equal(
      response._tag,
      mode === "thread-corrupt" || mode === "thread-bad-effect" ? "Failure" : "Success",
      mode + " " + JSON.stringify(response),
    );
    const changes = events(db, commandId).filter((e) =>
      String(e[3].id).startsWith(parent + "-task-"),
    );
    const cancelled = changes
      .filter((e) => e[0] === "subagent.updated" && e[3].status === "cancelled")
      .map((e) => e[3].id);
    assert.deepEqual(cancelled, mode === "thread" || mode === "held" ? idleTasks.sort() : [], mode);
    assert.ok(changes.every((e) => !e[3].id.endsWith("-old")));
    seen[commandId + "-changes"] = changes;
    if (mode === "thread-corrupt") assert.equal(events(db, commandId).length, 0);
    if (mode === "held-corrupt")
      assert.ok(events(db, commandId).some((e) => e[0] === "run.updated"));
  }
}

async function exercise(binary, dir) {
  await mkdir(dir);
  const seen = {};
  await withServer(binary, dir, async (db, http, auth) => {
    const a = await connect(auth),
      b = await connect(auth);
    const dispatch = (cmd, client = a) => client.call("orchestration.dispatchCommand", cmd);
    try {
      assert.equal(
        (
          await firstFrame(auth, "projects.mutate", {
            type: "project.create",
            commandId: "p",
            projectId: "p",
            title: "Stop",
            workspaceRoot: dir,
          })
        )._tag,
        "Success",
      );
      for (const name of [
        "unbound",
        "bound",
        "fork",
        "shared",
        "missing-child",
        "already-done",
        "wrong-run",
        "wrong-task",
        "remote",
        "codex",
        "no-session",
        "weak",
        "ended-claude",
        "native-queue",
        "changed-target",
        "rollback",
        "archived",
        "deleted",
        "corrupt-child",
      ]) {
        const isClaude = [
          "no-session",
          "weak",
          "ended-claude",
          "native-queue",
          "changed-target",
        ].includes(name);
        const cmd = seed(db, name, isClaude || name === "codex" ? "provider_native" : "app_owned");
        const task = cmd.subagentId,
          child = name + "-child";
        if (name === "bound" || name === "shared")
          set(db, "runs", "run_id", "active-" + child, {
            delegatedTaskId: name === "bound" ? task : name + "-sibling",
          });
        if (name === "fork")
          set(db, "threads", "thread_id", child, {
            forkedFrom: { type: "node", threadId: name, nodeId: task },
          });
        if (name === "missing-child")
          db.prepare("DELETE FROM orchestration_v2_projection_threads WHERE thread_id=?").run(
            child,
          );
        if (name === "remote")
          set(db, "subagents", "subagent_id", task, {
            childThreadId: null,
            remoteChild: { environmentId: "peer", threadId: "remote-thread", label: "Remote" },
          });
        if (name === "wrong-task") cmd.subagentId = "not-present";
        if (name === "wrong-run") cmd.runId = "unknown";
        if (name === "archived" || name === "deleted") {
          set(db, "threads", "thread_id", name, { [name + "At"]: at });
          db.prepare(
            "UPDATE orchestration_v2_projection_threads SET " + name + "_at=? WHERE thread_id=?",
          ).run(at, name);
        }
        if (name === "corrupt-child")
          db.prepare(
            "UPDATE orchestration_v2_projection_runs SET payload_json='{}' WHERE thread_id=?",
          ).run(child);
        if (isClaude) native(db, cmd, name !== "no-session");
        if (name === "weak")
          set(db, "subagents", "subagent_id", task, {
            nativeTaskRef: { driver: "claudeAgent", nativeId: "task-123", strength: "weak" },
          });
        if (name === "already-done" || name === "ended-claude") {
          set(db, "subagents", "subagent_id", task, {
            status: "completed",
            completedAt: at,
            result: "existing result",
          });
          db.prepare(
            "UPDATE orchestration_v2_projection_subagents SET status='completed',completed_at=? WHERE subagent_id=?",
          ).run(at, task);
        }
        if (name === "native-queue" || name === "changed-target")
          db.prepare(
            "INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at,lease_owner) VALUES(?,?,?,'checkpoint.capture','{}','running',1,?,?,?,'occupied')",
          ).run("block-" + name, "block", name, at, at, at);
        if (name === "rollback") {
          db.exec(
            "CREATE TRIGGER reject_subagent BEFORE UPDATE ON orchestration_v2_projection_nodes WHEN NEW.node_id='rollback-agent' BEGIN SELECT RAISE(ABORT,'task node write'); END",
          );
          seen.rollbackError = await dispatch(cmd);
          assert.equal(seen.rollbackError._tag, "Failure");
          assert.equal(events(db, cmd.commandId).length, 0);
          assert.equal(
            db
              .prepare("SELECT count(*) n FROM orchestration_command_receipts WHERE command_id=?")
              .get(cmd.commandId).n,
            0,
          );
          db.exec("DROP TRIGGER reject_subagent");
        }
        const frames = await Promise.all([dispatch(cmd), dispatch(cmd, b)]);
        seen[name] = frames.sort((a, b) =>
          (a.cause?.[0]?.error?.cause?.name ?? "").localeCompare(
            b.cause?.[0]?.error?.cause?.name ?? "",
          ),
        );
        seen[name + "-events"] = events(db, cmd.commandId);
        if (
          [
            "unbound",
            "shared",
            "missing-child",
            "already-done",
            "archived",
            "deleted",
            "rollback",
          ].includes(name)
        ) {
          assert.equal(frames[0]._tag, "Success", name);
          assert.deepEqual(
            seen[name + "-events"].map((e) => e[0]),
            ["subagent.updated", "node.updated", "turn-item.updated", "turn-item.updated"],
          );
          assert.equal(
            seen[name + "-events"][0][3].status,
            name === "already-done" ? "completed" : "cancelled",
          );
          assert.equal(
            db
              .prepare(
                "SELECT status FROM orchestration_v2_projection_subagents WHERE subagent_id=?",
              )
              .get(name + "-sibling").status,
            "running",
          );
          assert.equal(
            db
              .prepare("SELECT status FROM orchestration_v2_projection_runs WHERE run_id=?")
              .get("active-" + child).status,
            "running",
          );
        }
        if (["bound", "fork", "ended-claude"].includes(name)) {
          assert.equal(frames[0]._tag, "Success");
          assert.equal(seen[name + "-events"].length, 0);
        }
        if (
          [
            "wrong-run",
            "wrong-task",
            "codex",
            "remote",
            "no-session",
            "weak",
            "corrupt-child",
          ].includes(name)
        )
          assert.equal(frames[0]._tag, "Failure", name);
        if (name === "corrupt-child") {
          db.prepare("DELETE FROM orchestration_v2_projection_runs WHERE thread_id=?").run(child);
        }
        if (name === "native-queue" || name === "changed-target") {
          const effect = () =>
            db
              .prepare(
                "SELECT effect_id,command_id,payload_json,status,attempt_count,lease_owner,last_error FROM orchestration_v2_effect_outbox WHERE command_id=?",
              )
              .get(cmd.commandId);
          let row = effect();
          assert.equal(row.status, "pending");
          seen[name + "-pending"] = { ...row, payload_json: JSON.parse(row.payload_json) };
          if (name === "changed-target") {
            set(db, "provider_threads", "provider_thread_id", "pt-" + name, {
              providerSessionId: "new-session",
            });
            db.prepare(
              "UPDATE orchestration_v2_projection_provider_threads SET provider_session_id='new-session' WHERE provider_thread_id=?",
            ).run("pt-" + name);
          }
          db.prepare(
            "UPDATE orchestration_v2_effect_outbox SET status='succeeded',lease_owner=NULL WHERE effect_id=?",
          ).run("block-" + name);
          await dispatch({ ...cmd, commandId: "wake-" + name });
          try {
            await until(() => effect().status === "failed", name + " retries exhausted");
          } catch (e) {
            console.error(
              binary,
              name,
              effect(),
              db
                .prepare(
                  "SELECT effect_type,status,lease_owner,attempt_count FROM orchestration_v2_effect_outbox WHERE thread_id=?",
                )
                .all(name),
            );
            throw e;
          }
          row = effect();
          seen[name + "-finished"] = {
            attempts: row.attempt_count,
            owner: row.lease_owner,
            error: row.last_error
              .split("\n")
              .map((line) => line.trim())
              .filter((line) => /^(OrchestrationEffectExecutionError:|\[cause\]:)/.test(line))
              .map((line) => line.replace(/[ {]+$/, "")),
          };
          assert.equal(row.attempt_count, 5);
          assert.equal(
            db
              .prepare(
                "SELECT status FROM orchestration_v2_projection_subagents WHERE subagent_id=?",
              )
              .get(task).status,
            "running",
          );
        }
      }
      const cursor = db
        .prepare("SELECT max(sequence) s FROM orchestration_events WHERE stream_id='unbound'")
        .get().s;
      const watch = { threadId: "unbound", afterSequence: cursor, requestCompletionMarker: true };
      const subscribe = async () => {
        const sub = b.stream("orchestration.subscribeThread", watch);
        await until(
          () => sub.list.some((f) => f.kind === "synchronized"),
          "task subscription cursor",
        );
        return sub;
      };
      const live = await subscribe();
      const touch = {
        type: "subagent.stop",
        threadId: "unbound",
        runId: "active-unbound",
        subagentId: "unbound-agent",
      };
      for (const name of ["repeat", "edited", "repeat-edited"]) {
        if (name === "edited")
          set(db, "subagents", "subagent_id", touch.subagentId, { prompt: "\u65b0\u4efb\u52a1\u63d0\u793a" });
        assert.equal((await dispatch({ ...touch, commandId: name }))._tag, "Success");
        const rows = events(db, name);
        seen[name + "-storage"] = rows.map((e) => [
          e[0],
          e[3].id,
          e[3].prompt,
          e[3].promptSequence,
        ]);
        assert.equal(typeof rows[0][3].promptSequence, name === "edited" ? "undefined" : "number");
      }
      await until(
        () => live.list.filter((f) => f.kind === "event").length === 12,
        "updated task broadcasts",
      );
      const restored = (sub) =>
        sub.list
          .filter((f) => f.kind === "event")
          .map((f) => [
            f.event.type,
            f.event.payload.id,
            f.event.payload.prompt,
            f.event.payload.promptSequence,
          ]);
      const replay = await subscribe();
      seen.promptStream = restored(live);
      assert.deepEqual(restored(replay), seen.promptStream);
      assert.deepEqual(
        seen.promptStream.filter((v) => v[0] === "subagent.updated").map((v) => v[2]),
        ["task", "\u65b0\u4efb\u52a1\u63d0\u793a", "\u65b0\u4efb\u52a1\u63d0\u793a"],
      );
      live.stop();
      replay.stop();
      for (const table of ["subagents", "turn_items", "runs", "provider_threads"]) {
        const parent = "deleted-data-" + table;
        const task = seed(db, parent, "app_owned");
        set(db, "threads", "thread_id", parent, { deletedAt: at });
        db.prepare(
          "UPDATE orchestration_v2_projection_threads SET deleted_at=? WHERE thread_id=?",
        ).run(at, parent);
        const stored = {
          subagents: ["subagent_id", task.subagentId],
          turn_items: ["turn_item_id", task.subagentId + "-card"],
          runs: ["run_id", task.runId],
          provider_threads: ["provider_thread_id", "pt-" + parent],
        };
        const [key, id] = stored[table];
        const row = db
          .prepare(
            "SELECT payload_json FROM orchestration_v2_projection_" +
              table +
              " WHERE " +
              key +
              "=?",
          )
          .get(id);
        const update = db.prepare(
          "UPDATE orchestration_v2_projection_" + table + " SET payload_json=? WHERE " + key + "=?",
        );
        update.run("{}", id);
        const response = await dispatch({
          type: "thread.stop",
          commandId: "stop-" + parent,
          threadId: parent,
        });
        seen[parent] = response;
        assert.equal(response._tag, "Failure", parent);
        assert.deepEqual(events(db, "stop-" + parent), []);
        update.run(row.payload_json, id);
      }
      await orphanRepairs(db, dispatch, seen);
      const pending = seed(db, "pending-restart", "provider_native");
      native(db, pending);
      db.prepare(
        "INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at) VALUES('block-pending','block','pending-restart','checkpoint.capture',?,'pending',0,?,?,?)",
      ).run(
        JSON.stringify({ type: "checkpoint.capture", runId: pending.runId, scopeId: "old" }),
        "9999-01-01T00:00:00.000Z",
        at,
        at,
      );
      assert.equal((await dispatch(pending))._tag, "Success");
      assert.equal(
        db
          .prepare("SELECT status FROM orchestration_v2_effect_outbox WHERE command_id=?")
          .get(pending.commandId).status,
        "pending",
      );
      const scopes = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
      db.exec("UPDATE auth_sessions SET scopes='[]'");
      const limited = await connect(auth);
      try {
        seen.denied = await dispatch(
          {
            type: "subagent.stop",
            commandId: "denied",
            threadId: "unbound",
            runId: "active-unbound",
            subagentId: "unbound-sibling",
          },
          limited,
        );
        assert.equal(seen.denied._tag, "Failure");
      } finally {
        limited.close();
        db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
      }
    } finally {
      a.close();
      b.close();
    }
  });
  await withServer(binary, dir, async (db, http, auth) => {
    seen.releasedAfterRestart = db
      .prepare(
        "SELECT status,attempt_count,last_error,lease_owner,completed_at IS NOT NULL AS finished FROM orchestration_v2_effect_outbox WHERE command_id='stop-pending-restart'",
      )
      .get();
    assert.equal(seen.releasedAfterRestart.status, "cancelled");
    assert.equal(seen.releasedAfterRestart.attempt_count, 0);
    seen.replay = await firstFrame(auth, "orchestration.dispatchCommand", {
      type: "subagent.stop",
      commandId: "stop-unbound",
      threadId: "unbound",
      runId: "active-unbound",
      subagentId: "unbound-agent",
    });
    assert.deepEqual(seen.replay, seen.unbound[0]);
    assert.equal(events(db, "stop-unbound").length, 4);
    const again = await firstFrame(auth, "orchestration.dispatchCommand", {
      type: "subagent.stop",
      commandId: "after-restart",
      threadId: "unbound",
      runId: "active-unbound",
      subagentId: "unbound-agent",
    });
    assert.equal(again._tag, "Success");
    const row = events(db, "after-restart")[0][3];
    assert.equal(row.prompt, "\u65b0\u4efb\u52a1\u63d0\u793a");
    assert.equal(row.promptSequence, undefined);
    seen.afterRestartPrompt = row.prompt;
  });
  return normalize(seen);
}
try {
  const results = await Promise.allSettled([
    exercise(official, path.join(root, "official")),
    exercise(go, path.join(root, "go")),
  ]);
  for (const [i, v] of results.entries())
    if (v.status === "rejected") {
      console.error(i ? "Go" : "release");
      throw v.reason;
    }
  const [a, b] = results.map((v) => v.value);
  for (const k of Object.keys(a)) assert.deepEqual(b[k], a[k], k);
  console.log(Object.keys(a).length + " matching single-task stop observations");
} finally {
  await rm(root, { recursive: true, force: true });
}
