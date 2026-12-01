// Exercise queue edits against the release through the same WebSocket and attachment store.
import assert from "node:assert/strict";
import { existsSync, readFileSync, readdirSync } from "node:fs";
import { mkdtemp, mkdir, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, withServer, until } from "./server-fixture.mjs";
import { thread, item } from "./thread-fixture.mjs";
import { addRun, message, set } from "./queue-fixture.mjs";

const [reference, ported] = process.argv.slice(2);
const root = await mkdtemp(path.join(os.tmpdir(), "t3-queue-edit-"));
const op = "queued-run.edit",
  tid = "queue";
const guest = { guestMessageId: "guest-1", name: "reader", text: "original guest text" };
const context = { version: 1, records: [] };
const file = (n, prefix = tid) => ({
  type: "file",
  id: prefix + "-00000000-0000-4000-8000-" + String(n).padStart(12, "0") + "-txt",
  name: "note.txt",
  mimeType: "text/plain",
  sizeBytes: 4,
});
const shared = file(1),
  removed = file(2),
  pending = file(3, "pending"),
  answer = file(4);
const attachments = [shared, removed, answer];
const rows = (db, table) =>
  db
    .prepare("SELECT * FROM " + table + " ORDER BY rowid")
    .all()
    .map((row) => {
      const value = { ...row };
      for (const k of ["metadata_json", "payload_json"])
        if (k in row) value[k] = JSON.parse(row[k]);
      return value;
    });
