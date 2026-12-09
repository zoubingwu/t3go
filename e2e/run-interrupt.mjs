// Stop selected legacy runs through the public command and compare their durable state.
import assert from "node:assert/strict";
import { DatabaseSync } from "node:sqlite";
import { mkdtemp, mkdir, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, withServer, firstFrame, until } from "./server-fixture.mjs";
import { seedActive, set } from "./queue-fixture.mjs";
import capabilities from "./fixtures/codex-capabilities-0113.json" with { type: "json" };
import { childTask, nativeTree, nativeState } from "./native-stop-fixture.mjs";
import { item, at, thread } from "./thread-fixture.mjs";
const [ref, go] = process.argv.slice(2),
  root = await mkdtemp(path.join(os.tmpdir(), "t3-interrupt-"));
const normalize = (v) =>
  JSON.parse(
    JSON.stringify(v, (_, s) =>
      typeof s === "string" && /^\d{4}-\d\d-\d\dT/.test(s) && s !== at ? "now" : s,
    ),
  );
function unfinishedTree(db, name) {
  seedActive(db, name, "completed");
  const run = "active-" + name,
    pt = "pt-" + name;
  db.prepare(
    "UPDATE orchestration_v2_projection_runs SET completed_at=?,provider_thread_id=?,payload_json=json_set(payload_json,'$.startedAt',?,'$.completedAt',?) WHERE run_id=?",
  ).run(at, pt, at, at, run);
  nativeTree(db, name, run, false);
  childTask(
    db,
    name + "-child",
    "active-" + name + "-child",
    name + "-delegate",
    "other-worker",
    "running",
  );
  set(db, "subagents", "subagent_id", name + "-delegate", { completionWake: "settled_only" });
  // These jobs outlive the final main turn, including a persistent provider tool.
  for (const [id, type, fields] of [
    ["shell", "command_execution", { input: "  build  project  ", completionWake: "always" }],
    ["persistent", "dynamic_tool", { input: { persistent: true }, toolName: "monitor" }],
  ]) {
    item(
      db,
      name,
      name + id,
      4000000 + (type === "dynamic_tool" ? 2 : 1),
      type,
      { ...fields, providerThreadId: pt, status: "running", completedAt: null },
      run,
    );
    db.prepare(
      "UPDATE orchestration_v2_projection_turn_items SET status='running' WHERE turn_item_id=?",
    ).run(name + id);
  }
  const agent = name + "-agent-card",
    ref = { driver: "codex", nativeId: "agent-reference", strength: "strong" };
  set(db, "turn_items", "turn_item_id", agent, { nativeItemRef: ref, title: "👋".repeat(96) });
  set(db, "provider_threads", "provider_thread_id", pt, {
    status: "active",
    pendingBackgroundTasks: [
      { kind: "subagent", taskId: "agent-reference" },
      { kind: "command", taskId: "nested", parentTaskId: "agent-reference" },
      { kind: "command", taskId: "external", description: "format    files", awaited: true },
      { kind: "command", taskId: "other-shell", parentTaskId: "other-agent" },
    ],
  });
  db.prepare(
    "UPDATE orchestration_v2_projection_provider_threads SET status='active' WHERE provider_thread_id=?",
  ).run(pt);
  for (const [suffix, status] of [
    ["bound", "ready"],
    ["detached", "ready"],
    ["error", "error"],
  ]) {
    const id = name + suffix,
      sess = {
        id,
        driver: "codex",
        providerInstanceId: "codex",
        status,
        cwd: "/fixture",
        model: null,
        capabilities,
        extensionStatuses: [{ key: "tool", text: "running" }],
        createdAt: at,
        updatedAt: at,
        lastError: status === "error" ? "keep this message" : "old",
      };
    db.prepare(
      "INSERT INTO orchestration_v2_projection_provider_sessions(provider_session_id,thread_id,provider,provider_instance_id,driver,status,updated_at,payload_json) VALUES(?,?,'codex','codex','codex',?,?,?)",
    ).run(id, name, status, at, JSON.stringify(sess));
    if (suffix !== "detached")
      db.prepare(
        "INSERT INTO orchestration_v2_projection_provider_session_bindings(provider_session_id,thread_id) VALUES(?,?)",
      ).run(id, name);
  }
}

