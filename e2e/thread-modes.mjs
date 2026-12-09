// Compare thread configuration, session ownership and live Codex control on released backends.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  mkdir,
  mkdtemp,
  readFile,
  realpath,
  rm,
  writeFile,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import capabilities from "./fixtures/codex-capabilities-0113.json" with { type: "json" };
import { bindSession } from "./provider-session-fixture.mjs";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { at, thread } from "./thread-fixture.mjs";
import { seedActive, set } from "./queue-fixture.mjs";

const rpc = "orchestration.dispatchCommand";
const model = (instanceId, model = "selected") => ({
  modelSelection: { model, instanceId },
});
const interaction = "thread.interaction-mode.set",
  runtime = "thread.runtime-mode.set",
  selection = "thread.model-selection.set",
  switchTo = "provider.switch",
  detach = "provider-session.detach";

async function persisted(binary, dir) {
  const seen = {};
  await mkdir(path.join(dir, "userdata"), { recursive: true });
  await writeFile(
    path.join(dir, "userdata/settings.json"),
    JSON.stringify({
      providerInstances: {
        disabled: { driver: "codex", enabled: false },
        same: { driver: "codex", enabled: true },
        different: {
          driver: "codex",
          enabled: true,
          config: { homePath: "~/separate" },
        },
      },
    }),
  );
  await withServer(binary, dir, async (db, http, auth) => {
    const c = await connect(auth),
      other = await connect(auth);
    try {
      await c.call("projects.mutate", {
        type: "project.create",
        projectId: "p",
        commandId: "p",
        title: "Modes",
        workspaceRoot: dir,
      });
      for (const id of [
        "modes",
        "workspace",
        "archived",
        "deleted",
        "owner",
        "sibling",
        "fault",
        "same",
        "different",
        "corrupt",
      ])
        thread(db, id);
      set(db, "threads", "thread_id", "archived", { archivedAt: at });
      set(db, "threads", "thread_id", "deleted", { deletedAt: at });
      db.prepare(
        "UPDATE orchestration_v2_projection_threads SET archived_at=? WHERE thread_id='archived'",
      ).run(at);
      db.prepare(
        "UPDATE orchestration_v2_projection_threads SET deleted_at=? WHERE thread_id='deleted'",
      ).run(at);
      for (const [id, status, canSwitch] of [
        ["a", "ready", false],
        ["b", "ready", true],
        ["c", "stopped", false],
        ["d", "error", false],
      ])
        bindSession(db, "owner", id, status, canSwitch);
      db.prepare(
        "INSERT INTO orchestration_v2_projection_provider_session_bindings VALUES('a','sibling')",
      ).run();
      for (const owner of [
        "same",
        "different",
        "deleted",
        "fault",
        "corrupt",
      ]) {
        bindSession(db, owner, owner + "1", "ready", false);
        if (owner === "same" || owner === "different")
          bindSession(db, owner, owner + "2", "ready", false);
      }
      db.exec(
        "UPDATE orchestration_v2_projection_provider_sessions SET payload_json=json_remove(payload_json,'$.id') WHERE thread_id='corrupt'",
      );
      const normalize = (values) =>
        JSON.parse(
          JSON.stringify(values, (_, value) => {
            if (
              typeof value === "string" &&
              value !== at &&
              /^\d{4}-\d\d-\d\dT/.test(value)
            )
              return "clock";
            if (typeof value === "string" && value.startsWith("event:thread:"))
              return value.replace(/:[a-f0-9-]{36}$/, ":UUID");
            return value;
          }),
        );
      const stream = other.stream("orchestration.subscribeThread", {
        threadId: "owner",
        requestCompletionMarker: true,
      });
      await until(
        () => stream.list.some((v) => v.kind === "synchronized"),
        "initial mode snapshot",
      );
      const call = async (id, type, threadId, extra) =>
        (seen[id] = await c.call(rpc, {
          commandId: id,
          threadId,
          type,
          ...extra,
        }));
      await call("interaction", interaction, "modes", {
        interactionMode: "plan",
      });
      await call("runtime", runtime, "modes", {
        runtimeMode: "approval-required",
      });
      await call("select", selection, "modes", model("codex"));
      await call("switch", switchTo, "modes", model("claudeAgent"));
      await call("replay-switch", selection, "modes", model("codex"));
      await call("disabled", selection, "modes", model("disabled"));
      await call("unknown", switchTo, "modes", model("unregistered"));
      for (const [id, op, extra] of [
        ["m", selection, model("codex")],
        ["r", runtime, { runtimeMode: "auto" }],
        ["i", interaction, { interactionMode: "plan" }],
        ["s", switchTo, model("codex")],
      ]) {
        await call("archived-" + id, op, "archived", extra);
        await call("deleted-" + id, op, "deleted", extra);
      }
      for (const status of ["ready", "stopped", "error"])
        bindSession(db, "workspace", "workspace-" + status, status, true);
      const move = (key, fields) => call(key, "thread.metadata.update", "workspace", fields);
      await move("branch-only", { branch: "feature" });
      await move("same-path", { worktreePath: null });
      await move("new-path", { branch: "feature", worktreePath: "/fixture/checkout" });
      seen.workspaceEvents = db.prepare(
        "SELECT command_id, event_type, json_extract(payload_json,'$.reason') AS reason FROM orchestration_events WHERE stream_id='workspace' ORDER BY sequence",
      ).all();
      assert.deepEqual(seen.workspaceEvents.filter((row) => row.reason).map((row) => [row.command_id, row.reason]), [["new-path", "Workspace changed."]]);
      await call("owned", runtime, "owner", { runtimeMode: "full-access" });
      await until(
        () =>
          stream.list.some(
            (v) => v.event?.type === "provider-session.detached",
          ),
        "live runtime change",
      );
      seen.liveEvents = normalize(
        stream.list.filter((v) => v.kind === "event"),
      );
      stream.stop();
      const replay = other.stream("orchestration.subscribeThread", {
        threadId: "owner",
        afterSequence: 0,
        requestCompletionMarker: true,
      });
      await until(
        () => replay.list.some((v) => v.kind === "synchronized"),
        "replayed runtime change",
      );
      seen.replayedEvents = normalize(replay.list);
      replay.stop();
      await call("deleted-detach", detach, "deleted", {
        providerSessionId: "deleted1",
        reason: "manual",
      });
      await call("foreign", detach, "modes", { providerSessionId: "a" });
      await call("sibling", detach, "sibling", { providerSessionId: "a" });
      await call("stopped", detach, "owner", { providerSessionId: "c" });
      for (const target of ["same", "different"])
        await call("select-" + target, switchTo, target, model(target));
      for (const status of [
        "queued",
        "starting",
        "running",
        "waiting",
        "preparing",
      ]) {
        const id = "with-" + status;
        seedActive(db, id, status);
        await call("busy-" + status, switchTo, id, model("claudeAgent"));
      }
      for (const [op, extra] of [
        [runtime, { runtimeMode: "auto" }],
        [selection, model("codex")],
        [detach, { providerSessionId: "corrupt1" }],
      ])
        await call("corrupt-" + op, op, "corrupt", extra);
      db.exec(
        "UPDATE orchestration_v2_projection_provider_sessions SET payload_json=json_set(payload_json,'$.id',provider_session_id) WHERE thread_id='corrupt'",
      );
      db.exec(
        "UPDATE orchestration_v2_projection_runs SET payload_json=json_remove(payload_json,'$.id') WHERE thread_id='with-running'",
      );
      await call(
        "corrupt-running-model",
        selection,
        "with-running",
        model("codex"),
      );
      await call(
        "corrupt-running-switch",
        switchTo,
        "with-running",
        model("claudeAgent"),
      );
      db.exec(
        "UPDATE orchestration_v2_projection_runs SET payload_json=json_set(payload_json,'$.id',run_id) WHERE thread_id='with-running'",
      );
      const command = {
        commandId: "concurrent",
        threadId: "archived",
        type: interaction,
        interactionMode: "default",
      };
      seen.concurrent = await Promise.all([
        c.call(rpc, command),
        other.call(rpc, command),
      ]);
      assert.deepEqual(...seen.concurrent);
      db.exec(
        "CREATE TRIGGER deny_mode BEFORE INSERT ON orchestration_v2_effect_outbox BEGIN SELECT RAISE(ABORT,'injected mode failure'); END",
      );
      await call("rollback", runtime, "fault", { runtimeMode: "full-access" });
      seen.rollbackState = db
        .prepare(
          "SELECT runtime_mode, (SELECT count(*) FROM orchestration_events WHERE command_id='rollback') events, (SELECT count(*) FROM orchestration_command_receipts WHERE command_id='rollback') receipts FROM orchestration_v2_projection_threads WHERE thread_id='fault'",
        )
        .get();
      db.exec("DROP TRIGGER deny_mode");
      seen.retry = await c.call(rpc, {
        commandId: "rollback",
        threadId: "fault",
        type: runtime,
        runtimeMode: "full-access",
      });
      seen.missing = await c.call(rpc, {
        commandId: "missing",
        threadId: "no-thread",
        type: interaction,
        interactionMode: "plan",
      });
      seen.repeatMissing = await c.call(rpc, {
        commandId: "missing",
        threadId: "no-thread",
        type: interaction,
        interactionMode: "plan",
      });
      const scopes = db
        .prepare(
          "SELECT scopes FROM auth_sessions WHERE revoked_at IS NULL LIMIT 1",
        )
        .get().scopes;
      db.prepare("UPDATE auth_sessions SET scopes=?").run(
        JSON.stringify(["orchestration:read"]),
      );
      try {
        seen.denied = await firstFrame(auth, rpc, {
          commandId: "denied",
          threadId: "owner",
          type: runtime,
          runtimeMode: "auto",
        });
        assert.equal(seen.denied._tag, "Failure");
        assert.equal(
          db
            .prepare(
              "SELECT count(*) n FROM orchestration_command_receipts WHERE command_id='denied'",
            )
            .get().n,
          0,
        );
      } finally {
        db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
      }
      seen.invalid = await c.call(rpc, {
        type: runtime,
        threadId: "owner",
        commandId: "invalid",
        runtimeMode: "invalid",
      });
      seen.events = db
        .prepare(
          "SELECT command_id,event_type,metadata_json, json_extract(payload_json,'$.reason') reason, json_extract(payload_json,'$.providerSessionId') session FROM orchestration_events WHERE stream_id!='p' ORDER BY sequence",
        )
        .all()
        .map((r) => ({ ...r, metadata_json: JSON.parse(r.metadata_json) }));
      seen.bindings = db
        .prepare(
          "SELECT * FROM orchestration_v2_projection_provider_session_bindings ORDER BY thread_id,provider_session_id",
        )
        .all();
      assert.equal(seen.owned._tag, "Success");
      assert.equal(seen.rollback._tag, "Failure");
      assert.equal(seen.retry._tag, "Success");
    } finally {
      c.close();
      other.close();
    }
  });
  await withServer(binary, dir, async (db, http, auth) => {
    seen.restart = await firstFrame(auth, rpc, {
      commandId: "switch",
      type: switchTo,
      threadId: "modes",
      ...model("claudeAgent"),
    });
    seen.modes = db
      .prepare(
        "SELECT runtime_mode,interaction_mode,provider_instance_id,json_extract(payload_json,'$.modelSelection.model') model FROM orchestration_v2_projection_threads WHERE thread_id='modes'",
      )
      .get();
  });
  return seen;
}

