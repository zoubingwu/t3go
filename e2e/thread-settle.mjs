// Run the release and Go against isolated copies of the same projection.
import capabilities from "./fixtures/codex-capabilities-0113.json" with { type: "json" };
import assert from "node:assert/strict";
import { mkdtemp, mkdir, rm } from "node:fs/promises";
import { existsSync, readFileSync } from "node:fs";
import { setTimeout as delay } from "node:timers/promises";
import os from "node:os";
import path from "node:path";
import { withServer, connect, firstFrame, until } from "./server-fixture.mjs";
import { thread, runRow, item, at } from "./thread-fixture.mjs";

const binaries = process.argv.slice(2, 4);
assert.equal(binaries.length, 2);
const root = await mkdtemp(path.join(os.tmpdir(), "t3go-settlement-"));
const expected = new Map();
const historical = "2025-12-25T07:00:00.000Z";
try {
  for (const [index, binary] of binaries.entries()) {
    const dir = path.join(root, String(index));
    await mkdir(dir);
    const normalize = (v) =>
      JSON.parse(
        JSON.stringify(v, (_, x) => {
          if (
            typeof x === "string" &&
            /^\d{4}-\d\d-\d\dT/.test(x) &&
            Math.abs(Date.parse(x) - Date.now()) < 3600000
          )
            return "clock";
          if (typeof x === "string" && x.startsWith("event:thread:"))
            return x.replace(/:[a-f0-9-]{36}$/, ":UUID");
          return x;
        }),
      );
    const seen = new Set();
    const check = (name, v) => {
      assert(!seen.has(name), name);
      seen.add(name);
      if (index) assert.deepEqual(normalize(v), expected.get(name), name);
      else expected.set(name, normalize(v));
    };
    await withServer(binary, dir, async (db, http, client) => {
      const a = await connect(client),
        b = await connect(client);
      const state = (id) =>
        JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?",
            )
            .get(id).payload_json,
        );
      const patch = (id, fields) =>
        db
          .prepare(
            "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id=?",
          )
          .run(JSON.stringify({ ...state(id), ...fields }), id);
      const eventRows = (id) =>
        db
          .prepare(
            "SELECT sequence,stream_version,actor_kind,event_type,payload_json,metadata_json FROM orchestration_events WHERE command_id=? ORDER BY sequence",
          )
          .all(id)
          .map(({ payload_json, metadata_json, ...row }) => ({
            ...row,
            payload: JSON.parse(payload_json),
            meta: JSON.parse(metadata_json),
          }));
      const send = async (label, tid, id, input = {}, socket = a) => {
        const r = await socket.call("orchestration.dispatchCommand", {
          type: "thread.settle",
          threadId: tid,
          commandId: id,
          ...input,
        });
        check(label + " response", r);
        check(label + " events", eventRows(id));
        check(
          label + " receipt",
          db
            .prepare(
              "SELECT aggregate_id,status,result_sequence,error,command_type FROM orchestration_command_receipts WHERE command_id=?",
            )
            .get(id) ?? null,
        );
        check(label + " thread", state(tid));
        return r;
      };
      try {
        check(
          "settlement capability",
          (await (await http("/.well-known/t3/environment")).json())
            .capabilities.threadSettlement,
        );
        for (const t of [
          "main",
          "other",
          "archived",
          "queue",
          "work",
          "approval",
          "bad",
          "batch",
        ])
          thread(db, t);
        patch("main", {
          pinnedAt: at,
          pinOrderKey: "a",
          activeOrderKey: "b",
          unsettledAt: at,
          snoozedAt: at,
          snoozedUntil: at,
          limitRecovery: {
            runId: "old",
            resetAt: at,
            autoResume: true,
            snooze: true,
          },
        });
        const detail = b.stream("orchestration.subscribeThread", {
          threadId: "main",
          requestCompletionMarker: true,
        });
        await until(
          () => detail.list.some((v) => v.kind === "synchronized"),
          "detail ready",
        );
        assert.equal(
          (
            await send("pin and snooze", "main", "first", {
              settledAt: "2025-12-25T08:00:00+01:00",
            })
          )._tag,
          "Success",
        );
        assert.equal(state("main").settledAt, historical);
        await until(
          () => detail.list.some((v) => v.kind === "event"),
          "settled event",
        );
        check(
          "live settled event",
          detail.list.filter((v) => v.kind === "event"),
        );
        detail.stop();
        await send("same command", "main", "first", { settledAt: at });
        await send("new command already settled", "main", "again", {
          settledAt: at,
        });
        assert.equal(state("main").settledAt, historical);
        await send("conflicting thread", "other", "first");
        await send("bad timestamp", "main", "bad-date", { settledAt: "hello" });
        for (const [i, value] of [7, false, {}, []].entries())
          await send("date wire type " + i, "main", "bad-wire-" + i, {
            settledAt: value,
          });
        await send("optional null", "other", "nullable", {
          settledAt: null,
          expectedLatestRunId: null,
        });
        patch("archived", { archivedAt: at });
        await send("archived", "archived", "arch");
        runRow(db, "queue", "pending", 2, "queued", null, null);
        await send("outdated run", "queue", "wrong", {
          expectedLatestRunId: "earlier",
        });
        await send("user queue", "queue", "blocked-queue", {
          expectedLatestRunId: "pending",
        });
        runRow(db, "queue", "active", 1, "waiting", at, null);
        await send("active before queue", "queue", "active-queue");
        const req = {
          id: "ask",
          nodeId: "n",
          providerTurnId: null,
          nativeRequestRef: null,
          kind: "auth_refresh",
          status: "pending",
          responseCapability: { type: "message" },
          createdAt: at,
          resolvedAt: null,
        };
        const request = (t, r) =>
          db
            .prepare(
              "INSERT INTO orchestration_v2_projection_runtime_requests(runtime_request_id,thread_id,node_id,kind,status,created_at,payload_json) VALUES(?,?,?,?,?,?,?)",
            )
            .run(r.id, t, r.nodeId, r.kind, r.status, at, JSON.stringify(r));
        request("queue", req);
        await send("approval before active", "queue", "approval-queue");
        runRow(db, "work", "done", 1, "completed", at, at);
        item(
          db,
          "work",
          "agent-tool",
          1,
          "dynamic_tool",
          { status: "running", toolName: "work", input: {} },
          "done",
        );
        db.exec(
          "UPDATE orchestration_v2_projection_turn_items SET status='running' WHERE turn_item_id='agent-tool'",
        );
        await send("background tool", "work", "blocked-task");
        db.exec(
          "UPDATE orchestration_v2_projection_turn_items SET payload_json=json_set(payload_json,'$.input.persistent',json('true')) WHERE turn_item_id='agent-tool'",
        );
        await send("persistent tool", "work", "can-settle");
        runRow(db, "bad", "bad-run", 1, "completed", at, at);
        db.exec(
          "UPDATE orchestration_v2_projection_runs SET payload_json='{}' WHERE run_id='bad-run'",
        );
        await send("corrupt run", "bad", "corrupt");
        db.exec(
          "DELETE FROM orchestration_v2_projection_runs WHERE run_id='bad-run'",
        );
        for (const [id, status] of [
          ["old", "completed"],
          ["auto", "queued"],
        ])
          runRow(db, "batch", id, id === "auto" ? 2 : 1, status, null, null);
        for (const [id, run, kind] of [
          ["n", "old", "user_input_request"],
          ["queued-root", "auto", "root_turn"],
        ]) {
          const n = {
            id,
            threadId: "batch",
            runId: run,
            parentNodeId: null,
            rootNodeId: id,
            kind,
            status: "pending",
            countsForRun: true,
            providerThreadId: null,
            providerTurnId: null,
            nativeItemRef: null,
            runtimeRequestId: null,
            checkpointScopeId: null,
            startedAt: null,
            completedAt: null,
          };
          db.prepare(
            "INSERT INTO orchestration_v2_projection_nodes(node_id,thread_id,run_id,root_node_id,kind,status,payload_json) VALUES(?,'batch',?,?,?,'pending',?)",
          ).run(id, run, id, kind, JSON.stringify(n));
        }
        const attempt = {
          id: "attempt",
          runId: "auto",
          attemptOrdinal: 1,
          rootNodeId: "queued-root",
          providerInstanceId: "codex",
          providerThreadId: "provider",
          providerTurnId: null,
          reason: "initial",
          status: "pending",
          startedAt: null,
          completedAt: null,
        };
        db.prepare(
          "INSERT INTO orchestration_v2_projection_run_attempts(attempt_id,thread_id,run_id,attempt_ordinal,root_node_id,provider,provider_instance_id,provider_thread_id,status,payload_json) VALUES('attempt','batch','auto',1,'queued-root','codex','codex','provider','pending',?)",
        ).run(JSON.stringify(attempt));
        db.exec(
          "UPDATE orchestration_v2_projection_runs SET payload_json=json_set(payload_json,'$.rootNodeId','queued-root','$.activeAttemptId','attempt') WHERE run_id='auto'",
        );
        const sub = {
          id: "delegate",
          threadId: "batch",
          runId: "old",
          parentNodeId: "old-root",
          origin: "app_owned",
          createdBy: "agent",
          driver: "codex",
          providerInstanceId: "codex",
          providerThreadId: null,
          childThreadId: "child",
          nativeTaskRef: null,
          prompt: "work",
          title: null,
          model: null,
          status: "completed",
          result: "done",
          startedAt: at,
          completedAt: at,
          updatedAt: at,
        };
        db.prepare(
          "INSERT INTO orchestration_v2_projection_subagents(subagent_id,thread_id,run_id,parent_node_id,provider,driver,provider_instance_id,child_thread_id,origin,status,started_at,completed_at,updated_at,payload_json) VALUES('delegate','batch','old','old-root','codex','codex','codex','child','app_owned','completed',?,?,?,?)",
        ).run(at, at, at, JSON.stringify(sub));
        const msg = {
          id: "msgauto",
          delegatedCompletion: {
            parentRunId: "old",
            generation: 1,
            taskIds: ["delegate"],
          },
          threadId: "batch",
          runId: "auto",
          nodeId: null,
          role: "user",
          createdBy: "agent",
          creationSource: "server",
          text: "next",
          attachments: [],
          streaming: false,
          createdAt: at,
          updatedAt: at,
        };
        db.prepare(
          "INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,run_id,role,streaming,created_at,updated_at,payload_json) VALUES('msgauto','batch','auto','user',0,?,?,?)",
        ).run(at, at, JSON.stringify(msg));
        request("batch", { ...req, id: "question", kind: "user_input" });
        item(
          db,
          "batch",
          "link",
          1,
          "link_request",
          { status: "waiting", reason: "setup", linkStatus: "pending" },
          "old",
          "n",
        );
        db.exec(
          "UPDATE orchestration_v2_projection_turn_items SET status='waiting' WHERE turn_item_id='link'",
        );
        db.exec(
          "CREATE TRIGGER reject_link BEFORE UPDATE ON orchestration_v2_projection_turn_items WHEN old.turn_item_id='link' BEGIN SELECT RAISE(ABORT,'injected settlement failure'); END",
        );
        await send("rollback", "batch", "multi");
        db.exec("DROP TRIGGER reject_link");
        assert.equal(
          db
            .prepare(
              "SELECT status FROM orchestration_v2_projection_runtime_requests WHERE runtime_request_id='question'",
            )
            .get().status,
          "pending",
        );
        const live = b.stream("orchestration.subscribeThread", {
          threadId: "batch",
          requestCompletionMarker: true,
        });
        await until(
          () => live.list.some((v) => v.kind === "synchronized"),
          "multi subscribe",
        );
        assert.equal(
          (
            await send("retry multi", "batch", "multi", {
              expectedLatestRunId: "auto",
            })
          )._tag,
          "Success",
        );
        assert.deepEqual(
          eventRows("multi").map((e) => e.event_type),
          [
            "runtime-request.updated",
            "node.updated",
            "run.updated",
            "subagent.updated",
            "run.updated",
            "run-attempt.updated",
            "node.updated",
            "thread.settled",
            "turn-item.updated",
          ],
        );
        await until(
          () =>
            live.list.some(
              (v) => v.kind === "event" && v.event.type === "turn-item.updated",
            ),
          "multi live",
        );
        check(
          "multi live events",
          live.list.filter((v) => v.kind === "event"),
        );
        live.stop();
        const resume = b.stream("orchestration.subscribeThread", {
          threadId: "batch",
          afterSequence: 0,
          requestCompletionMarker: true,
        });
        await until(
          () => resume.list.some((v) => v.kind === "synchronized"),
          "multi resume",
        );
        check("multi replay", resume.list);
        resume.stop();
        for (const [table, col, id] of [
          ["runs", "run_id", "auto"],
          ["nodes", "node_id", "n"],
          ["nodes", "node_id", "queued-root"],
          ["subagents", "subagent_id", "delegate"],
          ["run_attempts", "attempt_id", "attempt"],
          ["runs", "run_id", "old"],
          ["turn_items", "turn_item_id", "link"],
          ["runtime_requests", "runtime_request_id", "question"],
        ]) {
          const v = db
            .prepare(
              "SELECT status,payload_json FROM orchestration_v2_projection_" +
                table +
                " WHERE " +
                col +
                "=?",
            )
            .get(id);
          check(table + " " + id + " persisted", [
            v.status,
            JSON.parse(v.payload_json),
          ]);
        }
        thread(db, "session");
        for (const [id, status] of [
          ["shared", "ready"],
          ["stopped", "stopped"],
          ["err", "error"],
        ]) {
          const payload = {
            id,
            driver: "codex",
            providerInstanceId: "codex",
            status,
            cwd: "/example",
            model: null,
            capabilities,
            createdAt: at,
            updatedAt: at,
            lastError: null,
          };
          db.prepare(
            "INSERT INTO orchestration_v2_projection_provider_sessions(provider_session_id,thread_id,provider,provider_instance_id,driver,status,updated_at,payload_json) VALUES(?,'session','codex','codex','codex',?,?,?)",
          ).run(id, status, at, JSON.stringify(payload));
          db.prepare(
            "INSERT INTO orchestration_v2_projection_provider_session_bindings(provider_session_id,thread_id) VALUES(?,'session')",
          ).run(id);
        }
        db.exec(
          "INSERT INTO orchestration_v2_projection_provider_session_bindings(provider_session_id,thread_id) VALUES('shared','other')",
        );
        db.exec(
          "CREATE TRIGGER reject_detach BEFORE INSERT ON orchestration_v2_effect_outbox BEGIN SELECT RAISE(ABORT,'detach enqueue failed'); END",
        );
        await send("detach rollback", "session", "detach");
        db.exec("DROP TRIGGER reject_detach");
        assert(
          db
            .prepare(
              "SELECT 1 FROM orchestration_v2_projection_provider_session_bindings WHERE thread_id='session' AND provider_session_id='shared'",
            )
            .get(),
        );
        await send("detach shared live session", "session", "detach");
        check(
          "remaining bindings",
          db
            .prepare(
              "SELECT * FROM orchestration_v2_projection_provider_session_bindings ORDER BY provider_session_id,thread_id",
            )
            .all(),
        );
        const effect = () =>
          db
            .prepare(
              "SELECT effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,lease_owner,last_error FROM orchestration_v2_effect_outbox WHERE command_id='detach'",
            )
            .get();
        await until(() => effect()?.status === "succeeded", "session release");
        check("settlement outbox", effect());
        const race = Array.from({ length: 14 }, (_, i) =>
          (i % 2 ? a : b).call("orchestration.dispatchCommand", {
            type: "thread.settle",
            threadId: "other",
            commandId: "parallel",
          }),
        );
        check("parallel receipts", await Promise.all(race));
        assert.equal(
          eventRows("parallel").filter((e) => e.event_type === "thread.settled")
            .length,
          1,
        );
        const auto = (label, tid, fields = {}, id = "auto-" + label) =>
          send(label, tid, id, {
            type: "thread.auto-settle",
            snapshotAt: at,
            ...fields,
          });
        for (const id of [
          "fresh",
          "stale",
          "deleted",
          "closed",
          "grace",
          "forced",
          "auto-corrupt",
          "auto-repair",
        ])
          thread(db, id);
        await auto("equal snapshot", "fresh", { settledAt: historical });
        await auto(
          "repeat accepted automatic command",
          "fresh",
          {},
          "auto-equal snapshot",
        );
        await auto("explicit override", "fresh");
        await auto("stale snapshot", "stale", { snapshotAt: historical });
        await auto("previously stale", "stale", {}, "auto-stale snapshot");
        patch("deleted", { deletedAt: at });
        await auto("deleted automatic", "deleted");
        await auto("stale before deleted", "deleted", {
          snapshotAt: historical,
        });
        patch("closed", { archivedAt: at });
        await auto("archived automatic", "closed");
        patch("forced", { pinnedAt: at, autoSettleDisabledAt: at });
        await auto("fresh pinned automatic command", "forced");
        await auto("invalid auto time", "stale", { snapshotAt: "bad" });
        await auto("missing auto time", "stale", { snapshotAt: undefined });
        runRow(
          db,
          "grace",
          "just-ended",
          1,
          "completed",
          at,
          new Date().toISOString(),
        );
        runRow(db, "grace", "not-started", 2, "cancelled", null, null);
        runRow(db, "grace", "up-next", 3, "queued", null, null);
        await auto("recent queue", "grace");
        const endRun = (ms) => {
          const end = new Date(Date.now() + ms).toISOString();
          db.prepare(
            "UPDATE orchestration_v2_projection_runs SET completed_at=?,payload_json=json_set(payload_json,'$.completedAt',?) WHERE run_id='just-ended'",
          ).run(end, end);
        };
        endRun(30_000);
        await auto("future queue clock skew", "grace");
        endRun(-180_000);
        await auto("past grace user queue", "grace");
        runRow(db, "auto-corrupt", "malformed-auto", 1, "completed", at, at);
        db.exec(
          "UPDATE orchestration_v2_projection_runs SET payload_json='{}' WHERE run_id='malformed-auto'",
        );
        await auto("bad auto runs", "auto-corrupt");
        db.exec(
          "DELETE FROM orchestration_v2_projection_runs WHERE run_id='malformed-auto'",
        );
        db.exec(
          "CREATE TRIGGER reject_automatic_projection BEFORE UPDATE ON orchestration_v2_projection_threads WHEN NEW.thread_id='auto-repair' BEGIN SELECT RAISE(ABORT,'automatic projection failed'); END",
        );
        assert.equal(
          (
            await auto(
              "automatic rollback",
              "auto-repair",
              {},
              "automatic-retry",
            )
          )._tag,
          "Failure",
        );
        assert.equal(eventRows("automatic-retry").length, 0);
        db.exec("DROP TRIGGER reject_automatic_projection");
        assert.equal(
          (
            await auto(
              "automatic retry after repair",
              "auto-repair",
              {},
              "automatic-retry",
            )
          )._tag,
          "Success",
        );
        const contenders = await Promise.all(
          [a, b].map((socket) =>
            socket.call("orchestration.dispatchCommand", {
              type: "thread.auto-settle",
              threadId: "stale",
              commandId: "auto-parallel",
              snapshotAt: at,
            }),
          ),
        );
        check("parallel automatic replies", contenders);
        assert.equal(eventRows("auto-parallel").length, 1);
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          JSON.stringify(["orchestration:read"]),
        );
        check(
          "permission revoked",
          await firstFrame(client, "orchestration.dispatchCommand", {
            type: "thread.settle",
            threadId: "main",
            commandId: "denied",
          }),
        );
        assert.equal(
          db
            .prepare(
              "select count(*) n from orchestration_command_receipts where command_id='denied'",
            )
            .get().n,
          0,
        );
        check(
          "automatic permission revoked",
          await firstFrame(client, "orchestration.dispatchCommand", {
            type: "thread.auto-settle",
            threadId: "stale",
            commandId: "denied-auto",
            snapshotAt: at,
          }),
        );
        // Restart the same database after a worker has claimed a durable detach.
        db.exec(
          "UPDATE orchestration_v2_effect_outbox SET status='running',completed_at=NULL,lease_owner='prior-process' WHERE command_id='detach'",
        );
      } finally {
        a.close();
        b.close();
      }
    });
    await withServer(binary, dir, async (db, http, c) => {
      check(
        "restart reply",
        await firstFrame(c, "orchestration.dispatchCommand", {
          type: "thread.settle",
          threadId: "batch",
          commandId: "multi",
        }),
      );
      check(
        "automatic replay after restart",
        await firstFrame(c, "orchestration.dispatchCommand", {
          type: "thread.auto-settle",
          threadId: "fresh",
          commandId: "auto-equal snapshot",
          snapshotAt: historical,
        }),
      );
      const recovered = await until(
        () =>
          db
            .prepare(
              "SELECT status,attempt_count,lease_owner,last_error FROM orchestration_v2_effect_outbox WHERE command_id='detach' AND status='succeeded'",
            )
            .get(),
        "restart detach",
      );
      check("restart effect", recovered);
      check(
        "restart event count",
        db
          .prepare(
            "SELECT count(*) n FROM orchestration_events WHERE command_id='multi'",
          )
          .get().n,
      );
    });
    await withServer(
      binary,
      dir,
      async (db, http, c) => {
        const rpc = await connect(c);
        try {
          const checkout = path.join(dir, "checkout");
          await mkdir(checkout);
          const script = {
            id: "cleanup",
            name: "Settle",
            icon: "play",
            runOnSettle: true,
            runOnWorktreeCreate: false,
            command:
              'printf \'%s\\n\' "$T3CODE_PROJECT_ROOT" "$T3CODE_WORKTREE_PATH" >> settled.log',
          };
          const project = await rpc.call("projects.mutate", {
            type: "project.create",
            projectId: "p",
            commandId: "p-create",
            title: "Example",
            workspaceRoot: dir,
            scripts: [script],
          });
          assert.equal(project._tag, "Success", JSON.stringify(project));
          const withPath = (id, lineage = null, linkOrigin = null) => {
            thread(db, id);
            const t = JSON.parse(
              db
                .prepare(
                  "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?",
                )
                .get(id).payload_json,
            );
            t.worktreePath = checkout;
            if (lineage) t.lineage = lineage;
            if (linkOrigin) t.linkOrigin = linkOrigin;
            db.prepare(
              "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id=?",
            ).run(JSON.stringify(t), id);
          };
          withPath("hooks");
          const command = (id, target, type = "settle") =>
            rpc.call("orchestration.dispatchCommand", {
              type: "thread." + type,
              commandId: id,
              threadId: target,
              ...(type === "unsettle" && { reason: "user" }),
            });
          const key = (terminalId) => ({ threadId: "hooks", terminalId });
          for (const [id, stop] of [
            ["idle", false],
            ["busy", false],
            ["forced", true],
          ]) {
            const open = await rpc.call("terminal.open", {
              ...key(id),
              cwd: checkout,
              stopOnSettle: stop,
            });
            assert.equal(open._tag, "Success", JSON.stringify(open));
            if (id !== "idle") {
              const output = path.join(checkout, id);
              const write = await rpc.call("terminal.write", {
                ...key(id),
                data: "echo ready > " + id + "; sleep 90\r",
              });
              assert.equal(write._tag, "Success");
              await until(() => existsSync(output), "terminal busy " + id);
            }
          }
          assert.equal((await command("with-hook", "hooks"))._tag, "Success");
          const marker = path.join(checkout, "settled.log");
          const lines = () =>
            existsSync(marker)
              ? readFileSync(marker, "utf8").trimEnd().split("\n")
              : [];
          await until(() => lines().length === 2, "project script");
          assert.deepEqual(lines(), [dir, checkout]);
          check("script environment", ["project root", "worktree"]);
          const metadata = async () =>
            (await firstFrame(c, "subscribeTerminalMetadata", {})).terminals
              .filter((t) => t.threadId === "hooks")
              .map((t) => t.terminalId)
              .sort();
          const end = Date.now() + 12000;
          let terms = await metadata();
          while (Date.now() < end && JSON.stringify(terms) !== '["busy"]') {
            await delay(100);
            terms = await metadata();
          }
          assert.deepEqual(terms, ["busy"]);
          check("terminal cleanup", terms);
          await command("repeat-hook", "hooks");
          withPath("child-hook", {
            rootThreadId: "hooks",
            parentThreadId: "hooks",
            relationshipToParent: "subagent",
          });
          assert.equal(
            (await command("shared-checkout", "child-hook"))._tag,
            "Success",
          );
          withPath("restricted-hook", null, {
            label: "guest",
            sessionId: "link",
          });
          assert.equal(
            (await command("fenced-link", "restricted-hook"))._tag,
            "Success",
          );
          assert.equal(
            (await command("reactivate", "hooks", "unsettle"))._tag,
            "Success",
          );
          assert.equal((await command("second-hook", "hooks"))._tag, "Success");
          await until(() => lines().length >= 4, "second settlement");
          await delay(3500);
          assert.deepEqual(lines(), [dir, checkout, dir, checkout]);
          check("hook executions", lines().length / 2);
        } finally {
          rpc.close();
        }
      },
      { SHELL: "/bin/sh", T3CODE_TERMINAL_SHELL: "/bin/sh" },
    );
    if (index) assert.deepEqual(seen, new Set(expected.keys()));
  }
  console.log(expected.size + " settlement observations matched");
} finally {
  await rm(root, { force: true, recursive: true });
}
