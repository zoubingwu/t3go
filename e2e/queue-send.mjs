// Send through the public composer RPC and compare the resulting queue with the release.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, rm, readFile, writeFile, realpath } from "node:fs/promises";
import { readFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { withServer, connect, firstFrame, until } from "./server-fixture.mjs";
import { thread, at } from "./thread-fixture.mjs";
import { addRun, set, message, seedActive as seed } from "./queue-fixture.mjs";
import { nativeTree, nativeState } from "./native-stop-fixture.mjs";
import capabilities from "./fixtures/codex-capabilities-0113.json" with { type: "json" };
const [official, ported] = process.argv.slice(2);
const root = await mkdtemp(path.join(os.tmpdir(), "t3-queue-send-"));
const tid = "queue";
const normalize = (v, dir) =>
  JSON.parse(
    JSON.stringify(v, (_, x) => {
      if (typeof x !== "string") return x;
      if (/^\d{4}-\d\d-\d\dT/.test(x) && Math.abs(Date.now() - Date.parse(x)) < 300000)
        return "now";
      if (x.startsWith("event:"))
        return x
          .replace(/:[a-f0-9-]{36}$/, ":uuid")
          .replace(
            /(%3Aruntime-reconcile%3A(?:shutdown|startup)%3A[^:]+?%3A)\d{4}-\d\d-\d\dT\d\d%3A\d\d%3A\d\d\.\d{3}Z/,
            "$1now",
          );
      return x.replaceAll(dir, "DIR");
    }),
  );
async function probe(binary, dir) {
  await mkdir(dir);
  const results = {};
  await withServer(binary, dir, async (db, http, auth) => {
    assert.equal(
      (
        await firstFrame(auth, "projects.mutate", {
          type: "project.create",
          commandId: "make",
          projectId: "p",
          title: "Fixture",
          workspaceRoot: dir,
        })
      )._tag,
      "Success",
    );
    for (const [id, status] of [
      [tid, "running"],
      ["setup", "preparing"],
      ["missing", "waiting"],
    ])
      seed(db, id, status);
    addRun(db, tid, "held", 2, "queued", { queueHeld: true, queuePosition: 8 });
    message(db, tid, "held");
    const a = await connect(auth),
      b = await connect(auth);
    const send = (id, extra = {}, client = a) =>
      client.call("orchestration.dispatchCommand", {
        type: "message.dispatch",
        commandId: id,
        threadId: tid,
        messageId: "msg-" + id,
        createdBy: "user",
        creationSource: "web",
        text: "prompt " + id,
        attachments: [],
        dispatchMode: { type: "queue_after_active" },
        ...extra,
      });
    try {
      const live = b.stream("orchestration.subscribeThread", {
        threadId: tid,
        afterSequence: 0,
        requestCompletionMarker: true,
      });
      await until(() => live.list.some((f) => f.kind === "synchronized"), "queue live cursor");
      seed(db, "capturing", "completed");
      db.prepare(
        "INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at,lease_owner) VALUES('effect:checkpoint.capture:active-capturing','command:effect:checkpoint.capture:active-capturing','capturing','checkpoint.capture',?,'running',1,?,?,?,'fixture')",
      ).run(
        JSON.stringify({ type: "checkpoint.capture", runId: "active-capturing", scopeId: "scope" }),
        at,
        at,
        at,
      );
      thread(db, "empty-queue");
      thread(db, "failed-tree");
      addRun(db, "failed-tree", "bad-tree", 1, "failed", {
        workspacePreparation: { type: "worktree" },
      });
      thread(db, "other-project");
      set(db, "threads", "thread_id", "other-project", { projectId: "different" });
      db.exec(
        "UPDATE orchestration_v2_projection_threads SET project_id='different' WHERE thread_id='other-project'",
      );
      for (const [threadId, planId, status] of [
        [tid, "local", "active"],
        ["empty-queue", "sibling", "active"],
        ["other-project", "foreign", "active"],
        [tid, "closed", "superseded"],
      ]) {
        const payload = {
          id: planId,
          threadId,
          runId: null,
          nodeId: "node-" + planId,
          kind: "proposed_plan",
          status,
          markdown: "Plan " + planId,
        };
        db.prepare(
          "INSERT INTO orchestration_v2_projection_plans(plan_id,thread_id,node_id,kind,status,payload_json) VALUES(?,?,?,'proposed_plan',?,?)",
        ).run(planId, threadId, payload.nodeId, status, JSON.stringify(payload));
      }
      seed(db, "no-queue", "running");
      const caps = structuredClone(capabilities);
      caps.turns.supportsQueuedMessages = false;
      const session = {
        id: "limited",
        driver: "codex",
        providerInstanceId: "codex",
        status: "stopped",
        cwd: dir,
        model: null,
        capabilities: caps,
        createdAt: at,
        updatedAt: at,
        lastError: null,
      };
      db.prepare(
        "INSERT INTO orchestration_v2_projection_provider_sessions(provider_session_id,thread_id,provider,provider_instance_id,driver,status,updated_at,payload_json) VALUES('limited','no-queue','codex','codex','codex','stopped',?,?)",
      ).run(at, JSON.stringify(session));
      db.exec(
        "INSERT INTO orchestration_v2_projection_provider_session_bindings(provider_session_id,thread_id) VALUES('limited','no-queue')",
      );
      set(db, "provider_threads", "provider_thread_id", "pt-no-queue", {
        providerSessionId: "limited",
      });
      db.exec(
        "UPDATE orchestration_v2_projection_provider_threads SET provider_session_id='limited' WHERE provider_thread_id='pt-no-queue'",
      );
      const queueCmd = (type, id, threadId, runId) =>
        a.call("orchestration.dispatchCommand", {
          type,
          commandId: id,
          threadId,
          ...(runId ? { runId } : {}),
        });
      results.emptyQueue = await queueCmd("queue.resume", "release-empty", "empty-queue");
      results.failedSetup = await queueCmd("queue.resume", "bad-tree", "failed-tree");
      results.failedReplay = await queueCmd("queue.resume", "bad-tree", "failed-tree");
      results.missingSelected = await queueCmd(
        "queued-run.start",
        "unavailable",
        "empty-queue",
        "absent",
      );
      results.activeSelected = await queueCmd("queued-run.start", "still-running", tid, "held");
      thread(db, "legacy-missing");
      addRun(db, "legacy-missing", "orphan-queue", 1, "queued", { queueHeld: true });
      message(db, "legacy-missing", "orphan-queue");
      results.missingIdentity = await queueCmd(
        "queued-run.start",
        "send-orphan",
        "legacy-missing",
        "orphan-queue",
      );
      results.identityRetry = await queueCmd(
        "queued-run.start",
        "send-orphan",
        "legacy-missing",
        "orphan-queue",
      );

      for (const [id, extra] of [
        ["plain", { explicitQueue: true }],
        ["capture", { threadId: "capturing" }],
        ["capability", { threadId: "no-queue" }],
        ["plan", { sourcePlanRef: { threadId: tid, planId: "local" } }],
        ["cross-plan", { sourcePlanRef: { threadId: "empty-queue", planId: "sibling" } }],
        ["missing-plan", { sourcePlanRef: { threadId: tid, planId: "absent" } }],
        ["closed-plan", { sourcePlanRef: { threadId: tid, planId: "closed" } }],
        ["foreign-plan", { sourcePlanRef: { threadId: "other-project", planId: "foreign" } }],
        ["gone-thread", { sourcePlanRef: { threadId: "gone", planId: "absent" } }],
        ["pick", { modelSelection: { instanceId: "claudeAgent", model: "sonnet" } }],
        ["inherit", {}],
        [
          "fresh",
          {
            freshContext: true,
            outputSchema: { type: "number" },
            context: { version: 1, records: [] },
          },
        ],
        ["setup", { threadId: "setup" }],
        ["missing", { threadId: "missing" }],
        ["invalid", { outputSchema: { contains: true } }],
        ["wrong-provider", { modelSelection: { instanceId: "absent", model: "x" } }],
        ["empty", { text: " " }],
        ["again", { messageId: "msg-plain", text: "duplicate" }],
        ["immediate", { dispatchMode: { type: "start_immediately" } }],
      ])
        results[id] = await send(id, extra);
      db.exec(
        "CREATE TRIGGER fail_queue BEFORE INSERT ON orchestration_command_receipts WHEN NEW.command_id='retry' BEGIN SELECT RAISE(ABORT,'queue failure'); END",
      );
      results.failure = await send("retry");
      assert.equal(
        db.prepare("SELECT count(*) AS n FROM orchestration_events WHERE command_id='retry'").get()
          .n,
        0,
      );
      db.exec("DROP TRIGGER fail_queue");
      results.retry = await send("retry");
      results.concurrent = await Promise.all([send("repeat"), send("repeat", {}, b)]);
      for (const [name, table] of [
        ["lost-attempt", "run_attempts"],
        ["lost-scope", "checkpoint_scopes"],
      ]) {
        seed(db, name, "running");
        results[name + "-enqueue"] = await send("enqueue-" + name, { threadId: name });
        const rid = "run:thread:" + name + ":ordinal:2";
        db.prepare("DELETE FROM orchestration_v2_projection_" + table + " WHERE thread_id=?").run(
          name,
        );
        set(db, "runs", "run_id", "active-" + name, { status: "completed", completedAt: at });
        db.prepare(
          "UPDATE orchestration_v2_projection_runs SET status='completed',completed_at=? WHERE run_id=?",
        ).run(at, "active-" + name);
        results[name] = await queueCmd("queued-run.start", "start-" + name, name, rid);
        assert.equal(
          db.prepare("SELECT status FROM orchestration_v2_projection_runs WHERE run_id=?").get(rid)
            .status,
          "failed",
        );
      }
      results.otherThreadReceipt = await send("plain", { threadId: "setup" });
      results.otherCommandReceipt = await send("release-empty", { threadId: "empty-queue" });
      results.rejectedReplay = await send("missing", { threadId: "missing" });
      for (const name of ["plain", "plan", "cross-plan", "capture", "emptyQueue", "retry"])
        assert.equal(results[name]._tag, "Success", name);
      for (const name of [
        "invalid",
        "missing",
        "capability",
        "failedSetup",
        "missingSelected",
        "activeSelected",
        "missing-plan",
        "closed-plan",
        "foreign-plan",
        "gone-thread",
        "failure",
      ])
        assert.equal(results[name]._tag, "Failure", name);
      const grants = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
      db.exec("UPDATE auth_sessions SET scopes='[]'");
      const denied = await connect(auth);
      try {
        results.deniedSend = await send("denied-send", {}, denied);
        results.deniedResume = await denied.call("orchestration.dispatchCommand", {
          type: "queue.resume",
          threadId: tid,
          commandId: "denied-resume",
        });
        results.deniedSelected = await denied.call("orchestration.dispatchCommand", {
          type: "queued-run.start",
          threadId: tid,
          commandId: "denied-start",
          runId: "held",
        });
        for (const k of ["deniedSend", "deniedResume", "deniedSelected"])
          assert.equal(results[k]._tag, "Failure", k);
      } finally {
        denied.close();
        db.prepare("UPDATE auth_sessions SET scopes=?").run(grants);
      }
      results.tables = {};
      const parse = (r) =>
        Object.fromEntries(
          Object.entries(r).map(([k, v]) => [k, k.endsWith("_json") ? JSON.parse(v) : v]),
        );
      for (const t of [
        "orchestration_events",
        "orchestration_command_receipts",
        ...[
          "threads",
          "plans",
          "provider_threads",
          "runs",
          "run_attempts",
          "nodes",
          "checkpoint_scopes",
          "messages",
          "turn_items",
        ].map((s) => "orchestration_v2_projection_" + s),
        "orchestration_v2_turn_item_positions",
        "orchestration_v2_effect_outbox",
      ]) {
        results.tables[t] = db
          .prepare("SELECT * FROM " + t + " ORDER BY rowid")
          .all()
          .map(parse);
      }
      const count = results.tables.orchestration_events.filter((e) => e.stream_id === tid).length;
      await until(
        () => live.list.filter((f) => f.kind === "event").length >= count,
        "queue live frames",
      );
      results.live = live.list;
      live.stop();
      db.exec("DELETE FROM orchestration_v2_effect_outbox WHERE lease_owner='fixture'");
    } finally {
      a.close();
      b.close();
    }
  });
  await withServer(binary, dir, async (db, http, auth) => {
    const a = await connect(auth);
    try {
      results.restart = await a.call("orchestration.dispatchCommand", {
        type: "message.dispatch",
        threadId: tid,
        commandId: "plain",
        messageId: "changed",
        createdBy: "user",
        creationSource: "web",
        text: "replay",
        attachments: [],
        dispatchMode: { type: "queue_after_active" },
      });
      results.held = db
        .prepare(
          "SELECT run_id, json_extract(payload_json,'$.queueHeld') AS held FROM orchestration_v2_projection_runs WHERE status='queued' ORDER BY ordinal,thread_id",
        )
        .all();
      const resumed = a.stream("orchestration.subscribeThread", {
        threadId: tid,
        afterSequence: 1,
        requestCompletionMarker: true,
      });
      await until(() => resumed.list.some((f) => f.kind === "synchronized"), "queue replay");
      results.resumed = resumed.list;
      resumed.stop();
    } finally {
      a.close();
    }
  });
  return normalize(results, dir);
}
async function liveDelivery(binary, dir, mode) {
  await mkdir(dir);
  dir = await realpath(dir);
  const bin = path.join(dir, "bin"),
    gate = path.join(dir, "release"),
    log = path.join(dir, "input.ndjson");
  await mkdir(bin);
  await writeFile(
    path.join(bin, "codex"),
    "#!" +
      process.execPath +
      "\n" +
      (await readFile(new URL("./fixtures/codex-attachments.mjs", import.meta.url), "utf8")),
    { mode: 0o755 },
  );
  let stopFailure, repeatedBefore, nativeFinished;
  const unread = mode === "unread";
  const automatic = unread || mode === "automatic";
  const staleTarget = mode === "stale-target";
  const secondGate = path.join(dir, "release-second");
  const repeated = mode === "interrupt-twice";
  const prestart = mode === "interrupt-prestart";
  const targeted = mode.startsWith("interrupt");
  const drain = mode === "interrupt-next";
  const stopping = mode.startsWith("stop") || targeted;
  const rejected = mode === "stop-reject" || mode === "stop-inactive";
  const cut = mode === "crash" || mode === "shutdown";
  await mkdir(path.join(dir, "userdata"), { recursive: true });
  await writeFile(
    path.join(dir, "userdata/settings.json"),
    JSON.stringify({ continueThreadsAfterServerUpdate: false }),
  );
  const env = {
    PATH: bin + path.delimiter + process.env.PATH,
    T3GO_FIXTURE_GATE: gate,
    ...(staleTarget ? { T3GO_FIXTURE_NEXT_GATE: secondGate } : {}),
    ...(prestart ? { T3GO_FIXTURE_THREAD_GATE: gate } : {}),
    ...(rejected
      ? {
          T3GO_FIXTURE_STOP_ERROR:
            mode === "stop-inactive" ? "Target turn is not active" : "Fixture refused Stop",
        }
      : {}),
    T3GO_FIXTURE_LOG: log,
  };
  const inputs = () => {
    try {
      return readFileSync(log, "utf8")
        .trim()
        .split("\n")
        .map(JSON.parse)
        .filter((v) => v[0] === "turn/start")
        .map((v) => v[1]);
    } catch (e) {
      if (e.code === "ENOENT") return [];
      throw e;
    }
  };
  const prompts = () =>
    inputs().map((input) =>
      input
        .filter((x) => x.type === "text")
        .map((x) => x.text)
        .join(" "),
    );
  const states = (db) =>
    db
      .prepare(
        "SELECT status FROM orchestration_v2_projection_runs WHERE thread_id='real' ORDER BY ordinal",
      )
      .all()
      .map((r) => r.status);
  const ok = (r) => {
    assert.equal(r._tag, "Success", JSON.stringify(r));
    return r.value;
  };
  await withServer(
    binary,
    dir,
    async (db, http, auth) => {
      const c = await connect(auth);
      try {
        ok(
          await c.call("projects.mutate", {
            type: "project.create",
            projectId: "p",
            commandId: "p",
            title: "Queue",
            workspaceRoot: dir,
          }),
        );
        ok(
          await c.call("orchestration.launchThread", {
            threadId: "real",
            commandId: "first",
            projectId: "p",
            title: "Queue",
            modelSelection: { instanceId: "codex", model: "fixture" },
            runtimeMode: "auto",
            interactionMode: "default",
            workspaceStrategy: { type: "root" },
            initialMessage: { messageId: "first-msg", text: "first prompt", attachments: [] },
          }),
        );
        if (prestart)
          await until(() => {
            try {
              return readFileSync(log, "utf8").includes('"thread/start"');
            } catch (e) {
              if (e.code !== "ENOENT") throw e;
            }
          }, "native thread initialization");
        else await until(() => prompts().length === 1, "provider received first prompt");
        const attachments = [];
        if (mode === "resume") {
          const file = { type: "image", name: "queue.png", mimeType: "image/png", sizeBytes: 4 };
          const url = ok(await c.call("attachments.createUploadUrl", file));
          const response = await fetch(auth.base + url.relativeUrl, {
            method: "POST",
            body: Buffer.from([137, 80, 78, 71]),
          });
          assert.equal(response.status, 204);
          attachments.push({ ...file, id: url.attachmentId });
        }
        for (const id of ["second", "third"])
          ok(
            await c.call("orchestration.dispatchCommand", {
              type: "message.dispatch",
              commandId: id,
              threadId: "real",
              messageId: id + "-msg",
              createdBy: "user",
              creationSource: "web",
              text: id + " prompt",
              attachments: id === "third" ? attachments : [],
              ...(mode === "resume" && id === "second" ? { freshContext: true } : {}),
              dispatchMode: { type: "queue_after_active" },
              explicitQueue: true,
            }),
          );
        if (repeated || cut || unread) {
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE status='running'",
                )
                .get(),
            "steer target active",
          );
          ok(
            await c.call("orchestration.dispatchCommand", {
              type: "message.dispatch",
              threadId: "real",
              commandId: "unread",
              messageId: "unread",
              createdBy: "user",
              creationSource: "web",
              text: "Still unread?",
              attachments: [],
              dispatchMode: { type: "steer_active", targetRunId: "run:thread:real:ordinal:1" },
            }),
          );
          await until(
            () =>
              db
                .prepare(
                  "SELECT status FROM orchestration_v2_effect_outbox WHERE command_id='unread'",
                )
                .get()?.status === "succeeded",
            "steer delivered",
          );
          // Simulate a provider that marks its accepted input pending until it reads it.
          db.exec(
            "UPDATE orchestration_v2_projection_turn_items SET status='pending',payload_json=json_set(payload_json,'$.status','pending','$.completedAt',NULL) WHERE turn_item_id='turn-item:message:unread'",
          );
        }
        assert.equal(prompts().length, prestart ? 0 : 1);
        assert.deepEqual(states(db).slice(1), ["queued", "queued"]);
        if (staleTarget) {
          await writeFile(gate, "go");
          await until(
            () => prompts().length === 2 && states(db).join(",") === "completed,running,queued",
            "second run active",
          );
          stopFailure = await c.call("orchestration.dispatchCommand", {
            type: "run.interrupt",
            threadId: "real",
            commandId: "stale-stop",
            runId: "run:thread:real:ordinal:1",
            holdQueue: true,
          });
          assert.equal(stopFailure._tag, "Failure");
          assert.equal(readFileSync(log, "utf8").includes('"turn/interrupt"'), false);
          await writeFile(secondGate, "go");
          await until(
            () => states(db).every((status) => status === "completed"),
            "remaining runs finished",
          );
          assert.deepEqual(prompts(), ["first prompt", "second prompt", "third prompt"]);
          return;
        }
        if (prestart) {
          const cmd = {
            type: "run.interrupt",
            threadId: "real",
            runId: "run:thread:real:ordinal:1",
            commandId: "stop",
            holdQueue: true,
          };
          const receipt = ok(await c.call("orchestration.dispatchCommand", cmd));
          assert.deepEqual(ok(await c.call("orchestration.dispatchCommand", cmd)), receipt);
          assert.deepEqual(states(db), ["interrupted", "queued", "queued"]);
          await writeFile(gate, "go");
          await until(
            () =>
              db
                .prepare(
                  "SELECT status FROM orchestration_v2_effect_outbox WHERE effect_type='delegated-tasks.stop'",
                )
                .get()?.status === "succeeded",
            "stop children after prestart cancellation",
          );
          return;
        }
        if (stopping) {
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE status='running'",
                )
                .get(),
            "turn started before Stop",
          );
          if (mode === "stop-native") nativeTree(db, "real", "run:thread:real:ordinal:1", false);
          const stop = {
            type: targeted ? "run.interrupt" : "thread.stop",
            ...(targeted ? { runId: "run:thread:real:ordinal:1", holdQueue: !drain } : {}),
            threadId: "real",
            commandId: "stop",
            reason: "Pause before next message",
          };
          if (targeted) {
            const bogus = { ...stop, commandId: "wrong-run", runId: "run:thread:real:ordinal:3" };
            stopFailure = await c.call("orchestration.dispatchCommand", bogus);
            assert.equal(stopFailure._tag, "Failure");
            assert.equal(readFileSync(log, "utf8").includes('"turn/interrupt"'), false);
          }
          if (mode === "stop") {
            db.exec(
              "CREATE TRIGGER stop_fault BEFORE INSERT ON orchestration_v2_effect_outbox WHEN NEW.effect_type='provider-turn.interrupt' BEGIN SELECT RAISE(ABORT,'stop outbox fault'); END",
            );
            stopFailure = await c.call("orchestration.dispatchCommand", stop);
            assert.equal(stopFailure._tag, "Failure");
            assert.equal(
              db
                .prepare("SELECT count(*) AS n FROM orchestration_events WHERE command_id='stop'")
                .get().n,
              0,
            );
            assert.equal(
              db
                .prepare(
                  "SELECT count(*) AS n FROM orchestration_command_receipts WHERE command_id='stop'",
                )
                .get().n,
              0,
            );
            assert.equal(
              db
                .prepare(
                  "SELECT count(*) AS n FROM orchestration_v2_projection_runs WHERE json_extract(payload_json,'$.queueHeld') IS 1",
                )
                .get().n,
              0,
            );
            assert.equal(readFileSync(log, "utf8").includes('"turn/interrupt"'), false);
            db.exec("DROP TRIGGER stop_fault");
          }
          const receipt = ok(await c.call("orchestration.dispatchCommand", stop));
          assert.deepEqual(ok(await c.call("orchestration.dispatchCommand", stop)), receipt);
          assert.deepEqual(
            db
              .prepare(
                "SELECT json_extract(payload_json,'$.queueHeld') AS held FROM orchestration_v2_projection_runs WHERE status='queued' ORDER BY ordinal",
              )
              .all()
              .map((r) => r.held),
            drain ? [null, null] : [1, 1],
          );
          await until(
            () => readFileSync(log, "utf8").includes('"turn/interrupt"'),
            "provider interrupt",
          );
          if (repeated) {
            const repeat = ok(
              await c.call("orchestration.dispatchCommand", {
                ...stop,
                commandId: "again",
                reason: "Updated stop reason",
              }),
            );
            assert.ok(repeat.sequence > receipt.sequence);
            repeatedBefore = db
              .prepare(
                "SELECT command_id,effect_type,status,attempt_count FROM orchestration_v2_effect_outbox WHERE command_id IN ('stop','again') ORDER BY rowid",
              )
              .all();
            assert.deepEqual(
              repeatedBefore.map((r) => r.status),
              ["running", "pending", "pending", "pending"],
            );
          }
          if (mode === "stop-timeout") {
            const marker = () =>
              JSON.parse(
                db
                  .prepare(
                    "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE type='run_interrupt_request'",
                  )
                  .get().payload_json,
              );
            await until(() => marker().unresponsiveAt, "provider missed its Stop deadline");
            const { startedAt, updatedAt, unresponsiveAt } = marker();
            assert.equal(updatedAt, unresponsiveAt);
            assert.ok(Date.parse(unresponsiveAt) - Date.parse(startedAt) >= 9900);
            assert.deepEqual(states(db), ["running", "queued", "queued"]);
          }
          if (rejected) {
            await until(() => states(db)[0] === "interrupted", "native interrupt refusal");
            await until(
              () =>
                db
                  .prepare(
                    "SELECT status FROM orchestration_v2_effect_outbox WHERE command_id='stop'",
                  )
                  .get()?.status === "succeeded",
              "settled interrupt retry",
            );
          }
          await writeFile(gate, "go");
          await until(() => states(db)[0] === "interrupted", "stopped active run");
          if (repeated) {
            const notice = await until(
              () =>
                db
                  .prepare(
                    "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE type='system_notice' AND json_extract(payload_json,'$.title')='Steer delivery not confirmed'",
                  )
                  .get(),
              "live Stop marks unread steer",
            );
            assert.equal(
              JSON.parse(notice.payload_json).message,
              'The agent did not confirm reading your steer before Stop. It may not have been delivered. Resend it if needed: "Still unread?"',
            );
            assert.equal(
              db
                .prepare(
                  "SELECT status FROM orchestration_v2_projection_turn_items WHERE turn_item_id='turn-item:message:unread'",
                )
                .get().status,
              "cancelled",
            );
          }
          await until(
            () =>
              db
                .prepare(
                  "SELECT count(*) n FROM orchestration_v2_effect_outbox WHERE command_id IN ('stop','again') AND status='succeeded'",
                )
                .get().n === (repeated ? 4 : targeted && !drain ? 2 : 1),
            "interrupt effects settled before shutdown",
          );
          if (mode === "stop-native") {
            const descendants = nativeState(db, "real");
            assert.equal(
              descendants.nodes.find((r) => r.id === "real-grand-root").status,
              "interrupted",
            );
            assert.equal(
              descendants.nodes.find((r) => r.id === "real-child-user-root").status,
              "running",
            );
            assert.ok(descendants.tasks.every((r) => r.status === "interrupted"));
            nativeFinished = db
              .prepare(
                "SELECT stream_id,event_type,json_extract(payload_json,'$.id') id FROM orchestration_events WHERE command_id LIKE 'effect:stop:%:background-work-settled' ORDER BY sequence",
              )
              .all();
          }
          if (drain)
            await until(
              () => states(db).filter((v) => v === "completed").length === 2,
              "automatic delivery after interrupt",
            );
          return;
        }
        if (cut) {
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 AS active FROM orchestration_v2_projection_provider_turns WHERE status='running'",
                )
                .get(),
            "native turn acknowledgement recorded",
          );
          if (mode === "crash") process.kill(auth.pid, "SIGKILL");
          return;
        }
        if (!automatic)
          db.exec(
            "UPDATE orchestration_v2_projection_runs SET payload_json=json_set(payload_json,'$.queueHeld',json('true')) WHERE status='queued'",
          );
        await writeFile(gate, "go");
        await until(
          () =>
            states(db).filter((s) => s === "completed").length === (unread ? 4 : automatic ? 3 : 1),
          "first completion",
        );
        if (!automatic)
          await until(
            () =>
              db
                .prepare(
                  "SELECT status FROM orchestration_v2_effect_outbox WHERE effect_id='effect:checkpoint.capture:run:thread:real:ordinal:1'",
                )
                .get()?.status === "succeeded",
            "first checkpoint committed before restart",
          );
      } finally {
        if (!cut) await writeFile(gate, "go");
        if (staleTarget) await writeFile(secondGate, "go");
        c.close();
      }
    },
    env,
  );
  await writeFile(gate, "go");
  return withServer(
    binary,
    dir,
    async (db, http, auth) => {
      const c = await connect(auth);
      try {
        if (prestart) {
          const items = db
            .prepare(
              "SELECT type,json_extract(payload_json,'$.message') AS message FROM orchestration_v2_projection_turn_items WHERE type IN ('run_interrupt_result','run_interrupt_request') ORDER BY ordinal",
            )
            .all();
          assert.deepEqual(
            items.map((x) => x.message),
            ["Stopped by user", "Run interrupted before provider start"],
          );
          assert.deepEqual(prompts(), []);
          return { items, prompts: prompts(), states: states(db) };
        }
        if (stopping) {
          const marker = db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE type='run_interrupt_request'",
            )
            .get();
          const request = JSON.parse(marker.payload_json);
          assert.equal(
            request.message,
            repeated ? "Updated stop reason" : "Pause before next message",
          );
          const held = db
            .prepare(
              "SELECT json_extract(payload_json,'$.queueHeld') AS held FROM orchestration_v2_projection_runs WHERE status='queued' ORDER BY ordinal",
            )
            .all()
            .map((r) => r.held);
          assert.deepEqual(held, drain ? [] : [1, 1]);
          assert.deepEqual(
            prompts(),
            drain ? ["first prompt", "second prompt", "third prompt"] : ["first prompt"],
          );
          const result = JSON.parse(
            db
              .prepare(
                "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE type='run_interrupt_result'",
              )
              .get().payload_json,
          );
          assert.equal(result.message, request.message);
          assert.equal(result.parentItemId, request.id);
          assert.equal(result.providerTurnId, null);
          const effect = db
            .prepare(
              "SELECT effect_id,payload_json,status,attempt_count,lease_owner FROM orchestration_v2_effect_outbox WHERE command_id='stop' AND effect_type='provider-turn.interrupt'",
            )
            .get();
          const payload = JSON.parse(effect.payload_json);
          assert.deepEqual(payload, {
            type: "provider-turn.interrupt",
            providerSessionId: "provider-session:provider-instance:codex:shared",
            providerThreadId: request.providerThreadId,
            providerTurnId: request.providerTurnId,
          });
          assert.equal(
            effect.effect_id,
            "effect:stop:provider-turn.interrupt:" + request.providerTurnId,
          );
          assert.deepEqual(
            [effect.status, effect.attempt_count, effect.lease_owner],
            ["succeeded", mode === "stop-reject" ? 2 : 1, null],
          );
          const internal = db
            .prepare(
              "SELECT command_id,command_type,status FROM orchestration_command_receipts WHERE command_id LIKE 'effect:stop:%' ORDER BY command_id",
            )
            .all();
          assert.deepEqual(
            internal.map((r) => [
              r.command_id.slice(effect.effect_id.length),
              r.command_type,
              r.status,
            ]),
            mode === "stop-timeout"
              ? [[":unresponsive", "thread.interrupt.unresponsive", "accepted"]]
              : [[":background-work-settled", "thread.background-work.settle", "accepted"]],
          );
          assert.equal(request.unresponsiveAt !== undefined, mode === "stop-timeout");
          const count = readFileSync(log, "utf8")
            .split("\n")
            .filter((line) => line.includes('"turn/interrupt"')).length;
          assert.equal(count, 1);
          return {
            held,
            prompts: prompts(),
            states: states(db),
            stopFailure,
            ...(nativeFinished ? { nativeFinished } : {}),
            repeatedBefore,
            result: [result.id, result.status, result.ordinal],
            stop: [
              request.id,
              request.runId,
              request.nodeId,
              request.status,
              request.providerTurnId !== null,
            ],
          };
        }
        if (cut) {
          const runs = db
            .prepare(
              "SELECT run_id,status,json_extract(payload_json,'$.queueHeld') AS held FROM orchestration_v2_projection_runs ORDER BY ordinal",
            )
            .all();
          const attempts = db
            .prepare(
              "SELECT run_id,status FROM orchestration_v2_projection_run_attempts ORDER BY run_id",
            )
            .all();
          const nodes = db
            .prepare("SELECT run_id,status FROM orchestration_v2_projection_nodes ORDER BY run_id")
            .all();
          const provider = db
            .prepare(
              "SELECT status,ordinal,run_attempt_id FROM orchestration_v2_projection_provider_turns ORDER BY ordinal",
            )
            .all();
          const notices = db
            .prepare(
              "SELECT run_id,json_extract(payload_json,'$.title') AS title,json_extract(payload_json,'$.message') AS message FROM orchestration_v2_projection_turn_items WHERE type='system_notice' AND turn_item_id LIKE '%server-recovery' ORDER BY ordinal",
            )
            .all();
          assert.deepEqual(
            runs.map((r) => [r.status, r.held]),
            [
              ["cancelled", null],
              ["queued", 1],
              ["queued", 1],
              ["queued", 1],
            ],
          );
          const recovered = db
            .prepare(
              "SELECT run_id,json_extract(payload_json,'$.queuePosition') AS pos FROM orchestration_v2_projection_runs WHERE json_extract(payload_json,'$.userMessageId')='unread'",
            )
            .all();
          assert.deepEqual(
            recovered.map((r) => [r.run_id, r.pos]),
            [["run:thread:real:ordinal:4", 3]],
          );
          assert.equal(provider[0].status, "cancelled");
          assert.equal(notices.length, 1);
          return { prompts: prompts(), runs, attempts, nodes, provider, notices };
        }
        if (!automatic && !staleTarget) {
          assert.deepEqual(
            db
              .prepare(
                "SELECT json_extract(payload_json,'$.queueHeld') AS held FROM orchestration_v2_projection_runs WHERE status='queued'",
              )
              .all()
              .map((x) => x.held),
            [1, 1],
          );
          assert.deepEqual(states(db), ["completed", "queued", "queued"]);
          assert.deepEqual(prompts(), ["first prompt"]);
          const cmd =
            mode === "new-send"
              ? {
                  type: "message.dispatch",
                  threadId: "real",
                  commandId: "new",
                  messageId: "new-msg",
                  createdBy: "user",
                  creationSource: "web",
                  text: "new prompt",
                  attachments: [],
                  dispatchMode: { type: "start_immediately" },
                }
              : {
                  type: mode === "selected" ? "queued-run.start" : "queue.resume",
                  threadId: "real",
                  commandId: "release",
                  ...(mode === "selected" ? { runId: "run:thread:real:ordinal:3" } : {}),
                };
          const receipt = ok(await c.call("orchestration.dispatchCommand", cmd));
          assert.deepEqual(ok(await c.call("orchestration.dispatchCommand", cmd)), receipt);
        }
        await until(
          () =>
            states(db).filter((s) => s === "completed").length ===
            (mode === "new-send" || unread ? 4 : 3),
          "completed queued turns after restart",
        );
        const items = db
          .prepare(
            "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE type='user_message' AND json_extract(payload_json,'$.inputIntent')='queued_turn' ORDER BY ordinal",
          )
          .all()
          .map((r) => JSON.parse(r.payload_json));
        const runs = db
          .prepare("SELECT payload_json FROM orchestration_v2_projection_runs ORDER BY ordinal")
          .all()
          .map((r) => JSON.parse(r.payload_json));
        const turns = db
          .prepare(
            "SELECT run_attempt_id,ordinal,status,payload_json FROM orchestration_v2_projection_provider_turns ORDER BY ordinal",
          )
          .all()
          .map((r) => {
            const p = JSON.parse(r.payload_json);
            assert.equal(
              p.id,
              "provider-turn:provider:codex:native-turn:" + p.nativeTurnRef.nativeId,
            );
            return [r.run_attempt_id, r.ordinal, r.status, p.turnTokenUsage];
          });
        const delivered = prompts();
        if (mode === "resume") {
          const attachment = db
            .prepare(
              "SELECT json_extract(payload_json,'$.attachments[0].id') AS id FROM orchestration_v2_projection_messages WHERE message_id='third-msg'",
            )
            .get().id;
          assert.match(attachment, /^real-[0-9a-f-]{36}$/);
          const persisted = path.join(dir, "userdata", "attachments", attachment + ".png");
          assert.deepEqual(await readFile(persisted), Buffer.from([137, 80, 78, 71]));
          assert.equal(
            delivered[2],
            'third prompt\n\n[Attached image "queue.png" is saved at: ' + persisted + "]",
          );
          delivered[2] = "third prompt";
        }
        return {
          ...(staleTarget ? { stopFailure } : {}),
          turns,
          providerThreads: runs.map((r) => r.providerThreadId),
          images: inputs().flatMap((list) =>
            list.filter((x) => x.type === "image").map((x) => x.url),
          ),
          prompts: delivered,
          states: states(db),
          messages: items.map((r) => [r.messageId, r.text, r.inputIntent, r.ordinal, r.status]),
          runs: runs
            .slice(1)
            .map((r) => [
              r.id,
              r.ordinal,
              r.queuePosition,
              r.explicitQueue,
              r.status,
              r.userMessageId,
            ]),
          effects: db
            .prepare(
              "SELECT command_id,status,attempt_count,lease_owner,payload_json FROM orchestration_v2_effect_outbox WHERE command_id LIKE 'command:system:start-queued:%' ORDER BY rowid",
            )
            .all()
            .map((r) => ({ ...r, payload_json: JSON.parse(r.payload_json) })),
        };
      } finally {
        await writeFile(gate, "go");
        c.close();
      }
    },
    env,
  );
}