function recoveredTree(db, name, trigger) {
  const observed = nativeState(db, name);
  assert.ok(
    observed.tasks.every(
      (t) => t.status === (t.id === name + "-delegate" ? "running" : "cancelled"),
    ),
  );
  assert.equal(
    db
      .prepare(
        "SELECT json_extract(payload_json,'$.completionWake') AS wake FROM orchestration_v2_projection_subagents WHERE subagent_id=?",
      )
      .get(name + "-delegate").wake,
    "always",
  );
  const note = JSON.parse(
    db
      .prepare("SELECT payload_json FROM orchestration_v2_projection_runs WHERE run_id=?")
      .get("active-" + name).payload_json,
  ).restartCancelledBackgroundWork;
  assert.ok(note.some((w) => w.kind === "subagent" && w.label.endsWith(" (id agent-reference)")));
  assert.equal(note.find((w) => w.id === name + "shell").awaited, true);
  assert.ok(note.some((w) => w.kind === "monitor" && w.id === name + "persistent"));
  assert.ok(!note.some((w) => w.id === "nested"));
  const sessions = db
    .prepare(
      "SELECT provider_session_id,status,json_extract(payload_json,'$.lastError') AS error,json_extract(payload_json,'$.extensionStatuses') AS extensions FROM orchestration_v2_projection_provider_sessions WHERE thread_id=? ORDER BY provider_session_id",
    )
    .all(name);
  assert.deepEqual(
    sessions.map((v) => [v.status, v.error, v.extensions]),
    [
      ["stopped", null, "[]"],
      ["stopped", null, "[]"],
      ["error", "keep this message", "[]"],
    ],
  );
  const changes = db
    .prepare(
      "SELECT stream_id,event_type,metadata_json,payload_json FROM orchestration_events WHERE command_id LIKE ? AND stream_id IN (?,?,?) ORDER BY sequence",
    )
    .all("command:runtime-reconcile:" + trigger + ":%", name, name + "-child", name + "-grand")
    .map((r) => [
      r.stream_id,
      r.event_type,
      JSON.parse(r.metadata_json),
      JSON.parse(r.payload_json),
    ]);
  return { observed, note, changes, sessions };
}