async function writeCodexFixture(file) {
  await writeFile(
    file,
    "#!" +
      process.execPath +
      "\n" +
      (await readFile(
        new URL("./fixtures/codex-attachments.mjs", import.meta.url),
        "utf8",
      )),
    { mode: 0o755 },
  );
}

async function live(binary, dir, instance = "codex") {
  const bin = path.join(dir, "bin"),
    log = path.join(dir, "requests"),
    gate = path.join(dir, "release");
  await mkdir(bin);
  const executable = path.join(bin, "configured-codex");
  await writeCodexFixture(executable);
  await mkdir(path.join(dir, "userdata"), { recursive: true });
  await writeFile(
    path.join(dir, "userdata/settings.json"),
    JSON.stringify({
      providerInstances: {
        codex: {
          driver: "codex",
          enabled: true,
          config: {
            binaryPath: executable,
            homePath: "~/instance",
            launchArgs: "--profile 'two words' -c empty=\"\"",
          },
          environment: [
            { name: "T3GO_INSTANCE", value: "selected" },
            { name: "CODEX_HOME", value: "~/overridden" },
          ],
        },
        ...(instance === "codex"
          ? {}
          : {
              [instance]: {
                driver: "codex",
                enabled: true,
                config: { binaryPath: executable, homePath: "~/named" },
                environment: [
                  { name: "T3GO_INSTANCE", value: instance },
                  {
                    name: "T3CODE_CODEX_LAUNCH_ARGS",
                    value: "--profile 'named profile'",
                  },
                ],
              },
            }),
      },
    }),
  );
  return await withServer(
    binary,
    dir,
    async (db, http, auth) => {
      const c = await connect(auth),
        seen = {};
      try {
        await c.call("projects.mutate", {
          type: "project.create",
          commandId: "p",
          projectId: "p",
          title: "Live",
          workspaceRoot: dir,
        });
        const launch = (commandId, threadId, messageId, text) =>
          c.call("orchestration.launchThread", {
            commandId,
            threadId,
            projectId: "p",
            title: "Live",
            ...model(threadId === "peer" ? "codex" : instance, "fixture"),
            runtimeMode: "auto",
            interactionMode: "default",
            workspaceStrategy: { type: "root" },
            initialMessage: {
              messageId,
              text,
              attachments: [],
            },
          });
        const launched = await launch("launch", "real", "m1", "first prompt");
        seen.launch = launched.value.sequence;
        const active = () =>
          db
            .prepare(
              "SELECT * FROM orchestration_v2_projection_provider_turns WHERE status='running'",
            )
            .get();
        await until(active, "first native turn");
        const session = JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_provider_sessions",
            )
            .get().payload_json,
        );
        assert.deepEqual(session.capabilities, capabilities);
        assert.equal(session.cwd, dir);
        assert.equal(session.providerInstanceId, instance);
        assert.equal(
          session.id,
          "provider-session:provider-instance:" + instance + ":shared",
        );
        const doCommand = (id, type, extra) =>
          c.call(rpc, { commandId: id, threadId: "real", type, ...extra });
        const rename = (id) =>
          doCommand(id, "thread.metadata.update", { title: "Renamed live" });
        seen.rename = await rename("live-title");
        assert.equal(seen.rename._tag, "Success");
        const titleEffect = db.prepare(
          "SELECT status,payload_json FROM orchestration_v2_effect_outbox WHERE command_id=? AND effect_type='provider-session.apply-thread-title'",
        );
        await until(
          () => titleEffect.get("live-title")?.status === "succeeded",
          "renamed active provider thread",
        );
        assert.deepEqual(
          JSON.parse(titleEffect.get("live-title").payload_json),
          {
            type: "provider-session.apply-thread-title",
            title: "Renamed live",
          },
        );
        assert.deepEqual(await rename("live-title"), seen.rename);
        await rename("same-title");
        assert.equal(titleEffect.get("same-title"), undefined);

        seen.busy = await doCommand("busy", switchTo, model("claudeAgent"));
        seen.model = await doCommand("live-model", selection, {
          modelSelection: {
            instanceId: instance,
            model: "next",
            options: [{ id: "fastMode", value: true }],
          },
        });
        seen.plan = await doCommand("plan", interaction, {
          interactionMode: "plan",
        });
        seen.runtime = await doCommand("runtime", runtime, {
          runtimeMode: "approval-required",
        });
        await until(
          () =>
            db
              .prepare(
                "SELECT status FROM orchestration_v2_effect_outbox WHERE effect_type='provider-session.apply-model-selection'",
              )
              .get()?.status === "succeeded",
          "live control",
        );
        seen.beforeCompletion = db
          .prepare(
            "SELECT event_type, json_extract(payload_json,'$.status') status, json_extract(metadata_json,'$.providerInstanceId') instance FROM orchestration_events WHERE stream_id='real' ORDER BY sequence",
          )
          .all();
        await writeFile(gate, "done");
        await until(
          () =>
            db
              .prepare("SELECT status FROM orchestration_v2_projection_runs")
              .get()?.status === "completed",
          "first completion",
        );

        const send = await doCommand("second", "message.dispatch", {
          messageId: "m2",
          text: "second prompt",
          createdBy: "user",
          creationSource: "web",
          attachments: [],
          dispatchMode: { type: "queue_after_active" },
        });
        assert.equal(send._tag, "Success");
        await until(active, "resumed turn");
        const peer = await launch("peer-launch", "peer", "m3", "peer prompt");
        assert.equal(peer._tag, "Success");
        await until(
          () =>
            db
              .prepare(
                "SELECT count(*) n FROM orchestration_v2_projection_provider_turns WHERE status='running'",
              )
              .get().n === 2,
          "two active threads",
        );
        const activeIds = Object.fromEntries(
          db
            .prepare(
              "SELECT thread_id, json_extract(payload_json,'$.nativeTurnRef.nativeId') id FROM orchestration_v2_projection_provider_turns WHERE status='running'",
            )
            .all()
            .map((r) => [r.thread_id, r.id]),
        );
        const nativeId = JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE thread_id='real'",
            )
            .get().payload_json,
        ).nativeThreadRef.nativeId;
        const detachResult = await doCommand("detach", detach, {
          providerSessionId: session.id,
          reason: "finished",
        });
        assert.equal(detachResult._tag, "Success");
        await until(
          () =>
            db
              .prepare(
                "SELECT status FROM orchestration_v2_effect_outbox WHERE effect_type='provider-session.detach'",
              )
              .get()?.status === "succeeded",
          "detach delivery",
        );
        const frames = readFileSync(log, "utf8")
          .trim()
          .split("\n")
          .map(JSON.parse);
        const renamed = frames.filter(
          ([method, args]) =>
            method === "thread/name/set" && args.name === "Renamed live",
        );
        assert.deepEqual(renamed[0][1], {
          threadId: nativeId,
          name: "Renamed live",
        });
        seen.renamedNative = renamed[0][1].name;
        const launchProcess = frames.find(([m]) => m === "fixture/launch")?.[1];
        assert.deepEqual(launchProcess, {
          args: [
            "app-server",
            "-c",
            "thread_unload_delay_secs=0",
            "--profile",
            ...(instance === "codex"
              ? ["two words", "-c", "empty="]
              : ["named profile"]),
          ],
          home: path.join(dir, instance === "codex" ? "instance" : "named"),
          marker: instance === "codex" ? "selected" : instance,
          originator: "T3 Code",
          client: { name: "T3 Code", title: "T3 Code", version: readFileSync(new URL("../UPSTREAM_VERSION", import.meta.url), "utf8").trim() },
        });
        seen.configuredLaunch = true;
        seen.runOwners = db
          .prepare(
            "SELECT thread_id, ordinal, provider_instance_id FROM orchestration_v2_projection_runs ORDER BY thread_id, ordinal",
          )
          .all();
        const stops = frames
          .filter(([m]) => m === "turn/interrupt")
          .map(([, p]) => p);
        assert.deepEqual(stops, [
          { threadId: nativeId, turnId: activeIds.real },
        ]);
        assert.deepEqual(
          frames
            .filter(([m]) => m === "thread/unsubscribe")
            .map(([, p]) => p.threadId),
          [nativeId],
        );
        seen.peerEvents = db
          .prepare(
            "SELECT event_type FROM orchestration_events WHERE stream_id='peer' AND event_type LIKE 'provider-session.%' ORDER BY sequence",
          )
          .all();
        seen.requests = frames
          .filter(([m]) =>
            [
              "turn/start",
              "turn/interrupt",
              "thread/unsubscribe",
              "thread/settings/update",
            ].includes(m),
          )
          .map(([method, p]) => ({
            method,
            collaboration: p.collaborationMode,
            tier: p.serviceTier,
            input: p.input,
            approval: p.approvalPolicy,
          }));
        seen.sessions = db
          .prepare(
            "SELECT event_type,substr(event_id,1,length(event_id)-36) prefix,json_extract(payload_json,'$.startupPhase') phase FROM orchestration_events WHERE event_type LIKE 'provider-session.%' AND stream_id='real' ORDER BY sequence",
          )
          .all();
        seen.bindings = db
          .prepare(
            "SELECT * FROM orchestration_v2_projection_provider_session_bindings",
          )
          .all();
        assert.deepEqual(
          seen.bindings.map((r) => r.thread_id),
          ["peer"],
        );
        return seen;
      } finally {
        c.close();
      }
    },
    {
      PATH: bin + path.delimiter + process.env.PATH,
      T3GO_FIXTURE_NEXT_GATE: gate + ".next",
      T3GO_FIXTURE_GATE: gate,
      T3GO_FIXTURE_LOG: log,
      T3GO_FIXTURE_PARAMS: "1",
    },
  );
}