try {
  const r = await Promise.allSettled([
    probe(official, path.join(root, "ref")),
    probe(ported, path.join(root, "go")),
  ]);
  for (const [i, v] of r.entries())
    if (v.status === "rejected") {
      console.error(i ? "Go" : "release");
      throw v.reason;
    }
  const [a, b] = r.map((v) => v.value);
  for (const k of Object.keys(a)) assert.deepEqual(b[k], a[k], k);
  for (const mode of [
    "automatic",
    "unread",
    "resume",
    "selected",
    "new-send",
    "shutdown",
    "crash",
    "stop",
    "stop-native",
    "stop-timeout",
    "stop-reject",
    "stop-inactive",
    "interrupt-hold",
    "interrupt-next",
    "interrupt-prestart",
    "interrupt-twice",
    "stale-target",
  ]) {
    const live = await Promise.allSettled([
      liveDelivery(official, path.join(root, "release-" + mode), mode),
      liveDelivery(ported, path.join(root, "go-" + mode), mode),
    ]);
    for (const [i, v] of live.entries())
      if (v.status === "rejected") {
        console.error(mode, i ? "Go" : "Release");
        throw v.reason;
      }
    assert.deepEqual(live[1].value, live[0].value, mode);
    if (mode === "resume") {
      assert.deepEqual(live[1].value.images, ["data:image/png;base64,iVBORw=="]);
      const conversations = live[1].value.providerThreads;
      assert.notEqual(conversations[0], conversations[1]);
      assert.equal(conversations[1], conversations[2]);
    }
    const order =
      mode === "interrupt-prestart"
        ? []
        : mode === "crash" ||
            mode === "shutdown" ||
            mode.startsWith("stop") ||
            mode === "interrupt-hold" ||
            mode === "interrupt-twice"
          ? ["first"]
          : mode === "selected"
            ? ["first", "third", "second"]
            : mode === "new-send"
              ? ["first", "new", "second", "third"]
              : ["first", "second", "third"];
    assert.deepEqual(
      live[1].value.prompts,
      mode === "unread"
        ? ["first prompt", "second prompt", "third prompt", "Still unread?"]
        : order.map((s) => s + " prompt"),
    );
  }
  console.log(
    "Matched queue commands, receipts, persisted projections, live and replayed events. The local Codex fixture verified delivery order, manual resume, selected starts, graceful shutdown, process loss and native turn interruption.",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