async function exercise(binary, dir) {
  await mkdir(dir);
  const files = path.join(dir, "userdata/attachments");
  const out = {},
    replacements = new Map();
  const norm = (v) =>
    JSON.parse(
      JSON.stringify(v, (_, x) => {
        if (typeof x !== "string") return x;
        for (const [from, to] of replacements) x = x.replaceAll(from, to);
        if (x.startsWith("event:thread:")) return x.replace(/:[0-9a-f-]{36}$/, ":uuid");
        if (/^\d{4}-\d\d-\d\dT/.test(x) && Math.abs(Date.now() - Date.parse(x)) < 300000)
          return "now";
        return x.replaceAll(dir, "DIR");
      }),
    );
  await withServer(binary, dir, async (db, http, auth) => {
    thread(db, tid);
    await mkdir(files, { recursive: true });
    for (const f of [...attachments, pending]) {
      await writeFile(path.join(files, f.id + ".txt"), "data");
      await writeFile(path.join(files, f.id + ".txt.txt"), "side");
    }
    const ids = [
      "main",
      "shared",
      "guest",
      "notice",
      "auto",
      "missing",
      "ended",
      "goal",
      "output",
      "unknown-provider",
      "no-item",
      "empty",
    ];
    for (const [i, id] of ids.entries())
      addRun(db, tid, id, i + 1, id === "ended" ? "completed" : "queued", { queueHeld: true });
    const msg = (id, extra = {}) => message(db, tid, id, extra);
    msg("main", { attachments, context, followsThreadSelection: true });
    msg("shared", { attachments: [shared] });
    msg("guest", { context: { ...context, guest } });
    msg("auto", { delegatedCompletion: { parentRunId: "parent", generation: 1, taskIds: [] } });
    msg("notice", {
      notification: { source: { kind: "system" }, outcome: "updated", summary: "notice" },
    });
    for (const id of ["ended", "goal", "output", "unknown-provider", "no-item", "empty"]) msg(id);
    set(db, "runs", "run_id", "goal", {
      steerWhenReadyRunId: "active",
      modelSelection: { instanceId: "claudeAgent", model: "example" },
    });
    set(db, "runs", "run_id", "unknown-provider", {
      modelSelection: { instanceId: "missing-provider", model: "example" },
    });
    set(db, "runs", "run_id", "output", {
      outputSchema: { type: "object", properties: { verdict: { type: "string" } } },
    });
    item(
      db,
      tid,
      "display",
      4,
      "user_message",
      {
        messageId: "msgmain",
        text: "original",
        createdBy: "user",
        creationSource: "web",
        inputIntent: "queued_turn",
        attachments,
        status: "pending",
        completedAt: null,
      },
      "main",
    );
    db.exec(
      "UPDATE orchestration_v2_projection_turn_items SET status='pending' WHERE turn_item_id='display'",
    );
    item(db, tid, "answer", 7, "user_input_request", {
      requestId: "request",
      questions: [],
      questionAnswer: { answers: { q: "ok" }, attachmentsByQuestionId: { q: [answer] } },
    });
    const a = await connect(auth),
      b = await connect(auth);
    const send = (id, runId, text, extra = {}, socket = a) =>
      socket.call("orchestration.dispatchCommand", {
        type: op,
        commandId: id,
        threadId: tid,
        runId,
        text,
        ...extra,
      });
    const saved = () =>
      JSON.parse(
        db
          .prepare(
            "select payload_json from orchestration_v2_projection_messages where message_id='msgmain'",
          )
          .get().payload_json,
      );
    try {
      const live = b.stream("orchestration.subscribeThread", {
        threadId: tid,
        afterSequence: 0,
        requestCompletionMarker: true,
      });
      await until(() => live.list.some((f) => f.kind === "synchronized"), "initial cursor");
      for (const [id, r, text, extra] of [
        ["unknown", "absent", "new"],
        ["missing-msg", "missing", "new"],
        ["ended", "ended", "new"],
        ["blank", "main", "  \t "],
        ["blank-missing", "absent", " ", { threadId: "absent" }],
        ["guest", "guest", "replacement"],
        ["automatic", "auto", "new"],
        ["notice", "notice", "new"],
        ["no-item", "no-item", "new"],
        ["ordinary", "main", "  before edit  "],
        ["guest-spoof", "main", "other", { context: { ...context, guest } }],
        [
          "model",
          "main",
          "new model",
          { modelSelection: { instanceId: "claudeAgent", model: "model 2" } },
        ],
        [
          "model-repeat",
          "main",
          "new model",
          { modelSelection: { instanceId: "claudeAgent", model: "model 2" } },
        ],
        ["parked-path", "goal", "/path/a"],
        ["parked-command", "goal", "/context all"],
        ["claude-pause", "goal", "/goal pause"],
        ["unknown-provider", "unknown-provider", "/goal"],
        ["output-compact", "output", "/COMPACT"],
        ["output-goal", "output", "/goal draft"],
        ["output-valid", "output", "write a result"],
        ["missing-file", "main", "edit", { attachments: [file(99)] }],
        ["duplicate", "main", "edit", { attachments: [shared, shared] }],
      ])
        out[id] = await send(id, r, text, extra);
      assert.equal(out.ordinary._tag, "Success");
      out.blankReplay = await send("blank", "main", "now valid");
      set(db, "runs", "run_id", "output", {
        outputSchema: { type: "array", contains: { type: "string" } },
      });
      out.invalidSchema = await send("invalid-schema", "output", "write");
      const schemas = [
        ["string-irrelevant-array", { type: "string", items: { contains: true } }],
        ["array-pattern", { type: "array", pattern: "X" }],
        ["type-list-pattern", { type: ["number", "string"], pattern: "X" }],
        ["primitive-property", { properties: { tag: "irrelevant" } }],
        ["unused-ref", { $defs: { Unused: { contains: true } } }],
        [
          "recursive",
          {
            $defs: { Node: { type: "object", properties: { next: { $ref: "#/$defs/Node" } } } },
            $ref: "#/$defs/Node",
          },
        ],
        ["external", { $ref: "https://example.invalid/schema" }],
        [
          "nested-resource",
          {
            properties: { sub: { $id: "nested", $ref: "#/$defs/Base" } },
            $defs: { Base: { type: "string" } },
          },
        ],
        ["sum", { oneOf: [{ type: "string" }, { type: "number" }] }],
        [
          "intersection",
          {
            allOf: [
              { type: "object", properties: { name: { type: "string" } } },
              { required: ["name"] },
            ],
          },
        ],
      ];
      out.schemaResults = [];
      for (const [label, schema] of schemas) {
        set(db, "runs", "run_id", "output", { outputSchema: schema });
        out.schemaResults.push([label, await send("schema-" + label, "output", "result")]);
      }
      const scopes = db.prepare("select scopes from auth_sessions limit 1").get().scopes;
      db.exec('update auth_sessions set scopes=\'["orchestration:operate","orchestration:read"]\'');
      const limited = await connect(auth);
      try {
        const logout = { text: " /LOGOUT", messageId: "unauthorized", attachments: [] };
        out.denyLaunch = await limited.call("orchestration.launchThread", {
          commandId: "logout-launch",
          projectId: "p",
          threadId: "logout-launch",
          title: "logout",
          modelSelection: { instanceId: "codex", model: "fixture" },
          runtimeMode: "auto",
          interactionMode: "default",
          workspaceStrategy: { type: "root" },
          initialMessage: logout,
        });
        out.denySend = await limited.call("orchestration.dispatchCommand", {
          type: "message.dispatch",
          commandId: "logout-send",
          threadId: tid,
          createdBy: "user",
          creationSource: "web",
          dispatchMode: { type: "start_immediately" },
          ...logout,
        });
        for (const denied of [out.denyLaunch, out.denySend])
          assert.equal(denied.cause[0].error.requiredPermission, "providers:manage");
        out.denyLogout = await send("denied", "empty", "  /LOGOUT", {}, limited);
        out.denyExplicit = await send(
          "denied-explicit",
          "main",
          "/logout",
          { attachments: [] },
          limited,
        );
        out.inheritLogout = await send("inherit", "main", "/logout", {}, limited);
        out.replayLogout = await send("inherit", "empty", "/logout", {}, limited);
      } finally {
        limited.close();
        db.prepare("update auth_sessions set scopes=?").run(scopes);
      }
      db.exec(
        "CREATE TRIGGER refuse_edit BEFORE INSERT ON orchestration_command_receipts WHEN NEW.command_id='replace' BEGIN SELECT RAISE(ABORT,'edit rollback'); END",
      );
      out.failed = await send("replace", "main", "drop", { attachments: [] });
      assert.equal(
        db
          .prepare(
            "SELECT count(*) AS n FROM orchestration_v2_effect_outbox WHERE command_id='replace'",
          )
          .get().n,
        0,
      );
      assert.deepEqual(saved().attachments, attachments);
      db.exec("DROP TRIGGER refuse_edit");
      out.rejectedClaim = await send("refused-upload", "guest", "new", { attachments: [pending] });
      assert.equal(readdirSync(files).length, 8);
      const claimedText = "with replacement";
      out.concurrent = await Promise.all([
        send("replace", "main", claimedText, { attachments: [pending] }),
        send("replace", "main", claimedText, { attachments: [pending] }, b),
      ]);
      assert.equal(out.concurrent[0]._tag, "Success", JSON.stringify(out.concurrent[0]));
      const accepted = saved().attachments[0];
      assert.match(accepted.id, /^queue-[0-9a-f-]{36}-txt$/);
      replacements.set(accepted.id, "claimed-txt");
      const artifact = path.join(files, accepted.id + ".txt");
      assert.equal(readFileSync(artifact, "utf8"), "data");
      await until(
        () =>
          db
            .prepare("SELECT status FROM orchestration_v2_effect_outbox WHERE command_id='replace'")
            .get()?.status === "succeeded",
        "attachment cleanup",
      );
      assert(!existsSync(path.join(files, removed.id + ".txt")));
      for (const keep of [shared, answer, pending])
        assert(existsSync(path.join(files, keep.id + ".txt")));
      out.replaceReplayMissing = await send("replace", "main", "replay", {
        attachments: [removed],
      });
      out.stale = await send("stale", "main", "restore", { attachments: [removed] });
      out.release = await send("release", "main", "cleared", { attachments: [] });
      await until(() => !existsSync(artifact), "claimed file removed");
      out.files = readdirSync(files).sort();
      out.rows = {};
      for (const t of ["messages", "turn_items", "runs", "threads"])
        out.rows[t] = rows(db, "orchestration_v2_projection_" + t);
      out.effects = rows(db, "orchestration_v2_effect_outbox");
      out.receipts = rows(db, "orchestration_command_receipts");
      out.events = rows(db, "orchestration_events");
      await until(
        () => live.list.filter((f) => f.kind === "event").length >= out.events.length,
        "live edits",
      );
      out.live = live.list;
      live.stop();
    } finally {
      a.close();
      b.close();
    }
  });
  await withServer(binary, dir, async (db, http, auth) => {
    const a = await connect(auth);
    try {
      out.afterRestart = await a.call("orchestration.dispatchCommand", {
        type: op,
        threadId: tid,
        commandId: "replace",
        runId: "main",
        text: "again",
        attachments: [removed],
      });
      const resumed = a.stream("orchestration.subscribeThread", {
        threadId: tid,
        afterSequence: 0,
        requestCompletionMarker: true,
      });
      await until(() => resumed.list.some((f) => f.kind === "synchronized"), "resume");
      out.resumed = resumed.list;
      resumed.stop();
    } finally {
      a.close();
    }
  });
  out.recoveredCleanup = await exerciseCleanup(binary, dir, files);
  return norm(out);
}
async function exerciseCleanup(binary, dir, files) {
  const { DatabaseSync } = await import("node:sqlite");
  const offline = new DatabaseSync(path.join(dir, "userdata/statev2.sqlite"));
  const at = "2020-01-01T00:00:00.000Z";
  const guestFile = file(14);
  set(offline, "threads", "thread_id", tid, {
    guestShare: {
      id: "share",
      host: "local",
      createdAt: at,
      expiresAt: "2099-01-01T00:00:00.000Z",
      guestName: null,
      messages: [
        {
          id: "guest",
          text: "attached",
          submittedAt: at,
          status: "pending",
          attachments: [guestFile],
        },
      ],
    },
  });
  const html = (attachmentId) => ({ htmlRender: { attachmentId, height: 100, title: "test" } });
  const app = (attachmentId) => ({
    t3McpApp: { server: "demo", tool: "show", attachmentId, resourceUri: "ui://demo/view" },
  });
  const outputs = [
    ["html_render", html(file(15).id), true],
    ["demo.show", app(file(16).id), true],
    ["preview_recording_stop", { id: file(17).id }, true],
    ["other", html(file(18).id), false],
    ["demo.unknown", app(file(19).id), false],
    ["html_render", { ...html(file(20).id), isError: true }, false],
  ];
  const candidates = [guestFile];
  for (const [i, [name, output]] of outputs.entries()) {
    item(
      offline,
      tid,
      "artifact" + i,
      20 + i,
      "dynamic_tool",
      { toolName: name, input: {}, output },
      "main",
    );
    candidates.push(file(15 + i));
  }
  for (const f of candidates) await writeFile(path.join(files, f.id + ".txt"), "retention check");
  const batch = ["interrupted", "temporary", "permanent"];
  for (const [i, id] of batch.entries()) {
    const f = file(10 + i);
    const location = path.join(files, f.id + ".txt");
    if (id === "interrupted") {
      await writeFile(location, "remove");
    } else {
      await mkdir(location);
      if (id === "temporary") await writeFile(path.join(location, "child"), "fixture");
    }
    await writeFile(location + ".txt", "sidecar");
    const request = {
      type: "attachment.cleanup",
      attachmentIds: [f.id, shared.id, ...(i === 0 ? candidates.map((f) => f.id) : [])],
      skipReferenced: true,
    };
    offline
      .prepare(
        "INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,lease_owner,available_at,created_at,updated_at) VALUES(?,?,?,'attachment.cleanup',?,?,?,?,?,?,?)",
      )
      .run(
        id,
        id,
        tid,
        JSON.stringify(request),
        i === 0 ? "running" : "pending",
        i === 0 ? 1 : 0,
        i === 0 ? "previous-server" : null,
        at,
        at,
        at,
      );
  }
  offline.close();
  return withServer(binary, dir, async (db) => {
    const record = (id) =>
      db
        .prepare(
          "SELECT status,attempt_count,lease_owner,completed_at,last_error FROM orchestration_v2_effect_outbox WHERE effect_id=?",
        )
        .get(id);
    const temp = path.join(files, file(11).id + ".txt");
    // An early retry can take place before browser pairing; a later retry must still succeed.
    await until(
      () => record("temporary").last_error && record("temporary").status === "pending",
      "temporary removal failure",
    );
    await rm(temp, { recursive: true });
    await writeFile(temp, "remove on retry");
    await until(() => record("permanent").status === "failed", "permanent cleanup failure");
    const seen = batch.map((id, i) => {
      const r = record(id);
      assert.equal(r.lease_owner, null);
      assert(r.completed_at);
      const name = path.join(files, file(10 + i).id + ".txt");
      assert.equal(existsSync(name), i === 2);
      assert.equal(existsSync(name + ".txt"), i === 2);
      return [
        r.status,
        id === "temporary" ? r.attempt_count >= 2 : r.attempt_count,
        !!r.last_error,
      ];
    });
    assert(existsSync(path.join(files, shared.id + ".txt")));
    assert.deepEqual(seen, [
      ["succeeded", 2, false],
      ["succeeded", true, false],
      ["failed", 5, true],
    ]);
    for (const [i, f] of candidates.entries())
      assert.equal(existsSync(path.join(files, f.id + ".txt")), i === 0 || outputs[i - 1][2], f.id);
    return seen;
  });
}

try {
  const all = await Promise.allSettled([
    exercise(reference, path.join(root, "ref")),
    exercise(ported, path.join(root, "go")),
  ]);
  for (const [i, r] of all.entries())
    if (r.status === "rejected") {
      console.error(i ? "Go" : "Release");
      throw r.reason;
    }
  const [ref, go] = all.map((r) => r.value);
  for (const key of Object.keys(ref)) assert.deepEqual(go[key], ref[key], key);
  console.log(
    Object.keys(ref).length +
      " queue edit observations matched, including persisted changes, scoped logout, attachment cleanup, rollback and restart.",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