async function named(binary, dir) {
  return live(binary, dir, "work-codex");
}

async function restartAcrossInstances(
  binary,
  dir,
  { promote, handoff, inline, uncertain } = {},
) {
  const exe = path.join(dir, "codex");
  const gate = path.join(dir, "release");
  await writeCodexFixture(exe);
  const log = (id) => path.join(dir, id + ".log");
  const instances = Object.fromEntries(
    ["codex", "work"].map((id) => [
      id,
      {
        driver: "codex",
        enabled: true,
        config: { binaryPath: exe, homePath: handoff ? "~/" + id : "~/shared" },
        environment: [{ name: "T3GO_FIXTURE_LOG", value: log(id) }],
      },
    ]),
  );
  await mkdir(path.join(dir, "userdata"));
  await writeFile(
    path.join(dir, "userdata/settings.json"),
    JSON.stringify({ providerInstances: instances }),
  );
  return withServer(
    binary,
    dir,
    async (db, http, auth) => {
      const c = await connect(auth);
      const get = (sql) => db.prepare(sql).get();
      const frames = (id) => {
        try {
          // The provider can still be appending its last JSON line.
          return readFileSync(log(id), "utf8").split("\n").slice(0, -1).map(JSON.parse);
        } catch (err) {
          if (err.code === "ENOENT") return [];
          throw err;
        }
      };
      try {
        await c.call("projects.mutate", {
          type: "project.create",
          commandId: "p",
          projectId: "p",
          title: "Instances",
          workspaceRoot: dir,
        });
        const launch = await c.call("orchestration.launchThread", {
          commandId: "launch",
          projectId: "p",
          threadId: "real",
          title: "Switch",
          ...model("codex", "fixture"),
          runtimeMode: "auto",
          interactionMode: "default",
          workspaceStrategy: { type: "root" },
          initialMessage: {
            messageId: "first",
            text: handoff && promote ? "\u5386\u53f2".repeat(2500) : "first prompt",
            attachments: [],
          },
        });
        assert.equal(launch._tag, "Success");
        await until(
          () =>
            get(
              "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE status='running'",
            ),
          "original native turn",
        );
        let command = {
          type: "message.dispatch",
          commandId: "switch",
          threadId: "real",
          messageId: "second",
          text: "second prompt",
          createdBy: "user",
          creationSource: "web",
          attachments: [],
          ...model("work", "fixture"),
          dispatchMode: { type: "start_immediately" },
          deliveryIntent: "restart",
        };
        if (promote) {
          const queued = {
            ...command,
            commandId: "queue",
            dispatchMode: { type: "queue_after_active" },
            deliveryIntent: undefined,
          };
          assert.equal((await c.call(rpc, queued))._tag, "Success");
          command = {
            type: "queued-message.promote-to-steer",
            commandId: "switch",
            threadId: "real",
            queuedRunId: get(
              "SELECT run_id FROM orchestration_v2_projection_runs WHERE status='queued'",
            ).run_id,
            targetRunId: get(
              "SELECT run_id FROM orchestration_v2_projection_runs WHERE status='running'",
            ).run_id,
          };
        }
        const receipt = await c.call(rpc, command);
        assert.equal(receipt._tag, "Success");
        assert.deepEqual(await c.call(rpc, command), receipt);
        await until(
          () => frames("codex").some(([m]) => m === "turn/interrupt"),
          "previous instance interrupted",
        );
        assert.ok(!frames("work").some(([m]) => m === "turn/start"));
        await writeFile(gate, "done");
        if (uncertain)
          return await retryUncertainHistory(
            db,
            c,
            () => frames("work"),
            command,
          );
        await until(
          () => frames("work").some(([m]) => m === "turn/start"),
          "new instance resumed",
        );
        const original = frames("codex").find(([m]) => m === "turn/start")[1];
        const workFrames = frames("work");
        const newTurn = workFrames.find(([m]) => m === "turn/start")[1];
        if (handoff) {
          assert.notEqual(newTurn.threadId, original.threadId);
          assert.equal(
            workFrames.find(([m]) => m === "thread/inject_items")[1].threadId,
            newTurn.threadId,
          );
        } else {
          assert.equal(
            workFrames.find(([m]) => m === "thread/resume")[1].threadId,
            original.threadId,
          );
        }
        await writeFile(gate + ".next", "done");
        await until(
          () =>
            get(
              "SELECT 1 FROM orchestration_v2_projection_runs r JOIN orchestration_v2_projection_provider_threads p ON p.provider_thread_id=r.provider_thread_id WHERE r.status='completed' AND p.status='idle'",
            ),
          "replacement completed",
        );
        const effect = get(
          "SELECT payload_json, status FROM orchestration_v2_effect_outbox WHERE effect_type='provider-turn.restart'",
        );
        assert.equal(effect.status, "succeeded");
        const { sessionTransition } = JSON.parse(effect.payload_json);
        const binding = get(
          "SELECT provider_session_id FROM orchestration_v2_projection_provider_threads WHERE thread_id='real' AND provider_instance_id='work'",
        ).provider_session_id;
        if (handoff) {
          assert.deepEqual(sessionTransition, { type: "detach" });
          assert.equal(
            binding,
            "provider-session:provider-instance:work:shared",
          );
        } else {
          assert.equal(sessionTransition.type, "replace");
          assert.match(
            sessionTransition.replacementProviderSessionId,
            /^provider-session:provider-instance:work:thread:real:[a-f0-9-]{36}$/,
          );
          assert.equal(binding, sessionTransition.replacementProviderSessionId);
        }
        const trace = (id) =>
          frames(id)
            .map(([m]) => m)
            .filter((m) =>
              [
                "thread/start",
                "thread/resume",
                "thread/unsubscribe",
                "thread/inject_items",
                "turn/interrupt",
                "turn/start",
              ].includes(m),
            );
        // Resume progress is published concurrently with the run becoming active.
        const events = db
          .prepare(
            `SELECT event_type, json_extract(metadata_json,'$.providerInstanceId') instance,
          json_extract(payload_json,'$.status') status, json_extract(payload_json,'$.startupPhase') phase
          FROM orchestration_events WHERE stream_id='real' AND sequence >= (SELECT min(sequence) FROM orchestration_events WHERE command_id='switch')
          AND (command_id='switch' OR command_id IS NULL) ORDER BY sequence`,
          )
          .all();
        const interrupted = events.findIndex(
          (e) =>
            e.event_type === "provider-turn.updated" &&
            e.status === "interrupted",
        );
        const running = events.findIndex(
          (e) =>
            e.event_type === "provider-turn.updated" && e.status === "running",
        );
        const isSession = (e) => e.event_type.startsWith("provider-session.");
        assert.ok(interrupted >= 0 && running > interrupted);
        assert.ok(
          events.every(
            (e, i) => !isSession(e) || (i > interrupted && i < running),
          ),
        );
        return {
          receipt,
          ...(handoff &&
            handoffResults(db, workFrames, newTurn, { inline, promote })),
          originalProcess: trace("codex"),
          replacementProcess: trace("work"),
          events: events.filter((e) => !isSession(e)),
          sessions: events.filter(isSession),
          modelChange: JSON.parse(
            get(
              "SELECT json_extract(payload_json,'$.modelSwitch') value FROM orchestration_v2_projection_turn_items WHERE turn_item_id='turn-item:message:second'",
            ).value,
          ),
          attempts: db
            .prepare(
              "SELECT run_id, attempt_ordinal, provider_instance_id, status FROM orchestration_v2_projection_run_attempts WHERE thread_id='real' ORDER BY run_id, attempt_ordinal",
            )
            .all(),
        };
      } finally {
        c.close();
      }
    },
    {
      PATH: dir + path.delimiter + process.env.PATH,
      T3GO_FIXTURE_LOG: log("base"),
      T3GO_FIXTURE_PARAMS: "1",
      T3GO_FIXTURE_GATE: gate,
      T3GO_FIXTURE_NEXT_GATE: gate + ".next",
      T3GO_FIXTURE_NEXT_TEXT: "second prompt",
      ...(promote && handoff && { T3CODE_CONTEXT_HANDOFF_TOKEN_CAP: "2400" }),
      ...(inline && { T3GO_FIXTURE_NO_INJECT: "1" }),
      ...(uncertain && { T3GO_FIXTURE_UNCERTAIN_INJECT: "1" }),
    },
  );
}

