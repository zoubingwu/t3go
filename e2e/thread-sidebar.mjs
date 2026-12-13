// Drive the real RPC, inspect the durable event and projection, and reconnect.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { withServer, connect, until, firstFrame } from "./server-fixture.mjs";
import { thread, runRow, item, at } from "./thread-fixture.mjs";

const bins = process.argv.slice(2, 4).map((p) => path.resolve(p));
assert.equal(bins.length, 2);
const base = await mkdtemp(path.join(os.tmpdir(), "t3go-sidebar-"));
const expected = new Map();
const future = "2099-07-03T10:00:00+08:00";
try {
  for (const [i, bin] of bins.entries()) {
    const dir = path.join(base, String(i));
    await mkdir(path.join(dir, "userdata"), { recursive: true });
    await writeFile(path.join(dir, "userdata/settings.json"), JSON.stringify({ threadGroupsEnabled: true }));
    const times = new Map();
    const seen = new Set();
    const normalize = (x) =>
      x === undefined
        ? null
        : JSON.parse(
            JSON.stringify(x, (k, v) =>
              typeof v === "string"
                ? (times.get(v) ?? v.replace(/^event:[a-f\d-]{36}$/, "event:UUID"))
                : v,
            ),
          );
    const check = (k, v) => {
      seen.add(k);
      v = normalize(v);
      if (i === 0) expected.set(k, v);
      else assert.deepEqual(v, expected.get(k), k);
    };
    await withServer(bin, dir, async (db, http, client) => {
      const env = await (await http("/.well-known/t3/environment")).json();
      for (const key of [
        "threadPinning",
        "threadPinReorder",
        "threadActiveReorder",
        "threadSnooze",
        "threadAutoSettleOptOut",
      ]) {
        check(key, env.capabilities[key]);
        assert.equal(env.capabilities[key], true);
      }
      const tid = "organize",
        make = (type, id, fields = {}, threadId = tid) => ({
          type: "thread." + type,
          threadId,
          commandId: id,
          ...fields,
        });
      const row = (id) =>
        db
          .prepare(
            "SELECT payload_json,updated_at FROM orchestration_v2_projection_threads WHERE thread_id=?",
          )
          .get(id);
      const state = (id) => JSON.parse(row(id).payload_json);
      const set = (id, patch) =>
        db
          .prepare(
            "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id=?",
          )
          .run(JSON.stringify({ ...state(id), ...patch }), id);
      for (const id of [tid, "archived", "old", "snooze", "broken", "limit", "parallel"])
        thread(db, id);
      db.prepare(
        "UPDATE orchestration_v2_projection_threads SET archived_at=? WHERE thread_id='archived'",
      ).run(at);
      set("archived", { archivedAt: at });
      const socket = await connect(client),
        viewer = await connect(client);
      const send = async (c, label = c.commandId) => {
        await delay(4);
        const r = await socket.call("orchestration.dispatchCommand", c);
        const ev = db
          .prepare(
            "select event_type,occurred_at,metadata_json,payload_json,sequence from orchestration_events where command_id=?",
          )
          .get(c.commandId);
        if (ev) {
          if (!times.has(ev.occurred_at)) times.set(ev.occurred_at, "time-" + c.commandId);
          assert(Number.isFinite(Date.parse(ev.occurred_at)));
          check(label + " event", [
            ev.event_type,
            ev.sequence,
            JSON.parse(ev.metadata_json),
            JSON.parse(ev.payload_json),
          ]);
        }
        check(label + " response", r);
        check(
          label + " receipt",
          db
            .prepare(
              "select aggregate_kind,aggregate_id,status,result_sequence,command_type,error from orchestration_command_receipts where command_id=?",
            )
            .get(c.commandId),
        );
        if (row(c.threadId))
          check(label + " projection", [state(c.threadId), row(c.threadId).updated_at]);
        return r;
      };
      const tag = (id, tag, tagged = true, threadId = tid) =>
        make("tag.set", id, { tag, tagged }, threadId);
      const snooze = (id, threadId = "snooze", snoozedUntil = future) =>
        make("snooze", id, { snoozedUntil }, threadId);
      try {
        const shell = viewer.stream("orchestration.subscribeShell", {
          requestCompletionMarker: true,
        });
        const detail = viewer.stream("orchestration.subscribeThread", {
          threadId: tid,
          acceptBoundedSnapshot: true,
          requestCompletionMarker: true,
        });
        await until(
          () =>
            shell.list.some((x) => x.kind === "synchronized") &&
            detail.list.some((x) => x.kind === "synchronized"),
          "initial",
        );
        const first = await send(tag("tag", "  Urgent  "));
        assert.deepEqual(state(tid).tags, ["Urgent"]);
        await until(
          () =>
            shell.list.some((x) => x.kind === "thread.updated") &&
            detail.list.some((x) => x.kind === "event"),
          "first tag",
        );
        check(
          "first sidebar delta",
          shell.list.find((x) => x.kind === "thread.updated"),
        );
        check(
          "first detail delta",
          detail.list.find((x) => x.kind === "event"),
        );
        const group = { id: "release_1", name: "Release" };
        await send(make("group.set", "join", { group, expectedGroup: null }));
        assert.deepEqual(state(tid).group, group);
        await send(make("group.set", "same", { group }));
        await send(make("group.set", "stale", { group: null, expectedGroup: null }));
        assert.deepEqual(state(tid).group, group);
        await send(make("group.set", "leave", { group: null, expectedGroup: group }));
        assert.equal(state(tid).group, null);
        for (const [j, [value, on]] of [
          ["urgent", true],
          ["Urgent", true],
          ["urgent", false],
          ["Urgent", false],
          ["missing", false],
          ["🧪".repeat(32), true],
        ].entries())
          await send(tag("tag-" + j, value, on));
        for (const [j, v] of ["  ", "bad\nline", "x\u007fy", "🧪".repeat(33), null, 123].entries())
          await send(tag("invalid-tag" + j, v));
        await send(tag("invalid-bool", "ok", 1));
        await send(tag("archived-tag", "Archived", true, "archived"));
        set("old", { tags: ["old\nentry", "A", "A"] });
        await send(tag("old-tag", "A", false, "old"));
        assert.deepEqual(state("old").tags, ["old\nentry"]);
        set("old", { tags: [123] });
        await send(tag("broken-old-tag", "Recovered", true, "old"));
        assert.deepEqual(state("old").tags, ["Recovered"]);

        await send(make("pin.reorder", "no-pin", { orderKey: "a" }));
        await send(make("active.reorder", "active", { orderKey: "   middle   " }));
        assert.equal(state(tid).updatedAt, at);
        set(tid, {
          settledAt: at,
          settledOverride: "settled",
          snoozedAt: at,
          snoozedUntil: "2099-01-01T00:00:00.000Z",
        });
        await send(make("active.reorder", "settled-reorder", { orderKey: "a" }));
        await send(make("pin", "pin", { orderKey: "first" }));
        assert.equal(state(tid).settledOverride, "active");
        assert.equal(state(tid).snoozedUntil, null);
        await send(make("pin", "pin-again", { orderKey: "ignored" }));
        await send(make("pin.reorder", "reorder", { orderKey: "  Z  " }));
        await send(make("pin.reorder", "same-reorder", { orderKey: "Z" }));
        await send(make("active.reorder", "pinned-active", { orderKey: "x" }));
        await send(make("unpin", "unpin"));
        await send(make("unpin", "unpin-again"));
        await send(make("pin", "pin-null", { orderKey: null }));
        await send(make("pin", "pin-blank", { orderKey: "   " }));
        await send(make("pin.reorder", "blank-order", { orderKey: "   " }));
        await send(make("auto-settle.set", "disable", { enabled: false }));
        await send(make("auto-settle.set", "disable-again", { enabled: false }));
        await send(make("auto-settle.set", "enable", { enabled: true }));
        await send(make("unpin", "tag"), "replay across commands");
        await send(make("unpin", "tag", {}, "old"), "replay on other thread");
        for (const [j, anchor] of [undefined, null, "2027-02-01", "nonsense"].entries()) {
          set(tid, { settledOverride: "settled", settledAt: at });
          const fields = {
            reason: "user",
            ...(anchor !== undefined && { restoreUnsettledAt: anchor }),
          };
          await send(make("unsettle", "unsettle" + j, fields));
          await send(make("unsettle", "unsettle-repeat" + j, fields));
        }
        for (const [j, [op, params]] of [
          ["pin", {}],
          ["unpin", {}],
          ["active.reorder", { orderKey: "x" }],
          ["pin.reorder", { orderKey: "x" }],
          ["auto-settle.set", { enabled: true }],
          ["snooze", { snoozedUntil: "invalid" }],
          ["unsnooze", { reason: "user" }],
          ["unsettle", { reason: "user" }],
        ].entries())
          await send(make(op, "archived" + j, params, "archived"));
        const resume = viewer.stream("orchestration.subscribeThread", {
          threadId: tid,
          afterSequence: first.value.sequence,
          requestCompletionMarker: true,
        });
        await until(
          () => resume.list.some((x) => x.kind === "synchronized"),
          "replay sidebar edits",
        );
        check("detail replay", resume.list);
        resume.stop();

        await send(snooze("bad-time", "snooze", "2000-01-01"));
        await send(snooze("malformed-time", "snooze", "outside"));
        set("snooze", {
          limitRecovery: {
            runId: "failed",
            resetAt: at,
            autoResume: true,
            snooze: true,
          },
        });
        await send(snooze("later"));
        assert.equal(state("snooze").limitRecovery.snooze, false);
        await send(snooze("later-again"));
        await send(make("unsnooze", "wake", { reason: "user" }, "snooze"));
        await send(make("unsnooze", "wake-again", { reason: "user" }, "snooze"));
        const runtime = {
          id: "rr",
          nodeId: "n",
          providerTurnId: null,
          nativeRequestRef: null,
          kind: "auth_refresh",
          status: "pending",
          responseCapability: { type: "message" },
          createdAt: at,
          resolvedAt: null,
        };
        db.prepare(
          "INSERT INTO orchestration_v2_projection_runtime_requests(runtime_request_id,thread_id,node_id,kind,status,created_at,payload_json) VALUES('rr','snooze','n',?,?,?,?)",
        ).run(runtime.kind, runtime.status, at, JSON.stringify(runtime));
        assert.equal((await send(snooze("approval-pending")))._tag, "Failure");
        db.prepare(
          "UPDATE orchestration_v2_projection_runtime_requests SET kind='user_input',payload_json=json_set(payload_json,'$.kind','user_input') WHERE runtime_request_id='rr'",
        ).run();
        assert.equal((await send(snooze("input-pending")))._tag, "Success");
        runRow(db, "snooze", "queued", 1, "queued", null, null);
        assert.equal((await send(snooze("ordinary-queue")))._tag, "Failure");
        const message = {
          id: "msgqueued",
          threadId: "snooze",
          runId: "queued",
          nodeId: null,
          role: "user",
          createdBy: "agent",
          creationSource: "server",
          text: "notification",
          attachments: [],
          streaming: false,
          createdAt: at,
          updatedAt: at,
          delegatedCompletion: { parentRunId: "p", generation: 1, taskIds: [] },
        };
        db.prepare(
          "INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,run_id,role,streaming,created_at,updated_at,payload_json) VALUES('msgqueued','snooze','queued','user',0,?,?,?)",
        ).run(at, at, JSON.stringify(message));
        assert.equal((await send(snooze("automatic-queue")))._tag, "Success");
        runRow(db, "limit", "failed", 1, "failed", at, at);
        runRow(db, "limit", "wait", 2, "queued", null, null);
        item(
          db,
          "limit",
          "error",
          1,
          "error",
          {
            status: "failed",
            failure: {
              class: "usage_limit",
              message: "quota",
              code: null,
              retryable: true,
            },
          },
          "failed",
        );
        db.exec(
          "update orchestration_v2_projection_turn_items set status='failed' where turn_item_id='error'",
        );
        await send(snooze("limit-held", "limit"));
        assert.equal(state("limit").snoozedUntil, "2099-07-03T02:00:00.000Z");
        runRow(db, "limit", "other", 3, "queued", null, null);
        db.exec(
          "update orchestration_v2_projection_runs set provider_instance_id='other',payload_json=json_set(payload_json,'$.providerInstanceId','other') where run_id='other'",
        );
        await send(snooze("other-provider", "limit"));
        const meta = (id, fields, subject = "limit") =>
          make("metadata.update", id, fields, subject);
        const resetAt = "2099-07-03T02:00:00.000Z";
        db.prepare(
          "UPDATE orchestration_v2_projection_turn_items SET payload_json=json_set(payload_json,'$.failure.resetAt',?) WHERE turn_item_id='error'",
        ).run(resetAt);
        const recovery = { runId: "failed", resetAt, snooze: true };
        await send(meta("metadata-no-options", { limitRecovery: { runId: "failed", resetAt } }));
        await send(
          meta("metadata-stale-limit", { limitRecovery: { ...recovery, runId: "stale" } }),
        );
        await send(
          meta("metadata-past", {
            limitRecovery: { ...recovery, resetAt: "2000-01-01T00:00:00Z" },
          }),
        );
        await send(meta("metadata-snooze", { limitRecovery: recovery }));
        assert.equal(state("limit").limitRecovery.requestId, "metadata-snooze");
        await send(
          meta("metadata-resume", {
            limitRecovery: { runId: "failed", resetAt, autoResume: true },
          }),
        );
        assert.equal(state("limit").limitRecovery.snooze, true);
        await send(meta("metadata-clear", { limitRecovery: null }));
        assert.equal(state("limit").snoozedUntil, null);
        await send(meta("metadata-nonempty", { expectedEmpty: true }));
        const pull = {
          projectId: "p",
          repository: "ORG/Repo",
          number: 7,
          url: "https://github.com/ORG/Repo/pull/7",
        };
        const linked = meta(
          "metadata-link",
          { linkedPullRequest: pull, branch: "feature", expectedBranch: null },
          tid,
        );
        const metadataStream = viewer.stream("orchestration.subscribeThread", {
          threadId: tid,
          requestCompletionMarker: true,
        });
        await until(
          () => metadataStream.list.some((v) => v.kind === "synchronized"),
          "metadata subscription",
        );
        const linkedReply = await send(linked);
        const liveEvent = () =>
          metadataStream.list.find(
            (v) => v.kind === "event" && v.sequence === linkedReply.value.sequence,
          );
        await until(liveEvent, "thread metadata update");
        check("live metadata event", liveEvent());
        metadataStream.stop();
        await send(meta("metadata-stale-branch", { expectedBranch: "old", branch: "lost" }, tid));
        await send(
          meta("metadata-stale-tree", { expectedWorktreePath: "/old", branch: "lost" }, tid),
        );
        db.exec(
          "CREATE TRIGGER reject_title BEFORE INSERT ON orchestration_v2_effect_outbox WHEN NEW.effect_type='provider-session.apply-thread-title' BEGIN SELECT RAISE(ABORT,'title rejected'); END",
        );
        try {
          const beforeRename = state(tid);
          assert.equal(
            (await send(meta("metadata-title-rollback", { title: "Rolling back" }, tid)))._tag,
            "Failure",
          );
          assert.deepEqual(state(tid), beforeRename);
        } finally {
          db.exec("DROP TRIGGER reject_title");
        }
        const renamed = meta(
          "metadata-rename",
          { title: "  Name  ", expectedBranch: "feature", linkedPullRequest: null },
          tid,
        );
        await send(renamed);
        assert.equal(state(tid).pullRequests.length, 0);
        await send(linked, "metadata replay");
        assert.equal(state(tid).title, "Name");
        await send(
          meta("metadata-archived", { expectedEmpty: true, branch: "archive" }, "archived"),
        );
        const contenders = ["one", "two"].map((branch, i) =>
          (i ? socket : viewer).call(
            "orchestration.dispatchCommand",
            meta("race-" + branch, { expectedBranch: "feature", branch }, tid),
          ),
        );
        const race = await Promise.all(contenders);
        assert.deepEqual(race.map((r) => r._tag).sort(), ["Failure", "Success"]);
        const winner = race[0]._tag === "Success" ? "one" : "two";
        assert.equal(state(tid).branch, winner);
        // Restore the deterministic fixture so later comparisons use the same state.
        await send(meta("metadata-reset-branch", { branch: "feature" }, tid));
        await send(meta("metadata-bad-pr", { linkedPullRequest: { ...pull, number: -1 } }, tid));
        runRow(db, "broken", "bad", 1, "queued", null, null);
        db.exec(
          "update orchestration_v2_projection_runs set payload_json=json_remove(payload_json,'$.status') where run_id='bad'",
        );
        await send(snooze("bad-record", "broken"));
        db.exec(
          "UPDATE orchestration_v2_projection_runs SET payload_json=json_set(payload_json,'$.status','queued') WHERE run_id='bad'",
        );
        for (const [j, [tbl, verb]] of [
          ["orchestration_events", "INSERT"],
          ["orchestration_command_receipts", "INSERT"],
          ["orchestration_v2_projection_threads", "UPDATE"],
        ].entries()) {
          const c = tag("retry" + j, "try" + j, true, "old"),
            before = state("old");
          db.exec(
            "CREATE TRIGGER fail_sidebar BEFORE " +
              verb +
              " ON " +
              tbl +
              " BEGIN SELECT RAISE(ABORT,'sidebar failure');END",
          );
          try {
            assert.equal((await send(c, "write fails " + j))._tag, "Failure");
            assert.deepEqual(state("old"), before);
          } finally {
            db.exec("DROP TRIGGER fail_sidebar");
          }
          await send(c, "recovery " + j);
        }
        const workId = "work-thread";
        thread(db, workId);
        set(workId, {
          historyOrigin: undefined,
          guestShare: null,
          lastSnoozeWakeAt: at,
          titleRenamed: true,
        });
        const snapshot = async (id, label) => {
          const f = await firstFrame(client, "orchestration.subscribeShell", {});
          assert.equal(f.kind, "snapshot", JSON.stringify(f).slice(0, 500));
          const t = f.snapshot.threads.find((v) => v.id === id);
          assert(t);
          check(label, t);
          return t;
        };
        await snapshot(workId, "native empty shell");
        await snapshot(tid, "reordered shell");
        await snapshot("snooze", "snoozed shell with a question");
        await snapshot("limit", "usage-limited shell");
        runRow(db, workId, "work", 1, "running", at, null);
        const workItem = (id, ord, type, fields) => {
          item(db, workId, id, ord, type, { status: "running", ...fields }, "work");
          db.prepare(
            "UPDATE orchestration_v2_projection_turn_items SET status='running' WHERE turn_item_id=?",
          ).run(id);
        };
        workItem("wait", 1, "dynamic_tool", {
          toolName: "mcp__t3-code-direct__delegate_task",
          input: { mode: "wait" },
        });
        assert.equal((await snapshot(workId, "delegated wait shell")).blockedOnThreadWait, true);
        workItem("cmd", 2, "command_execution", {
          input: "  make build  ",
          monitor: true,
        });
        assert.equal((await snapshot(workId, "parallel command shell")).blockedOnThreadWait, false);
        const updateRun = (status) =>
          db
            .prepare(
              "UPDATE orchestration_v2_projection_runs SET status=?,completed_at=?,payload_json=json_set(payload_json,'$.status',?,'$.completedAt',?) WHERE run_id='work'",
            )
            .run(status, at, status, at);
        updateRun("completed");
        workItem("persistent", 3, "dynamic_tool", {
          toolName: "decorator",
          input: { persistent: true },
        });
        const addProvider = (id, instance, created, goal, tasks) => {
          const v = {
            id,
            driver: "codex",
            appThreadId: workId,
            providerInstanceId: instance,
            providerSessionId: null,
            ownerNodeId: null,
            nativeThreadRef: null,
            nativeConversationHeadRef: null,
            status: "idle",
            firstRunOrdinal: 1,
            lastRunOrdinal: 1,
            handoffIds: [],
            forkedFrom: null,
            pendingBackgroundTasks: tasks,
            goal,
            createdAt: created,
            updatedAt: at,
          };
          db.prepare(
            "INSERT INTO orchestration_v2_projection_provider_threads(provider_thread_id,thread_id,provider,provider_instance_id,status,first_run_ordinal,last_run_ordinal,updated_at,payload_json,driver) VALUES(?,?,'codex',?,'idle',1,1,?,?,'codex')",
          ).run(id, workId, instance, at, JSON.stringify(v));
        };
        addProvider("worker", "codex", at, { objective: "Finish job", status: "active" }, [
          {
            taskId: "child-first",
            kind: "subagent",
            childThreadId: "child",
            description: " child ",
          },
          {
            taskId: "child-second",
            kind: "subagent",
            childThreadId: "child",
          },
        ]);
        addProvider("historical", "another", "2020-01-01T00:00:00.000Z", null, [
          { taskId: "inactive", kind: "command" },
        ]);
        set(workId, { activeProviderThreadId: "worker" });
        db.prepare(
          "UPDATE orchestration_v2_projection_threads SET active_provider_thread_id='worker' WHERE thread_id=?",
        ).run(workId);
        const done = await snapshot(workId, "completed shell with providers and pending work");
        assert.deepEqual(done.providerInstanceHistory, ["another", "codex"]);
        assert.equal(done.goal.objective, "Finish job");
        assert.deepEqual(done.pendingBackgroundTasks.map((x) => x.taskId).sort(), [
          "child-first",
          "cmd",
          "wait",
        ]);
        updateRun("rolled_back");
        assert.deepEqual((await snapshot(workId, "rolled back work")).pendingBackgroundTasks, []);
        const fork = { type: "run", threadId: workId, runId: "work" };
        thread(db, "child", fork);
        thread(db, "side-chat", fork, true);
        thread(db, "no-members", fork, false, []);
        thread(db, "late-child", fork);
        set("late-child", { createdAt: "2028-01-01T00:00:00.000Z" });
        runRow(db, "child", "held", 1, "queued", null, null);
        item(
          db,
          "child",
          "queued-input",
          1,
          "user_message",
          {
            createdBy: "user",
            creationSource: "web",
            messageId: "queued",
            inputIntent: "queued_turn",
            text: "pending",
            attachments: [],
          },
          "held",
        );
        thread(db, "grandchild", { type: "run", threadId: "child", runId: "held" });
        for (const [id, count] of [
          ["child", 4],
          ["side-chat", 0],
          ["no-members", 1],
          ["late-child", 1],
          ["grandchild", 5],
        ])
          assert.equal((await snapshot(id, "visible fork " + id)).visibleItemCount, count);
        db.prepare(
          "UPDATE orchestration_v2_projection_threads SET deleted_at=?,payload_json=json_set(payload_json,'$.deletedAt',?) WHERE thread_id=?",
        ).run(at, at, workId);
        assert.equal((await snapshot("grandchild", "deleted ancestor")).visibleItemCount, 5);
        const card = (id, type, fields) => {
          item(
            db,
            "snooze",
            id,
            10,
            type,
            { status: "waiting", reason: "setup", ...fields },
            "queued",
            "node",
          );
          db.prepare(
            "UPDATE orchestration_v2_projection_turn_items SET status='waiting' WHERE turn_item_id=?",
          ).run(id);
        };
        card("secret", "secret_request", { label: "account", secretStatus: "pending" });
        card("link", "link_request", { linkStatus: "pending" });
        const cardId = async (label) => (await snapshot("snooze", label)).pendingRuntimeRequest?.id;
        assert.equal(await cardId("link while queued"), "link");
        db.exec(
          "UPDATE orchestration_v2_projection_runs SET status='waiting',payload_json=json_set(payload_json,'$.status','waiting') WHERE run_id='queued'",
        );
        assert.equal(await cardId("secret wins tie"), "secret");
        db.exec(
          "UPDATE orchestration_v2_projection_runtime_requests SET kind='auth_refresh',payload_json=json_set(payload_json,'$.kind','auth_refresh') WHERE runtime_request_id='rr'",
        );
        assert.equal(await cardId("approval wins over cards"), "rr");
        db.exec(
          "DELETE FROM orchestration_v2_projection_runtime_requests WHERE runtime_request_id='rr'",
        );
        db.exec(
          "UPDATE orchestration_v2_projection_runs SET status='completed',payload_json=json_set(payload_json,'$.status','completed') WHERE run_id='queued'",
        );
        assert.equal(await cardId("link after completion"), "link");
        db.exec(
          "UPDATE orchestration_v2_projection_messages SET updated_at='2028-01-01T00:00:00.000Z',payload_json=json_set(payload_json,'$.text','/compact','$.createdBy','agent','$.creationSource','server','$.updatedAt','2028-01-01T00:00:00.000Z') WHERE message_id='msgqueued'",
        );
        assert.equal(
          (await snapshot("snooze", "silent compaction after link")).latestUserMessageAt,
          null,
        );
        db.exec(
          "UPDATE orchestration_v2_projection_messages SET payload_json=json_set(payload_json,'$.text','replied','$.createdBy','user') WHERE message_id='msgqueued'",
        );
        assert.equal(await cardId("user replied after link"), undefined);
        const parallel = Array.from({ length: 18 }, (_, j) =>
          tag("race" + (j % 9), "T" + (j % 9), true, "parallel"),
        );
        const replies = await Promise.all(
          parallel.map((c, j) =>
            (j % 2 ? viewer : socket).call("orchestration.dispatchCommand", c),
          ),
        );
        assert(replies.every((r) => r._tag === "Success"));
        assert.equal(
          db.prepare("SELECT count(*) n FROM orchestration_events WHERE stream_id='parallel'").get()
            .n,
          9,
        );
        check("concurrent tags", state("parallel").tags.toSorted());
        db.exec("UPDATE auth_sessions SET scopes='[\"orchestration:read\"]'");
        check(
          "permission",
          await firstFrame(client, "orchestration.dispatchCommand", tag("forbidden", "no")),
        );
        assert.equal(
          db
            .prepare(
              "SELECT count(*) n FROM orchestration_command_receipts WHERE command_id='forbidden'",
            )
            .get().n,
          0,
        );
      } finally {
        socket.close();
        viewer.close();
      }
    });
    await withServer(bin, dir, async (db, _, c) => {
      check(
        "restart tags",
        JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='old'",
            )
            .get().payload_json,
        ),
      );
      for (const commandId of ["metadata-link", "metadata-stale-branch"])
        check(
          "restart " + commandId,
          await firstFrame(c, "orchestration.dispatchCommand", {
            type: "thread.metadata.update",
            threadId: "organize",
            commandId,
            branch: "should-not-apply",
          }),
        );
      assert.equal(
        JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='organize'",
            )
            .get().payload_json,
        ).branch,
        "feature",
      );
      for (const id of ["later", "bad-time"])
        check(
          "restart " + id,
          await firstFrame(c, "orchestration.dispatchCommand", {
            commandId: id,
            type: "thread.snooze",
            threadId: "snooze",
            snoozedUntil: "2030-01-01",
          }),
        );
    });
    if (i === 1) assert.deepEqual(seen, new Set(expected.keys()));
  }
  console.log(
    expected.size + " matching sidebar command, event, projection, stream and restart observations",
  );
} finally {
  await rm(base, { recursive: true, force: true });
}