async function exercise(binary, dir) {
  await mkdir(dir);
  await mkdir(path.join(dir, "userdata"));
  await writeFile(
    path.join(dir, "userdata/settings.json"),
    JSON.stringify({ continueThreadsAfterServerUpdate: false }),
  );
  const seen = {};
  await withServer(binary, dir, async (db, http, auth) => {
    const a = await connect(auth),
      b = await connect(auth);
    const command = (id, threadId, runId, fields = {}, client = a) =>
      client.call("orchestration.dispatchCommand", {
        type: "run.interrupt",
        threadId,
        commandId: id,
        runId,
        ...fields,
      });
    try {
      assert.equal(
        (
          await firstFrame(auth, "projects.mutate", {
            type: "project.create",
            commandId: "p",
            projectId: "p",
            workspaceRoot: dir,
            title: "Interrupt",
          })
        )._tag,
        "Success",
      );
      seen.missing = await command("missing", "absent", "missing-run");
      for (const name of [
        "preparing",
        "starting",
        "running",
        "no-attempt",
        "no-root",
        "detached",
        "native-running",
        "native-orphan",
        "native-background",
        "background",
        "earlier-turn",
        "persistent-only",
        "waiting",
        "queued",
        "completed",
        "archived",
        "deleted",
        "rollback",
        "tree",
      ]) {
        seedActive(db, name, "running");
        const queued = await a.call("orchestration.dispatchCommand", {
          type: "message.dispatch",
          threadId: name,
          commandId: name + "-enqueue",
          messageId: name + "-message",
          createdBy: "user",
          creationSource: "web",
          text: "queued",
          attachments: [],
          dispatchMode: { type: "queue_after_active" },
        });
        assert.equal(queued._tag, "Success");
        const rid = "run:thread:" + name + ":ordinal:2";
        const r = JSON.parse(
          db
            .prepare("SELECT payload_json FROM orchestration_v2_projection_runs WHERE run_id=?")
            .get(rid).payload_json,
        );
        const native = name.startsWith("native-");
        const background = [
          "native-background",
          "background",
          "earlier-turn",
          "persistent-only",
        ].includes(name);
        const status = background
          ? name === "earlier-turn"
            ? "failed"
            : "completed"
          : ["waiting", "completed", "queued", "preparing", "starting"].includes(name)
            ? name
            : "running";
        set(db, "runs", "run_id", rid, { status, queuePosition: null });
        db.prepare("UPDATE orchestration_v2_projection_runs SET status=? WHERE run_id=?").run(
          status,
          rid,
        );
        if (name === "no-root")
          db.prepare("DELETE FROM orchestration_v2_projection_nodes WHERE node_id=?").run(
            r.rootNodeId,
          );
        if (name === "no-attempt")
          db.prepare("DELETE FROM orchestration_v2_projection_run_attempts WHERE attempt_id=?").run(
            r.activeAttemptId,
          );
        if (name === "archived" || name === "deleted") {
          const field = name + "At";
          set(db, "threads", "thread_id", name, { [field]: at });
          db.prepare(
            "UPDATE orchestration_v2_projection_threads SET " + name + "_at=? WHERE thread_id=?",
          ).run(at, name);
        }
        if (name === "preparing" || name === "rollback") {
          item(
            db,
            name,
            name + "-preparation",
            2000001,
            "command_execution",
            { input: "Preparing workspace", status: "running", completedAt: null },
            rid,
            r.rootNodeId,
          );
          db.prepare(
            "UPDATE orchestration_v2_projection_turn_items SET status='running' WHERE turn_item_id=?",
          ).run(name + "-preparation");
          for (const [kind, phase] of [
            ["provider-turn.start", "pending"],
            ["provider-turn.restart", "running"],
            ["provider-session.detach", "succeeded"],
          ]) {
            db.prepare(
              "INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at,lease_owner) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
            ).run(
              name + kind,
              "old",
              name,
              kind,
              JSON.stringify({ type: kind, runId: rid }),
              phase,
              1,
              at,
              at,
              at,
              phase === "running" ? "old-worker" : null,
            );
          }
        }
        if (background) {
          const earlier = "active-" + name;
          db.prepare(
            "UPDATE orchestration_v2_projection_runs SET status='completed',payload_json=json_set(payload_json,'$.status','completed') WHERE run_id=?",
          ).run(earlier);
          for (const [idx, type, fields] of [
            [1, "dynamic_tool", { toolName: "persistent", input: { persistent: true } }],
            ...(name === "persistent-only"
              ? []
              : [
                  [2, "command_execution", { input: "build" }],
                  [3, "dynamic_tool", { toolName: "watch", input: {} }],
                ]),
          ]) {
            const id = name + "-work-" + idx;
            item(
              db,
              name,
              id,
              2000000 + idx,
              type,
              {
                ...fields,
                status: "running",
                completedAt: null,
                providerThreadId: r.providerThreadId,
              },
              idx === 2 ? earlier : rid,
            );
            db.prepare(
              "UPDATE orchestration_v2_projection_turn_items SET status='running' WHERE turn_item_id=?",
            ).run(id);
          }
          if (name !== "persistent-only")
            set(db, "provider_threads", "provider_thread_id", r.providerThreadId, {
              pendingBackgroundTasks: [{ kind: "command", taskId: "shell" }],
            });
        }
        if (name === "detached" || name === "native-running" || background) {
          const t = {
            id: "native-turn-" + name,
            providerThreadId: r.providerThreadId,
            nodeId: r.rootNodeId,
            runAttemptId: name === "earlier-turn" ? "historical-attempt" : r.activeAttemptId,
            nativeTurnRef: { driver: "codex", nativeId: "turn-old", strength: "strong" },
            ordinal: 1,
            status: background ? "completed" : "running",
            startedAt: at,
            completedAt: background ? at : null,
          };
          db.prepare(
            "INSERT INTO orchestration_v2_projection_provider_turns(provider_turn_id,thread_id,provider_thread_id,node_id,run_attempt_id,ordinal,status,started_at,payload_json) VALUES(?,?,?,?,?,1,?,?,?)",
          ).run(
            t.id,
            name,
            t.providerThreadId,
            t.nodeId,
            t.runAttemptId,
            t.status,
            at,
            JSON.stringify(t),
          );
          for (const [table, key, id] of [
            ["nodes", "node_id", r.rootNodeId],
            ["run_attempts", "attempt_id", r.activeAttemptId],
          ]) {
            set(db, table, key, id, {
              status: "running",
              startedAt: at,
              ...(table === "nodes" ? { checkpointScopeId: null } : {}),
            });
            db.prepare(
              "UPDATE orchestration_v2_projection_" +
                table +
                " SET status='running' WHERE " +
                key +
                "=?",
            ).run(id);
          }
        }
        if (name === "tree") {
          seedActive(db, "child", "queued");
          seedActive(db, "grandchild", "queued");
          thread(db, "idle");
          childTask(db, name, rid, "one", "child", "running");
          childTask(db, name, rid, "same-child", "child", "completed");
          childTask(db, name, rid, "skip", "idle", "completed");
          childTask(db, "child", null, "next", "grandchild", "running");
          childTask(db, name, rid, "remote-finished", null, "completed", true);
          childTask(db, name, rid, "remote-running", null, "running", true);
        }
        let liveChild;
        const cursor = db.prepare("SELECT max(sequence) s FROM orchestration_events").get().s;
        if (native) {
          nativeTree(db, name, rid, name === "native-orphan");
          if (name === "native-orphan")
            db.prepare(
              "UPDATE orchestration_v2_projection_runs SET status='completed',payload_json=json_set(payload_json,'$.status','completed') WHERE thread_id=?",
            ).run(name);
          liveChild = b.stream("orchestration.subscribeThread", {
            threadId: name + "-child",
            afterSequence: cursor,
            requestCompletionMarker: true,
          });
          await until(
            () => liveChild.list.some((f) => f.kind === "synchronized"),
            "native child subscribed",
          );
        }
        const fields =
          name === "preparing"
            ? { reason: "Stop while preparing" }
            : name === "tree"
              ? { holdQueue: true, reason: "Parent stop" }
              : {};
        if (name === "rollback") {
          db.exec(
            "CREATE TRIGGER fail_interrupt BEFORE UPDATE ON orchestration_v2_effect_outbox WHEN NEW.status='cancelled' BEGIN SELECT RAISE(ABORT,'interrupt rollback');END",
          );
          seen.fault = await command(name, name, rid);
          assert.equal(seen.fault._tag, "Failure");
          assert.equal(
            db.prepare("SELECT count(*) n FROM orchestration_events WHERE command_id=?").get(name)
              .n,
            0,
          );
          assert.equal(
            db
              .prepare("SELECT status FROM orchestration_v2_projection_runs WHERE run_id=?")
              .get(rid).status,
            "running",
          );
          db.exec("DROP TRIGGER fail_interrupt");
        }
        if (name === "native-background") {
          const before = nativeState(db, name);
          db.exec(
            "CREATE TRIGGER fail_child_end BEFORE UPDATE ON orchestration_v2_projection_nodes WHEN NEW.node_id='native-background-grand-root' BEGIN SELECT RAISE(ABORT,'child rollback'); END",
          );
          seen.childFailure = await command(name, name, rid, fields);
          assert.equal(seen.childFailure._tag, "Failure");
          assert.deepEqual(nativeState(db, name), before);
          assert.equal(
            db.prepare("SELECT count(*) n FROM orchestration_events WHERE command_id=?").get(name)
              .n,
            0,
          );
          assert.equal(
            db
              .prepare("SELECT count(*) n FROM orchestration_command_receipts WHERE command_id=?")
              .get(name).n,
            0,
          );
          db.exec("DROP TRIGGER fail_child_end");
        }
        if (name === "native-orphan") fields.type = "thread.stop";
        const out = await command(name, name, rid, fields);
        seen[name] = out;
        seen[name + "-replay"] = await command(name, name, rid, fields, b);
        if (
          ["no-root", "no-attempt", "queued", "completed", "waiting", "persistent-only"].includes(
            name,
          )
        )
          assert.equal(out._tag, "Failure", name);
        else assert.equal(out._tag, "Success", name);
        if (native) {
          seen[name + "-state"] = nativeState(db, name);
          const state = seen[name + "-state"];
          assert.equal(
            state.runs.find((v) => v.id === "active-" + name + "-child").status,
            "running",
          );
          assert.equal(
            state.nodes.find((r) => r.id === name + "-child-user-root").status,
            "running",
          );
          assert.equal(
            state.nodes.find((r) => r.id === name + "-grand-root").status,
            "interrupted",
          );
          assert.ok(state.tasks.every((r) => r.status === "interrupted"));
          const rows = db
            .prepare(
              "SELECT event_id,stream_id,stream_version,sequence,event_type,payload_json FROM orchestration_events WHERE command_id=? ORDER BY sequence",
            )
            .all(name);
          seen[name + "-scope"] = rows.map((r) => [
            r.event_id.replace(/[0-9a-f-]{36}$/i, "<uuid>"),
            r.stream_id,
            r.stream_version,
          ]);
          const own = rows.filter((r) => r.stream_id === name + "-child");
          assert.ok(own.length);
          const toWire = (f) => [f.sequence, f.event.threadId, f.event.type, f.event.payload.id];
          const wanted = own.map((r) => [
            r.sequence,
            r.stream_id,
            r.event_type,
            JSON.parse(r.payload_json).id,
          ]);
          await until(
            () => liveChild.list.filter((f) => f.kind === "event").length >= wanted.length,
            "native child notifications",
          );
          assert.deepEqual(liveChild.list.filter((f) => f.kind === "event").map(toWire), wanted);
          liveChild.stop();
          const replay = a.stream("orchestration.subscribeThread", {
            threadId: name + "-child",
            afterSequence: cursor,
            requestCompletionMarker: true,
          });
          await until(
            () => replay.list.some((f) => f.kind === "synchronized"),
            "native child replay",
          );
          assert.deepEqual(replay.list.filter((f) => f.kind === "event").map(toWire), wanted);
          replay.stop();
        }
        if (background) {
          seen[name + "-items"] = db
            .prepare(
              "SELECT status FROM orchestration_v2_projection_turn_items WHERE turn_item_id LIKE ? ORDER BY turn_item_id",
            )
            .all(name + "-work-%")
            .map((v) => v.status);
          assert.deepEqual(
            seen[name + "-items"],
            name === "persistent-only" ? ["running"] : ["running", "interrupted", "interrupted"],
          );
        }
        if (name === "tree") {
          await until(
            () =>
              db
                .prepare(
                  "SELECT status FROM orchestration_v2_effect_outbox WHERE effect_id='effect:tree:delegated-tasks.stop'",
                )
                .get()?.status === "succeeded",
            "stop tree",
          );
          seen.children = db
            .prepare(
              "SELECT aggregate_id,command_type,command_id FROM orchestration_command_receipts WHERE command_id LIKE 'tree:stop:%' ORDER BY command_id",
            )
            .all();
          assert.ok(seen.children.some((r) => r.command_id === "tree:stop:grandchild"));
          assert.ok(!seen.children.some((r) => r.aggregate_id === "idle"));
          await until(
            () =>
              db
                .prepare(
                  "SELECT json_extract(payload_json,'$.remoteChild.stoppedThere') AS stopped FROM orchestration_v2_projection_subagents WHERE subagent_id='remote-finished'",
                )
                .get()?.stopped === 1,
            "forgotten remote link acknowledgement",
          );
          seen.taskStates = db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id='tree' ORDER BY subagent_id",
            )
            .all()
            .map((r) => JSON.parse(r.payload_json));
          const remote = seen.taskStates.find((t) => t.id === "remote-finished");
          assert.equal(remote.result, "previous result");
          assert.equal(remote.remoteChild.stopCount, 4);
          assert.equal(
            seen.taskStates.find((t) => t.id === "remote-running").result,
            "Stopped with its parent: Parent stop",
          );
          seen.childHeld = db
            .prepare(
              "SELECT json_extract(payload_json,'$.queueHeld') AS held FROM orchestration_v2_projection_runs WHERE thread_id IN ('child','grandchild') ORDER BY thread_id",
            )
            .all();
          assert.deepEqual(
            seen.childHeld.map((x) => x.held),
            [1, 1],
          );
        }
        const events = db
          .prepare(
            "SELECT event_type,metadata_json,payload_json FROM orchestration_events WHERE command_id=? ORDER BY sequence",
          )
          .all(name);
        seen[name + "-events"] = events.map((e) => [
          e.event_type,
          JSON.parse(e.metadata_json),
          JSON.parse(e.payload_json),
        ]);
        seen[name + "-effects"] = db
          .prepare(
            "SELECT effect_type,status,lease_owner,last_error FROM orchestration_v2_effect_outbox WHERE thread_id=? AND command_id='old' ORDER BY effect_type",
          )
          .all(name);
        if (["preparing", "starting", "running", "archived", "deleted", "rollback", "tree"].includes(name)) {
          const capture = db.prepare("SELECT status FROM orchestration_v2_effect_outbox WHERE thread_id=? AND effect_type='checkpoint.capture'");
          await until(() => capture.get(name)?.status === "succeeded", name + " capture completed");
          seen[name + "-captures"] = db.prepare("SELECT event_type FROM orchestration_events WHERE command_id=? ORDER BY sequence")
            .all("command:effect:checkpoint.capture:" + rid).map((row) => row.event_type);
          assert.ok(seen[name + "-captures"].includes("checkpoint.captured"));
        }
        if (name === "preparing") {
          assert.ok(events.some((e) => e.event_type === "run.updated"));
          assert.equal(seen[name + "-effects"].filter((x) => x.status === "cancelled").length, 2);
        }
      }
      const scopes = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
      db.exec("UPDATE auth_sessions SET scopes='[]'");
      const guest = await connect(auth);
      try {
        seen.denied = await command("denied", "preparing", "missing", {}, guest);
        assert.equal(seen.denied._tag, "Failure");
      } finally {
        guest.close();
        db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
      }
      seen.crossReceipt = await command("preparing", "starting", "missing");
      assert.equal(seen.crossReceipt._tag, "Failure");
      seen.concurrent = await Promise.all([
        command("dup", "running", "absent"),
        command("dup", "running", "absent", {}, b),
      ]).then((x) =>
        x.sort((a, b) => a.cause[0].error.cause.name.localeCompare(b.cause[0].error.cause.name)),
      );
      unfinishedTree(db, "shutdown-native");
    } finally {
      a.close();
      b.close();
    }
  });
  const disk = new DatabaseSync(path.join(dir, "userdata/statev2.sqlite"));
  try {
    seen.shutNative = recoveredTree(disk, "shutdown-native", "shutdown");
    thread(disk, "recover");
    thread(disk, "recover-child");
    childTask(disk, "recover", null, "old-child", "recover-child", "running");
    disk
      .prepare(
        "INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at,lease_owner) VALUES('recover-effect','recover-command','recover','delegated-tasks.stop',?,'running',1,?,?,?,'dead-worker')",
      )
      .run(
        JSON.stringify({ type: "delegated-tasks.stop", reason: "Recover queued stop" }),
        at,
        at,
        at,
      );
    disk.exec(
      "UPDATE orchestration_v2_projection_subagents SET payload_json=json_set(payload_json,'$.remoteChild.stoppedThere',json('false'),'$.remoteChild.stopCount',5) WHERE subagent_id='remote-finished'",
    );
  } finally {
    disk.close();
  }
  await withServer(binary, dir, async (db, http, auth) => {
    seen.nativeRestart = nativeState(db, "native-orphan");
    assert.equal(
      seen.nativeRestart.tasks.find((v) => v.id === "native-orphan-grand-cycle").status,
      "interrupted",
    );
    seen.nativeReplay = await firstFrame(auth, "orchestration.dispatchCommand", {
      type: "thread.stop",
      threadId: "native-orphan",
      commandId: "native-orphan",
    });
    assert.deepEqual(seen.nativeReplay, seen["native-orphan"]);
    seen.restart = await firstFrame(auth, "orchestration.dispatchCommand", {
      type: "run.interrupt",
      threadId: "preparing",
      commandId: "preparing",
      runId: "run:thread:preparing:ordinal:2",
    });
    await until(
      () =>
        db
          .prepare(
            "SELECT status FROM orchestration_v2_effect_outbox WHERE effect_id='recover-effect'",
          )
          .get().status === "succeeded",
      "abandoned stop effect after restart",
    );
    seen.recoveredChild = db
      .prepare(
        "SELECT aggregate_id,command_type,status FROM orchestration_command_receipts WHERE command_id='recover-command:stop:recover-child'",
      )
      .get();
    assert.equal(seen.recoveredChild?.status, "accepted");
    await until(
      () =>
        db
          .prepare(
            "SELECT json_extract(payload_json,'$.remoteChild.stoppedThere') v FROM orchestration_v2_projection_subagents WHERE subagent_id='remote-finished'",
          )
          .get().v === 1,
      "remote stop on startup",
    );
    seen.recoveredRemote = JSON.parse(
      db
        .prepare(
          "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE subagent_id='remote-finished'",
        )
        .get().payload_json,
    ).remoteChild;
    seen.durable = db
      .prepare(
        "SELECT status,result_sequence,command_type FROM orchestration_command_receipts WHERE command_id='preparing'",
      )
      .get();
    unfinishedTree(db, "crash-native");
    db.exec(
      "CREATE TRIGGER reject_recovery_note BEFORE UPDATE ON orchestration_v2_projection_runs WHEN NEW.run_id='active-crash-native' AND json_type(NEW.payload_json,'$.restartCancelledBackgroundWork')='array' BEGIN SELECT RAISE(ABORT,'late note failure'); END",
    );
    process.kill(auth.pid, "SIGKILL");
  });
  await assert.rejects(
    withServer(binary, dir, async () => assert.fail("recovery unexpectedly succeeded")),
    (err) => err.actual === 1 && err.message.includes("premature server exit"),
  );
  const failed = new DatabaseSync(path.join(dir, "userdata/statev2.sqlite"));
  try {
    const name = "crash-native";
    seen.recoveryRollback = {
      parent: nativeState(failed, name).tasks.filter((t) => t.thread_id === name),
      events: failed
        .prepare(
          "SELECT count(*) n FROM orchestration_events WHERE stream_id=? AND command_id LIKE 'command:runtime-reconcile:%'",
        )
        .get(name).n,
      receipts: failed
        .prepare(
          "SELECT count(*) n FROM orchestration_command_receipts WHERE aggregate_id=? AND command_type='provider-runtime.reconcile'",
        )
        .get(name).n,
      session: failed
        .prepare(
          "SELECT status FROM orchestration_v2_projection_provider_sessions WHERE provider_session_id=?",
        )
        .get(name + "bound").status,
    };
    assert.equal(seen.recoveryRollback.events, 0);
    assert.equal(seen.recoveryRollback.receipts, 0);
    assert.equal(seen.recoveryRollback.session, "ready");
    assert.ok(seen.recoveryRollback.parent.every((t) => t.status === "running"));
    failed.exec("DROP TRIGGER reject_recovery_note");
  } finally {
    failed.close();
  }
  await withServer(binary, dir, async (db) => {
    seen.crashNative = recoveredTree(db, "crash-native", "startup");
    assert.equal(
      seen.crashNative.changes.filter((e) => e[1] === "run.background-work-cancelled").length,
      1,
    );
  });
  await withServer(binary, dir, async (db) => {
    assert.deepEqual(recoveredTree(db, "crash-native", "startup"), seen.crashNative);
  });
  return normalize(seen);
}
try {
  const results = await Promise.allSettled([
    exercise(ref, path.join(root, "official")),
    exercise(go, path.join(root, "go")),
  ]);
  for (const [i, r] of results.entries())
    if (r.status === "rejected") {
      console.error(i ? "Go" : "release");
      throw r.reason;
    }
  const data = results.map((r) => r.value);
  for (const key of Object.keys(data[0])) assert.deepEqual(data[1][key], data[0][key], key);
  console.log(
    Object.keys(data[0]).length +
      " matching targeted interrupt observations including restart and rollback",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