async function promoteAcrossInstances(binary, dir) {
  return restartAcrossInstances(binary, dir, { promote: true });
}

function handoffResults(db, frames, turn, { inline, promote }) {
  const read = (table, where = "") =>
    JSON.parse(
      db
        .prepare(
          "SELECT payload_json FROM orchestration_v2_projection_" +
            table +
            " " +
            where,
        )
        .get().payload_json,
    );
  const record = read("context_handoffs");
  const transfer = read("context_transfers");
  const item = read("turn_items", "WHERE type='handoff'");
  const run = read("runs", "WHERE status='completed'");
  assert.equal(record.id, item.contextHandoffId);
  assert.equal(run.contextHandoffId, record.id);
  assert.equal(record.id, transfer.resolution.contextHandoffId);
  assert.equal(transfer.id, record.transferId);
  assert.equal(record.delivery.status, inline ? "inline" : "injected");
  assert.equal(record.delivery.nativeThreadId, turn.threadId);
  if (promote)
    assert.ok(
      record.history.omittedItemIds.includes("turn-item:message:first"),
    );
  return normalize({
    record,
    transfer,
    item,
    providerInput: turn.input,
    historyFrames: frames.find(([m]) => m === "thread/inject_items")[1].items,
  });
}
function normalize(value) {
  return JSON.parse(
    JSON.stringify(value, (_, v) =>
      typeof v === "string"
        ? v
            .replaceAll(/[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}/g, "UUID")
            .replaceAll(/\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d+Z/g, "TIME")
        : v,
    ),
  );
}

