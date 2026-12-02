// Exercise the thread credential delivered to Codex and its queue while the turn is live.
import { thread } from "./thread-fixture.mjs";
import { set } from "./queue-fixture.mjs";
import { checkWorktreeRecovery, checkWorktreeSetup } from "./mcp-worktree-recovery.mjs";
import { checkRestart } from "./mcp-thread-restart.mjs";
import { checkChildFollowup } from "./mcp-child-followup.mjs";
import { checkChildReads } from "./mcp-child-read-fixture.mjs";
import assert from "node:assert/strict";
import { mkdtemp, mkdir, writeFile, readFile, rm, realpath, rmdir } from "node:fs/promises";
import { readFileSync, existsSync } from "node:fs";
import { join, delimiter, resolve } from "node:path";
import { tmpdir } from "node:os";
import { withServer, connect, until } from "./server-fixture.mjs";
const [official, native] = process.argv.slice(2, 4).map((v) => resolve(v));
const root = await realpath(await mkdtemp(join(tmpdir(), "t3go-thread-queue-")));
async function run(binary, index, parked, childReads = false) {
  const base = join(root, String(index)),
    bin = join(base, "bin"),
    log = join(base, "frames"),
    gate = join(base, "gate"),
    open = join(base, "open");
  await mkdir(bin, { recursive: true });
  await writeFile(
    join(bin, "codex"),
    "#!" +
      process.execPath +
      "\n" +
      (await readFile(new URL("./fixtures/codex-attachments.mjs", import.meta.url), "utf8")),
    { mode: 0o755 },
  );
  const records = {};
  const frames = () =>
    existsSync(log) ? readFileSync(log, "utf8").trim().split("\n").map(JSON.parse) : [];
  await withServer(
    binary,
    base,
    async (db, _get, auth) => {
      const c = await connect(auth);
      const ok = async (tag, p) => {
        const r = await c.call(tag, p);
        assert.equal(r._tag, "Success", JSON.stringify(r));
        return r.value;
      };
      try {
        await ok("projects.mutate", {
          type: "project.create",
          projectId: "p",
          commandId: "p",
          title: "Queue",
          workspaceRoot: base,
        });
        await ok("orchestration.launchThread", {
          threadId: "agent",
          commandId: "first",
          projectId: "p",
          title: "Queue",
          modelSelection: { instanceId: "codex", model: "fixture" },
          runtimeMode: "auto",
          interactionMode: "default",
          workspaceStrategy: { type: "root" },
          initialMessage: { messageId: "first", text: "first prompt", attachments: [] },
        });
        if (parked)
          await until(
            () => frames().some(([m]) => m === "thread/start"),
            "provider opening thread",
          );
        else
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE status='running'",
                )
                .get(),
            "running turn",
          );
        const config = frames().find(([m]) => m === "thread/start")[1].config[
          "mcp_servers.t3-code"
        ];
        const call = async (label, args, name = "t3_queue") => {
          const version = "2026-07-28",
            ns = "io.modelcontextprotocol/",
            method = name === null ? "tools/list" : "tools/call";
          const resp = await fetch(config.url, {
            method: "POST",
            headers: {
              ...config.http_headers,
              accept: "application/json, text/event-stream",
              "content-type": "application/json",
              "mcp-method": method,
              ...(name !== null && { "mcp-name": name }),
              "mcp-protocol-version": version,
            },
            body: JSON.stringify({
              jsonrpc: "2.0",
              id: 1,
              method,
              params: {
                ...(name !== null && { name, arguments: args }),
                _meta: { [ns + "protocolVersion"]: version, [ns + "clientCapabilities"]: {} },
              },
            }),
          });
          assert.equal(resp.status, 200);
          const { result, error } = await resp.json();
          if (name === null || name === "t3_environment_links") return result ?? error;
          if (name === "t3_thread_send") return result;
          if (name === "t3_thread_read") {
            if (args.threadId !== "agent") return result;
            const page = result.structuredContent;
            assert.deepEqual(JSON.parse(result.content[0].text), page);
            assert.equal(page.thread.threadId, "agent");
            assert.equal(page.thread.activeRunId, page.recentRuns[0].runId);
            assert.match(page.thread.link, /^\[Queue\]\(t3-thread:\/\/v2\/[^/]+\/agent\)$/);
            return result;
          }
          if (name === "t3_thread_search") {
            const page = result.structuredContent;
            assert.equal(page.currentThreadId, "agent");
            if (args.projectId) assert.deepEqual(page.matches, []);
            else {
              assert.equal(page.matches[0].projectId, "p");
              assert.match(page.matches[0].link, /^\[Queue\]\(t3-thread:\/\/v2\/[^/]+\/agent\)$/);
            }
            return result;
          }
          if (name === "t3_thread_list") {
            const page = result.structuredContent;
            assert.deepEqual(JSON.parse(result.content[0].text), page);
            assert.equal(page.projectId, "p");
            assert.equal(page.currentThreadId, "agent");
            assert.equal(page.total, 1);
            assert.equal(page.threads[0].threadId, "agent");
            assert.match(page.threads[0].link, /^\[Queue\]\(t3-thread:\/\/v2\/[^/]+\/agent\)$/);
            return result;
          }
          if (result.structuredContent?.sequence !== undefined) {
            const seq = result.structuredContent.sequence;
            assert.equal(JSON.parse(result.content[0].text).sequence, seq);
            const command = db
              .prepare("SELECT command_id FROM orchestration_events WHERE sequence=?")
              .get(seq).command_id;
            records[label] = db
              .prepare(
                "SELECT event_type FROM orchestration_events WHERE command_id=? ORDER BY sequence",
              )
              .all(command)
              .map((e) => e.event_type);
          } else records[label] = result.content;
          return result;
        };
        if (childReads === "peers") {
          const name = "t3_environment_links";
          const listing = async () => (await call("list", {}, null)).tools.find((t) => t.name === name);
          assert.equal(await listing(), undefined);
          records.hidden = await call("hidden", {}, name);
          await ok("server.updateSettings", { patch: { linkedEnvironmentsEnabled: true } });
          records.catalogue = await listing();
          assert.equal(records.catalogue.name, name);
          const write = db.prepare(`INSERT INTO peer_environment_links(environment_id,secret_name,label,urls_json,access,linked_at,expires_at,last_error,fenced)
            VALUES('remote','fixture','My peer','[]','read-only','2024-01-01T00:00:00.000Z','2099-01-01T00:00:00.000Z','previous failure',1)`);
          write.run();
          const linked = await call("listed", {}, name);
          assert.equal(linked.isError, false, linked.content[0].text);
          assert.match(linked.structuredContent.environmentId, /^[0-9a-f-]{36}$/);
          records.listed = linked.content[0].text.replace(linked.structuredContent.environmentId, "<self>");
          const [peer] = linked.structuredContent.links;
          assert.equal(peer.environmentId, "remote");
          assert.equal(peer.status, "unreachable");
          assert.equal(peer.urls, undefined);
          records.invalid = (await call("invalid", { x: 1 }, name)).content;
          set(db, "threads", "thread_id", "agent", { linkOrigin: { sessionId: "peer", label: "Other machine", access: "auto" } });
          records.fenced = (await call("fenced", {}, name)).content;
          assert.equal(JSON.parse(records.fenced[0].text).code, "capability_denied");
          return;
        }
        if (childReads === "setup") return Object.assign(records, await checkWorktreeSetup(db, call, base, ok, frames));
        if (childReads === "worktrees") return Object.assign(records, await checkWorktreeRecovery(db, call, base, ok));
        if (childReads === "followup") return Object.assign(records, await checkChildFollowup(db, call, () => writeFile(gate, "go")));
        if (typeof childReads === "string" && childReads.startsWith("restart")) {
          return Object.assign(records, await checkRestart({
            db, call, dispatch: ok, frames, gate, nextGate: open,
            refused: childReads === "restart-refused", delayed: childReads === "restart-delayed",
          }));
        }
        if (childReads === "send") {
          const send = async (key, args) => {
            const r = await call(
              key,
              { threadId: "agent", clientRequestId: key, ...args },
              "t3_thread_send",
            );
            assert.equal(r.isError, false, r.content[0].text);
            assert.deepEqual(JSON.parse(r.content[0].text), r.structuredContent);
            const sent = r.structuredContent;
            const m = JSON.parse(
              db
                .prepare(
                  "SELECT payload_json FROM orchestration_v2_projection_messages WHERE message_id=?",
                )
                .get(sent.messageId).payload_json,
            );
            assert.equal(m.createdBy, "agent");
            assert.equal(m.creationSource, "mcp");
            assert.equal(m.senderThreadId, "agent");
            assert.equal(m.text, args.message.trim());
            assert.equal(m.runId, sent.runId);
            assert.match(sent.link, /^\[Queue\]\(t3-thread:\/\/v2\/[^/]+\/agent\)$/);
            assert.match(
              sent.messageId,
              new RegExp(
                "^message:mcp:[a-f0-9-]{36}:thread-send:" + encodeURIComponent(key.trim()) + "$",
              ),
            );
            records[key] = { delivery: sent.delivery, status: sent.status };
            return sent;
          };
          const first = await send("send :queue", { mode: "queue", message: "  later  " });
          assert.equal(first.delivery, "queued");
          const again = await send("send :queue", { mode: "queue", message: "later" });
          assert.deepEqual(again, first);
          for (const mode of ["steer", "auto"]) {
            assert.equal(
              (await send("send-" + mode, { mode, message: "send " + mode })).delivery,
              "steered",
            );
          }
          const missing = await call(
            "missing",
            { threadId: "absent", message: "hello" },
            "t3_thread_send",
          );
          assert.equal(JSON.parse(missing.content[0].text).code, "thread_not_found");
          thread(db, "native-child");
          set(db, "threads", "thread_id", "native-child", {
            creationSource: "provider",
            lineage: { rootThreadId: "agent", parentThreadId: "agent", relationshipToParent: "subagent" },
          });
          const refused = await call("native-child", {
            threadId: "native-child", clientRequestId: "native-child", message: "hello",
          }, "t3_thread_send");
          assert.equal(refused.isError, true);
          records.nativeChild = JSON.parse(refused.content[0].text);
          const direct = {
            type: "message.dispatch", threadId: "native-child", commandId: "native-write",
            messageId: "forbidden", text: "hello", attachments: [],
            createdBy: "user", creationSource: "web", dispatchMode: { type: "start_immediately" },
          };
          for (const key of ["first rejection", "repeated rejection"]) {
            const response = await c.call("orchestration.dispatchCommand", direct);
            assert.equal(response._tag, "Failure");
            records[key] = response;
          }
          assert.equal(
            db.prepare("SELECT count(*) n FROM orchestration_v2_projection_runs WHERE thread_id=?").get("native-child").n,
            0,
          );
          const schema = { type: "string" };
          const queued = await send("new-context", {
            message: "return queue value",
            mode: "restart",
            freshContext: true,
            outputSchema: schema,
          });
          assert.equal(queued.delivery, "queued");
          const run = (id) =>
            JSON.parse(
              db
                .prepare("SELECT payload_json FROM orchestration_v2_projection_runs WHERE run_id=?")
                .get(id).payload_json,
            );
          assert.deepEqual(run(queued.runId).outputSchema, schema);
          assert.equal(run(queued.runId).freshContext, true);
          const barrier = await send("auto separate", {
            mode: "auto",
            message: "first queued automatically",
            freshContext: true,
          });
          const following = await send("auto following", {
            mode: "auto",
            message: "second queued automatically",
          });
          assert.equal(barrier.delivery, "queued");
          assert.equal(following.delivery, "queued");
          assert(run(barrier.runId).queuePosition < run(following.runId).queuePosition);
          const scratch = await ok("projects.ensureScratch", {});
          const targetThread = await ok("orchestration.launchThread", {
            threadId: "target", projectId: scratch.projectId, commandId: "launch-target",
            title: "Target", modelSelection: { instanceId: "codex", model: "fixture" },
            runtimeMode: "auto", interactionMode: "default", workspaceStrategy: { type: "root" },
          });
          const folder = targetThread.projection.thread.worktreePath;
          await rmdir(folder);

          const target = await call(
            "start target",
            {
              threadId: "target",
              message: "return immediate value",
              mode: "auto",
              freshContext: true,
              outputSchema: schema,
              clientRequestId: "other",
            },
            "t3_thread_send",
          );
          assert.equal(target.isError, false, target.content[0].text);
          assert.equal(target.structuredContent.delivery, "started");
          records.restoredScratch = existsSync(folder);
          assert.equal(records.restoredScratch, true);
          const started = run(target.structuredContent.runId);
          assert.equal(started.freshContext, true);
          assert.deepEqual(started.outputSchema, schema);
          const promptFor = (label) =>
            frames().filter(
              ([m, p]) => m === "turn/start" && p.input?.some((x) => x.text?.includes(label)),
            );
          await until(() => promptFor("return immediate value").length, "structured turn started");
          await writeFile(gate, "go");
          await until(() => promptFor("return queue value").length, "structured queue delivered");
          for (const label of ["return immediate value", "return queue value"]) {
            const prompts = promptFor(label);
            assert.equal(prompts.length, 1);
            const p = prompts[0][1].input.find((x) => x.text?.includes(label)).text;
            assert(p.startsWith('[T3 Code: the agent in T3 thread "agent" sent this message, not the user.]\n\n' + label));
            assert(p.includes("t3_submit_output"));
            assert(p.includes(JSON.stringify(schema)));
            records[label] = p;
          }
          return;
        }
        if (childReads) {
          records.childRead = await checkChildReads(db, call, ok, () => writeFile(gate, "go"));
          return;
        }
        await call("live thread", { threadId: "agent" }, "t3_thread_read");
        await call("caller project", {}, "t3_thread_list");
        await call("search own project", { query: "Queue" }, "t3_thread_search");
        await call("override project", { query: "Queue", projectId: "missing" }, "t3_thread_search");
        for (const id of ["two", "three", "four"]) {
          await ok("orchestration.dispatchCommand", {
            type: "message.dispatch",
            threadId: "agent",
            commandId: id,
            messageId: id,
            text: id,
            attachments: [],
            createdBy: "user",
            creationSource: "web",
            dispatchMode: { type: "queue_after_active" },
            explicitQueue: true,
          });
        }
        const runId = (message) =>
          db
            .prepare(
              "SELECT run_id FROM orchestration_v2_projection_runs WHERE json_extract(payload_json,'$.userMessageId')=?",
            )
            .get(message).run_id;
        const three = runId("three"),
          two = runId("two");
        const listed = await call("implicit list", { action: "list" });
        assert.deepEqual(
          listed.structuredContent.items.map((x) => x.text),
          ["two", "three", "four"],
        );
        await call("implicit edit", { action: "edit", queuedRunId: two, text: "steer input" });
        await call("implicit reorder", { action: "reorder", queuedRunId: three, beforeRunId: two });
        await call("implicit cancel", { action: "cancel", queuedRunId: three });
        await call("absent steer", {
          action: "promote_to_steer",
          queuedRunId: "missing",
          targetRunId: "missing",
        });
        await call("missing target", {
          action: "promote_to_steer",
          queuedRunId: two,
          targetRunId: "missing",
        });
        if (parked) {
          const target = runId("first");
          const limited = await call("limited park", {
            action: "promote_to_steer",
            queuedRunId: two,
            targetRunId: target,
          });
          assert(limited.isError, JSON.stringify(limited));
          const cmd = {
            type: "queued-message.promote-to-steer",
            threadId: "agent",
            commandId: "park",
            queuedRunId: two,
            targetRunId: target,
          };
          const send = () => ok("orchestration.dispatchCommand", cmd);
          const parkedTarget = () =>
            JSON.parse(
              db
                .prepare("SELECT payload_json FROM orchestration_v2_projection_runs WHERE run_id=?")
                .get(two).payload_json,
            ).steerWhenReadyRunId;
          const receipt = await send();
          assert.deepEqual(await send(), receipt);
          assert.equal(parkedTarget(), target);
          await call("edit parked", { action: "edit", queuedRunId: two, text: "steer input" });
          assert.equal(parkedTarget(), undefined);
          cmd.commandId = "park-again";
          await send();
          assert.equal(parkedTarget(), target);
          await writeFile(open, "go");
        } else {
          const patchMode = db.prepare(
            "UPDATE orchestration_v2_projection_run_attempts SET payload_json=json_set(payload_json,'$.startedModes.runtimeMode',?) WHERE run_id=?",
          );
          patchMode.run("full-access", runId("first"));
          const denied = await call("steer stronger attempt", {
            action: "promote_to_steer",
            queuedRunId: two,
            targetRunId: runId("first"),
          });
          assert(denied.isError, JSON.stringify(denied));
          patchMode.run("auto", runId("first"));
          const result = await call("live steer", {
            action: "promote_to_steer",
            queuedRunId: two,
            targetRunId: runId("first"),
          });
          assert.equal(result.isError, false, JSON.stringify(result));
        }
        await until(() => frames().some(([m]) => m === "turn/steer"), "delivered steer");
        const steer = frames().find(([m]) => m === "turn/steer")[1];
        const original = frames().find(([m]) => m === "turn/start")[1];
        assert.equal(steer.threadId, original.threadId);
        const provider = db
          .prepare(
            "SELECT payload_json FROM orchestration_v2_projection_provider_turns WHERE status='running'",
          )
          .get();
        assert.equal(
          steer.expectedTurnId,
          JSON.parse(provider.payload_json).nativeTurnRef.nativeId,
        );
        records.delivery = steer.input;
        assert(steer.input.some((p) => p.text === "steer input"));
        await until(
          () =>
            db
              .prepare(
                "SELECT 1 FROM orchestration_v2_effect_outbox WHERE effect_type='provider-turn.steer' AND status='succeeded'",
              )
              .get(),
          "persisted delivery",
        );
        records.item = JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE json_extract(payload_json,'$.messageId')='two'",
            )
            .get().payload_json,
        ).inputIntent;
        assert.equal(records.item, "promoted_queued_to_steer");
        for (const delivery of ["targeted", "auto", "steer"]) {
          const msg = {
            type: "message.dispatch",
            commandId: "direct-" + delivery,
            messageId: "direct-" + delivery,
            threadId: "agent",
            text: "direct " + delivery + " input",
            attachments: [],
            createdBy: "user",
            creationSource: "web",
            dispatchMode:
              delivery === "targeted"
                ? { type: "steer_active", targetRunId: runId("first") }
                : { type: "start_immediately" },
            ...(delivery === "targeted" ? {} : { deliveryIntent: delivery }),
          };
          const accepted = await ok("orchestration.dispatchCommand", msg);
          assert.deepEqual(await ok("orchestration.dispatchCommand", msg), accepted);
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_effect_outbox WHERE command_id=? AND effect_type='provider-turn.steer' AND status='succeeded'",
                )
                .get(msg.commandId),
            delivery + " steering effect",
          );
          const delivered = frames().filter(
            ([m, p]) => m === "turn/steer" && p.input.some((v) => v.text === msg.text),
          );
          assert.equal(delivered.length, 1);
          assert.equal(delivered[0][1].expectedTurnId, steer.expectedTurnId);
          const directItem = JSON.parse(
            db
              .prepare(
                "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE json_extract(payload_json,'$.messageId')=?",
              )
              .get(msg.messageId).payload_json,
          );
          assert.equal(directItem.runId, runId("first"));
          assert.equal(directItem.inputIntent, "steer");
          const events = db
            .prepare(
              "SELECT event_type FROM orchestration_events WHERE command_id=? ORDER BY sequence",
            )
            .all(msg.commandId);
          records["direct " + delivery] = [directItem.ordinal, events.map((e) => e.event_type)];
        }
        records.remaining = (
          await call("after steer", { action: "list" })
        ).structuredContent.items.map((x) => x.text);
        assert.deepEqual(records.remaining, ["four"]);
        await call("cancel last", { action: "cancel", queuedRunId: runId("four") });
        const send = (id, dispatchMode) =>
          ok("orchestration.dispatchCommand", {
            type: "message.dispatch",
            threadId: "agent",
            commandId: id,
            messageId: id,
            text: id,
            attachments: [],
            createdBy: "user",
            creationSource: "web",
            dispatchMode,
          });
        const targeted = { type: "steer_active", targetRunId: runId("first") };
        const effect = (id) =>
          db
            .prepare(
              "SELECT effect_id,status,attempt_count,last_error FROM orchestration_v2_effect_outbox WHERE command_id=? AND effect_type='provider-turn.steer'",
            )
            .get(id);
        await send("retry-steer", targeted);
        await until(
          () => effect("retry-steer")?.status === "succeeded",
          "retry after provider error",
        );
        records.retry = effect("retry-steer").attempt_count;
        assert.equal(records.retry, 2);
        await send("refused-steer", targeted);
        await until(() => effect("refused-steer").status === "failed", "persistent provider error");
        const refused = effect("refused-steer");
        records.refused = [
          refused.attempt_count,
          frames().filter(
            ([m, p]) => m === "turn/steer" && p.input.some((i) => i.text === "refused-steer"),
          ).length,
        ];
        assert.deepEqual(records.refused, [5, 5]);
        for (const description of [
          "OrchestrationEffectExecutionError:",
          "ProviderTurnControlError:",
          "ProviderAdapterSteerRunError: Failed to steer active run " +
            JSON.parse(provider.payload_json).id,
          "CodexAppServerRequestError: fixture temporary steering failure",
          "[cause]: Error: fixture temporary steering failure",
        ]) {
          assert(refused.last_error.includes(description), refused.last_error);
        }
        assert(
          !db
            .prepare("SELECT 1 FROM orchestration_command_receipts WHERE command_id=?")
            .get("command:steer-follow-up:" + refused.effect_id),
        );
        db.exec(`CREATE TRIGGER delay_steer AFTER INSERT ON orchestration_v2_effect_outbox WHEN NEW.command_id='late-steer' AND NEW.effect_type='provider-turn.steer' BEGIN
          UPDATE orchestration_v2_effect_outbox SET available_at='2099-01-01T00:00:00.000Z' WHERE effect_id=NEW.effect_id;
        END; CREATE TRIGGER release_steer AFTER UPDATE OF status ON orchestration_v2_projection_runs WHEN NEW.status='completed' AND json_extract(NEW.payload_json,'$.userMessageId')='first' BEGIN
          UPDATE orchestration_v2_effect_outbox SET available_at='2000-01-01T00:00:00.000Z' WHERE command_id='late-steer' AND effect_type='provider-turn.steer' AND status='pending';
        END`);
        // Simulate losing the worker acknowledgment after the follow-up receipt commits.
        db.exec(`CREATE TRIGGER replay_steer AFTER UPDATE OF status ON orchestration_v2_effect_outbox WHEN NEW.command_id='late-steer' AND NEW.effect_type='provider-turn.steer' AND NEW.status='succeeded' AND NEW.attempt_count=1 BEGIN
          UPDATE orchestration_v2_effect_outbox SET status='pending',completed_at=NULL WHERE effect_id=NEW.effect_id;
        END`);
        const sent = await send("late-steer", targeted);
        assert.equal(effect("late-steer").status, "pending");
        await send("queued-later", { type: "queue_after_active" });
        await send("queued-last", { type: "queue_after_active" });
        await writeFile(gate, "go");
        await until(
          () =>
            db
              .prepare("SELECT status FROM orchestration_v2_projection_runs WHERE run_id=?")
              .get(runId("first")).status === "completed",
          "first turn completed",
        );
        const lateId = effect("late-steer").effect_id;
        await until(
          () => effect("late-steer").status === "succeeded",
          "completed target follow-up",
        );
        const receiptId = "command:steer-follow-up:" + lateId;
        const events = () =>
          db
            .prepare(
              "SELECT event_type FROM orchestration_events WHERE command_id=? ORDER BY sequence",
            )
            .all(receiptId)
            .map((e) => e.event_type);
        records.late = events();
        assert(records.late.includes("run.created"));
        assert.deepEqual(await send("late-steer", targeted), sent);
        await until(
          () =>
            db
              .prepare(
                "SELECT count(*) AS n FROM orchestration_v2_projection_runs WHERE json_extract(payload_json,'$.userMessageId') IN ('late-steer','queued-later','queued-last') AND status='completed'",
              )
              .get().n === 3,
          "follow-ups completed",
        );
        records.order = frames()
          .filter(([m]) => m === "turn/start")
          .flatMap(([, p]) => p.input.map((i) => i.text))
          .filter((v) => ["late-steer", "queued-later", "queued-last"].includes(v));
        assert.deepEqual(records.order, ["queued-later", "late-steer", "queued-last"]);
        assert.equal(effect("late-steer").attempt_count, 2);
        assert.equal(
          db
            .prepare(
              "SELECT count(*) AS n FROM orchestration_v2_projection_runs WHERE json_extract(payload_json,'$.userMessageId')='late-steer'",
            )
            .get().n,
          1,
        );
        await until(
          () =>
            !db
              .prepare(
                "SELECT 1 FROM orchestration_v2_effect_outbox WHERE effect_type='checkpoint.capture' AND status IN ('pending','running')",
              )
              .get(),
          "checkpoint settled",
        );
        for (const [label, target] of [
          ["completed", runId("first")],
          ["missing", "missing"],
        ]) {
          const stale = {
            type: "message.dispatch",
            commandId: "stale-" + label,
            messageId: "stale-" + label,
            threadId: "agent",
            text: "late input",
            attachments: [],
            createdBy: "user",
            creationSource: "web",
            dispatchMode: { type: "steer_active", targetRunId: target },
          };
          const outcome = await c.call("orchestration.dispatchCommand", stale);
          if (label === "completed") {
            assert.equal(outcome._tag, "Success", JSON.stringify(outcome));
            await until(
              () =>
                db
                  .prepare(
                    "SELECT 1 FROM orchestration_v2_projection_runs WHERE json_extract(payload_json,'$.userMessageId')=? AND status='completed'",
                  )
                  .get(stale.messageId),
              "late message completed as a new run",
            );
            assert.notEqual(runId(stale.messageId), target);
            records["stale " + label] = frames().filter(
              ([m, p]) => m === "turn/start" && p.input.some((v) => v.text === stale.text),
            ).length;
            assert.equal(records["stale " + label], 1);
          } else {
            assert.equal(outcome._tag, "Failure", JSON.stringify(outcome));
            records["stale " + label] = outcome.cause;
            assert(
              !db
                .prepare("SELECT 1 FROM orchestration_v2_projection_messages WHERE message_id=?")
                .get(stale.messageId),
            );
          }
        }
        const denied = await call("idle write", { action: "cancel", queuedRunId: "absent" });
        assert.equal(JSON.parse(denied.content[0].text).code, "parent_not_active");
        await call("idle read", { action: "list" });
      } finally {
        await writeFile(open, "go");
        await writeFile(gate, "go");
        c.close();
      }
    },
    {
      PATH: bin + delimiter + process.env.PATH,
      T3GO_FIXTURE_LOG: log,
      T3GO_FIXTURE_GATE: gate,
      ...(childReads === "followup" && { T3GO_FIXTURE_NEXT_GATE: open, T3GO_FIXTURE_NEXT_TEXT: "first prompt", T3GO_FIXTURE_REPORT: "review again queue" }),
      ...(parked ? { T3GO_FIXTURE_THREAD_GATE: open } : {}),
      ...(typeof childReads === "string" && childReads.startsWith("restart") && {
        T3GO_FIXTURE_NEXT_GATE: open, T3GO_FIXTURE_NEXT_TEXT: "replacement",
      }),
      ...(childReads === "restart-refused" && { T3GO_FIXTURE_STOP_ERROR: "fixture refused interrupt" }),
      T3GO_FIXTURE_PARAMS: "1",
      T3GO_FIXTURE_STEER_RETRY: "1",
    },
  );
  return records;
}
try {
  const sendA = await run(official, "official-send", false, "send");
  const sendB = await run(native, "native-send", false, "send");
  assert.deepEqual(sendB, sendA);
  const childA = await run(official, "official-child", false, true);
  const childB = await run(native, "native-child", false, true);
  assert.deepEqual(childA, childB);
  let count = Object.keys(childA).length + Object.keys(sendA).length;
  for (const mode of ["worktrees", "setup", "peers", "followup", "restart", "restart-refused", "restart-delayed"]) {
    const a = await run(official, "official-" + mode, false, mode);
    assert.deepEqual(await run(native, "native-" + mode, false, mode), a);
    count += Object.keys(a).length;
  }
  for (const parked of [false, true]) {
    const a = await run(official, "official-" + parked, parked),
      b = await run(native, "native-" + parked, parked);
    assert.deepEqual(b, a);
    count += Object.keys(a).length;
  }
  console.log(count + " thread MCP queue observations matched.");
} finally {
  await rm(root, { recursive: true, force: true });
}