async function retryUncertainHistory(db, c, frames, command) {
  const rows = (sql) => db.prepare(sql).all();
  const payloads = (table, filter = "") =>
    rows(
      "SELECT payload_json FROM orchestration_v2_projection_" +
        table +
        " " +
        filter +
        " ORDER BY rowid",
    ).map((r) => JSON.parse(r.payload_json));
  const events = (after, before) =>
    db
      .prepare(
        `SELECT event_type,metadata_json,json_extract(payload_json,'$.status') status FROM orchestration_events WHERE stream_id='real' AND sequence BETWEEN ? AND ? ORDER BY sequence`,
      )
      .all(after, before)
      .map(({ metadata_json, ...e }) => ({
        ...e,
        meta: JSON.parse(metadata_json),
      }));
  await until(
    () =>
      rows(
        "SELECT 1 FROM orchestration_v2_projection_runs WHERE status='failed'",
      ).length,
    "failed handoff",
  );
  const [error] = payloads("turn_items", "WHERE type='error'");
  const [pending] = payloads("context_handoffs");
  const restartEffect = db.prepare(
    "SELECT status,last_error,attempt_count FROM orchestration_v2_effect_outbox WHERE effect_type='provider-turn.restart'",
  );
  await until(() => restartEffect.get()?.status === "succeeded", "restart effect acknowledged");
  const outbox = restartEffect.get();
  assert.equal(outbox.status, "succeeded");
  assert.equal(pending.delivery.status, "pending");
  assert.equal(frames().filter(([m]) => m === "turn/start").length, 0);
  const since = rows(
    "SELECT max(sequence) seq FROM orchestration_events WHERE event_type='context-handoff.updated'",
  )[0].seq;
  const through = rows("SELECT max(sequence) seq FROM orchestration_events")[0]
    .seq;
  const failureEvents = events(since, through);
  const retry = {
    ...command,
    commandId: "retry",
    messageId: "retry",
    text: "retry",
    deliveryIntent: undefined,
    dispatchMode: { type: "queue_after_active" },
  };
  const receipt = await c.call(rpc, retry);
  assert.equal(receipt._tag, "Success");
  assert.deepEqual(await c.call(rpc, retry), receipt);
  await until(
    () =>
      rows(
        "SELECT 1 FROM orchestration_v2_projection_runs WHERE ordinal=2 AND status='completed'",
      ).length,
    "recovered turn",
  );
  const handoffs = payloads("context_handoffs");
  const transfers = payloads("context_transfers");
  const [item] = payloads("turn_items", "WHERE json_extract(payload_json,'$.title')='Recovered context'");
  const injections = frames()
    .filter(([m]) => m === "thread/inject_items")
    .map(([, v]) => v);
  const turns = frames()
    .filter(([m]) => m === "turn/start")
    .map(([, v]) => v);
  assert.equal(handoffs.length, 2);
  assert.equal(injections.length, 2);
  assert.equal(turns.length, 1);
  assert.notEqual(injections[0].threadId, injections[1].threadId);
  assert.equal(injections[0].threadId, pending.delivery.nativeThreadId);
  assert.ok(
    handoffs.every(
      (h) =>
        h.delivery.nativeThreadId === turns[0].threadId &&
        h.delivery.status === "injected",
    ),
  );
  assert.equal(turns[0].threadId, injections[1].threadId);
  assert.equal(item.contextHandoffId, handoffs[1].id);
  const first =
    rows(
      "SELECT max(sequence) seq FROM orchestration_events WHERE event_type='context-transfer.updated'",
    )[0].seq - 1;
  const last = rows(
    "SELECT max(sequence) seq FROM orchestration_events WHERE event_type='provider-turn.updated' AND json_extract(payload_json,'$.status')='running'",
  )[0].seq;
  return normalize({
    error,
    pending,
    outbox,
    failureEvents,
    handoffs,
    transfers,
    item,
    recoveryEvents: events(first, last),
    injections,
    input: turns[0].input,
  });
}
async function uncertainHistory(binary, dir) {
  return restartAcrossInstances(binary, dir, {
    handoff: true,
    uncertain: true,
  });
}
async function independentHomes(binary, dir) {
  return restartAcrossInstances(binary, dir, { handoff: true });
}
async function limitedHistory(binary, dir) {
  return restartAcrossInstances(binary, dir, { promote: true, handoff: true });
}
async function inlineHistory(binary, dir) {
  return restartAcrossInstances(binary, dir, { handoff: true, inline: true });
}

const binaries = process.argv.slice(2);
assert.equal(binaries.length, 2);
for (const workflow of [
  persisted,
  live,
  named,
  restartAcrossInstances,
  promoteAcrossInstances,
  independentHomes,
  limitedHistory,
  inlineHistory,
  uncertainHistory,
]) {
  const results = [];
  for (const binary of binaries) {
    const dir = await realpath(
      await mkdtemp(path.join(os.tmpdir(), "t3go-modes-")),
    );
    try {
      results.push(await workflow(binary, dir));
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  }
  for (const key of Object.keys(results[0]))
    assert.deepEqual(
      results[1][key],
      results[0][key],
      workflow.name + " " + key,
    );
  console.log(
    workflow.name +
      " matched " +
      Object.keys(results[0]).length +
      " observations",
  );
}
