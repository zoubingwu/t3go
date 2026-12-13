import { supportedHelp } from "./cli-help-fixture.mjs";
// Compare workflow CLI output and the outside MCP tool through both running releases.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdir, mkdtemp, realpath, rm, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";

const binaries = process.argv.slice(2).map((p) => resolve(p));
assert.equal(binaries.length, 2);
const root = await realpath(await mkdtemp(join(tmpdir(), "t3go-workflow-cli-")));
const bin = join(root, "bin");
await mkdir(bin);
await symlink(process.execPath, join(bin, "node"));
const env = {
  PATH: bin + ":" + process.env.PATH,
  DO_NOT_TRACK: "1",
  T3CODE_THREAD_ID: "",
  T3CODE_TELEMETRY_ENABLED: "false",
};
const cases = [];
async function exercise(binary, dir, reference) {
  await mkdir(dir);
  const output = [];
  function record(label, v) {
    const cleaned = JSON.stringify(v)
      .replaceAll(dir, "<home>")
      .replace(/\bt3go workflow/g, "t3 workflow");
    if (reference) cases.push([label, cleaned]);
    else assert.deepEqual([label, cleaned], cases[output.length], label);
    output.push(label);
  }
  function cli(args) {
    const child = spawnSync(binary, ["workflow", ...args], {
      encoding: "utf8",
      cwd: dir,
      env: { ...process.env, ...env, HOME: dir, T3CODE_HOME: dir },
    });
    if (child.error) throw child.error;
    record(args.join(" "), [child.status, supportedHelp(child.stdout), child.stderr]);
    return child;
  }
  for (const sub of [
    "",
    "list",
    "show",
    "questions",
    "hooks",
    "start",
    "cancel",
    "resume",
    "withdraw",
    "signal",
    "store",
    "store list",
    "store set",
    "store delete",
  ]) {
    cli([...sub.split(" ").filter(Boolean), "--help"]);
  }
  for (const args of [
    ["store", "typo"],
    ["store", "set"],
    ["withdraw"],
    ["start"],
    ["start", "--input"],
    ["list", "--status"],
    ["show"],
    ["store", "set", "key"],
    ["start", "name"],
    ["list", "--status", "bad"],
    ["signal", "{}"],
    ["start", "n", "--key", "x", "--input", "?"],
    ["store", "set", "a", "x"],
    ["list", "--json"],
  ])
    cli(args);
  const server = (visit) => withServer(binary, dir, visit, env);
  await server(async (db, get, auth) => {
    const token = await mcpClient(auth, "full-access");
    const reader = await mcpClient(auth, "read-only");
    for (const [p, t, h] of [
      [{ action: "list" }, reader],
      [{ action: "hooks" }, reader],
      [{ action: "store_set", key: "x", value: 1 }, reader],
      [{ action: "hooks" }, token, { "T3-Mode-Limit": "auto/default" }],
      [{ action: "store_set", value: null }, token],
      [{ action: "store", key: " " }, token],
      [{ action: "list", random: 1 }, token],
      [{}, token],
      [{ action: "read", runId: 3 }, token],
      [{ action: "list", status: "bad" }, token],
      [{ action: "store", key: null }, token],
      [{ action: "start", workflow: " " }, token],
    ]) {
      const r = await outsideCall(auth.base, t, "t3_workflow", p, h);
      record("MCP " + JSON.stringify(p), r?.content?.[0]?.text);
    }
    for (const args of [
      ["list"],
      ["show", "absent", "--json"],
      ["questions", "--json"],
      ["hooks", "--json"],
      ["store", "set", "key", "null"],
      ["start", "demo", "--key", "try"],
      ["signal", "null", "--run", "x", "--wait", "y"],
      ["withdraw", "--run", "x", "--wait", "y"],
      ["cancel", "x"],
      ["resume", "x"],
    ])
      cli(args);
    db.exec(`INSERT INTO workflow_runs(run_id,workflow,version,engine_tag,idempotency_key,title,status,started_at,updated_at,ended_at,tags_json,subject_url,result_json)
       VALUES('r','demo',1,'demo@1','once','Review','completed','2025-01-01','2025-01-02','2025-01-02','["pr"]','https://github.com/acme/repo/pull/1','{"z":2,"a":1}'),
       ('skip','demo',1,'demo@1','skip','Skip','skipped','2025-02-01','2025-02-01','2025-02-01','[]',NULL,NULL);
     INSERT INTO workflow_steps(run_id,name,kind,status,attempts,started_at,ended_at,detail,environment_id) VALUES('r','review','agent','completed',2,'2025','2025','ok','other');
     INSERT INTO workflow_waits(run_id,name,workflow,token,schema_json,request_json,opened_at) VALUES('r','confirm','demo','t','{}','{"kind":"review","title":"Proceed?"}','2025');`);
  });
  await mkdir(join(dir, "workflows"), { recursive: true });
  await writeFile(
    join(dir, "workflows/demo.mjs"),
    'T3.workflow("demo", {version:1,payload:Schema.Struct({}),triggers:[T3.webhook("issue.closed")]},()=>Effect.void);',
  );
  await writeFile(join(dir, "userdata/settings.json"), JSON.stringify({ workflowsEnabled: true }));
  await server(async (db, get, auth) => {
    const token = await mcpClient(auth, "full-access");
    const hooks = JSON.parse(cliHook(["hooks", "--json"]).stdout);
    assert.equal(hooks.length, 1);
    const path = hooks[0].path;
    assert.match(path, /^\/api\/hooks\/wf-demo\.issue%252Eclosed\/[a-f\d-]{36}$/);
    record("hook id", path.slice(0, path.lastIndexOf("/")));
    function cliHook(args) {
      return spawnSync(binary, ["workflow", ...args], {
        encoding: "utf8",
        cwd: dir,
        env: { ...process.env, ...env, HOME: dir, T3CODE_HOME: dir },
      });
    }
    for (const args of [
      ["list"],
      ["list", "--json"],
      ["list", "--status", "skipped", "--json"],
      ["list", "--tag", "pr", "--json"],
      ["list", "--subject", "https://github.com/acme/repo/pull/1"],
      ["list", "--limit", "1", "--json"],
      ["list", "--limit", "1", "--before", "r", "--json"],
      ["show", "r"],
      ["show", "r", "--json"],
      ["show", "missing"],
      ["questions"],
      ["questions", "--kind", "review", "--json"],
      ["resume", "r", "--json"],
      ["cancel", "r"],
      ["store", "list", "--json"],
      ["store", "set", " a% ", '{"z":1,"a":false}'],
      ["store", "set", " a% 2", "null"],
      ["store", "list", " a% ", "--json"],
      ["store", "list"],
      ["store", "delete", " a% 2"],
      ["store", "delete", "absent"],
    ])
      cli(args);
    const r = await outsideCall(auth.base, token, "t3_workflow", { action: "store", key: " a% " });
    cli(["start", "demo", "--key", "once", "--input", "null", "--json"]);
    cli(["start", "unregistered", "--key", "new"]);
    cli(["withdraw", "--run", "r", "--wait", "absent", "--json"]);
    for (const [action, p] of [
      ["resume", { runId: "r" }],
      ["cancel", { runId: "r" }],
      ["withdraw", { runId: "missing", wait: "none" }],
    ]) {
      const response = await outsideCall(auth.base, token, "t3_workflow", { action, ...p });
      record("control " + action, response.content[0].text);
    }
    const sentAt = Date.now();
    cli(["signal", '"original"', "--workflow", "posted", "--channel", "arrived", "--id", "event"]);
    db.exec(
      "INSERT INTO workflow_steps(run_id,name,kind,status,started_at) VALUES ('r','pool','queue','completed','2025')",
    );
    cli(["signal", "null", "--run", "r", "--wait", "pool", "--id", "queue"]);
    cli(["signal", "false", "--run", "missing", "--wait", "future", "--id", "another"]);
    const signal = () =>
      db
        .prepare(
          "SELECT address,value_json,expires_at,sender_json FROM workflow_mail WHERE signal_id='event'",
        )
        .get();
    const first = signal(),
      sender = JSON.parse(first.sender_json);
    const acceptedAt = Date.parse(sender.answeredAt),
      expirationBase = Date.parse(first.expires_at) - 7 * 24 * 3600 * 1000;
    assert.ok(sentAt <= acceptedAt && acceptedAt <= expirationBase && expirationBase <= Date.now());
    record("durable signal", [first.address, first.value_json, sender.answeredBy]);
    cli([
      "signal",
      '"replacement"',
      "--workflow",
      "posted",
      "--channel",
      "different",
      "--id",
      "event",
    ]);
    assert.deepEqual(signal(), first);
    db.prepare(
      "INSERT INTO workflow_signals(signal_id,kept_until) VALUES ('seen','2099-12-31')",
    ).run();
    cli(["signal", "{}", "--workflow", "posted", "--channel", "already", "--id", "seen"]);
    assert.equal(
      db.prepare("SELECT count(*) AS n FROM workflow_mail WHERE signal_id='seen'").get().n,
      0,
    );
    db.exec(
      "INSERT INTO workflow_mail(signal_id,address,value_json,expires_at) VALUES ('expired','[]','null','2020-01-01'); INSERT INTO workflow_signals(signal_id,kept_until) VALUES ('expired','2020-01-01');",
    );
    record("persisted exact key", r.content[0].text);
    assert.equal(r.structuredContent.entries.length, 1);
  });
  await server(async (db) => {
    await until(
      () =>
        !db
          .prepare(
            "SELECT 1 FROM workflow_mail WHERE signal_id='expired' UNION ALL SELECT 1 FROM workflow_signals WHERE signal_id='expired'",
          )
          .get(),
      "expired mail and receipt",
    );
    record("expired mail cleared", true);
    cli(["store", "list", "--json"]);
  });
  await writeFile(
    join(dir, "workflows/body.mjs"),
    `
    import { existsSync } from "node:fs";
    let runs = 0;
    let retry = 0;
    T3.workflow("body", {version:1,payload:Schema.Struct({})}, () => Effect.succeed("old"));
    T3.workflow("body", {version:2,payload:Schema.Struct({mode:Schema.String}),resumeAfter:[]}, ({mode},{id}) => Effect.gen(function*(){
      if(mode==="restart") return existsSync(new URL("./ready",import.meta.url)) ? "after restart" : yield* Effect.never;
      if(mode==="resume") {
        if(retry++===0) return yield* Effect.fail(new Error("first pass"));
        return "second pass";
      }
      if(mode==="stop") return yield* T3.stop("finished early");
      if(mode==="skip") return yield* T3.skip("not applicable");
      if(mode==="pause") return yield* Effect.fail(new Error("try again"));
      if(mode==="invalid") return new Map();
      if(mode==="nothing") return;
      runs++;
      yield* Effect.sleep("200 millis");
      return { mode, id, runs };
    }));
  `,
  );
  await server(async (db, get, auth) => {
    const token = await mcpClient(auth, "full-access");
    const call = (args) => outsideCall(auth.base, token, "t3_workflow", args);
    const start = (key, input) =>
      call({ action: "start", workflow: "body", idempotencyKey: key, input });
    record("bad payload", (await start("bad", {})).content[0].text);
    for (const mode of ["done", "stop", "skip", "pause", "invalid", "nothing"]) {
      const key = "\u5de5\u4f5c-" + mode;
      const responses = await Promise.all(
        Array.from({ length: mode === "done" ? 4 : 1 }, () => start(key, { mode })),
      );
      const ids = responses.map((r) => {
        assert.equal(r.isError, false, r.content[0].text);
        return r.structuredContent.run.runId;
      });
      assert.equal(new Set(ids).size, 1);
      const id = ids[0];
      const row = await until(
        () =>
          db
            .prepare(
              "SELECT * FROM workflow_runs WHERE run_id=? AND status IN ('completed','paused','stopped','skipped')",
            )
            .get(id),
        mode,
      );
      const { run, steps } = (await call({ action: "read", runId: id })).structuredContent;
      record("executed " + mode, [
        id,
        run.title,
        run.version,
        run.status,
        run.detail,
        run.result,
        run.pauses,
        run.resumesAt,
        steps,
        row.input_json,
        row.result_json,
      ]);
      if (mode === "done") {
        assert.equal(run.result.runs, 1);
        assert.equal(run.result.id, id);
      }
      if (mode === "skip") assert.equal(row.input_json, null);
      if (run.endedAt)
        record("retry ended " + mode, (await start(key, null)).structuredContent.run.runId);
    }
    for (const method of ["workflows.resume", "workflows.cancel"]) {
      for (const args of [{}, { runId: 1 }, { runId: "missing" }, { runId: "r" }]) {
        record(method + JSON.stringify(args), await firstFrame(auth, method, args));
      }
    }
    record(
      "invalid cancel reason",
      await firstFrame(auth, "workflows.cancel", { runId: "r", reason: 1 }),
    );
    const resumeId = (await start("resume", { mode: "resume" })).structuredContent.run.runId;
    await until(
      () =>
        db.prepare("SELECT 1 FROM workflow_runs WHERE run_id=? AND status='paused'").get(resumeId),
      "pause before resume",
    );
    record("RPC resume", await firstFrame(auth, "workflows.resume", { runId: resumeId }));
    const retried = await until(
      () =>
        db
          .prepare(
            "SELECT status,result_json,pauses FROM workflow_runs WHERE run_id=? AND ended_at IS NOT NULL",
          )
          .get(resumeId),
      "resumed completion",
    );
    assert.equal(retried.status, "completed");
    record("resumed body", retried);
    const ws = await connect(auth);
    try {
      const snapshots = ws.stream("workflows.subscribe", {});
      const changes = ws.stream("workflows.subscribe", { changes: true }, false);
      const counts = ws.stream("workflows.counts", {});
      await until(
        () => snapshots.list[0] && changes.list[0] && counts.list[0],
        "initial workflow streams",
      );
      const cancelId = (await start("cancel", { mode: "restart" })).structuredContent.run.runId;
      const active = await until(
        () => counts.list.find((v) => v.active === counts.list[0].active + 1),
        "started count",
      );
      record("started count", active);
      record(
        "RPC cancel",
        await firstFrame(auth, "workflows.cancel", { runId: cancelId, reason: "by owner" }),
      );
      record(
        "cancelled body",
        db
          .prepare("SELECT status,detail,result_json FROM workflow_runs WHERE run_id=?")
          .get(cancelId),
      );
      const cancelled = await until(
        () =>
          snapshots.list.find((frame) =>
            frame.runs.some((r) => r.runId === cancelId && r.status === "cancelled"),
          ),
        "cancelled snapshot",
      );
      record(
        "whole-list workflow transition",
        cancelled.runs.find((r) => r.runId === cancelId).status,
      );
      let acknowledged = 0;
      const seen = await until(() => {
        for (const frame of changes.list.slice(1)) {
          if (frame.runs.some((r) => r.runId === cancelId && r.status === "cancelled"))
            return frame;
        }
        if (changes.list.length > acknowledged) {
          acknowledged = changes.list.length;
          changes.ack();
        }
      }, "cancelled delta");
      record("changed workflow transition", [
        seen._tag,
        seen.removed,
        seen.closed,
        seen.questions,
        seen.runs.find((r) => r.runId === cancelId).status,
      ]);
      const totals = await until(
        () =>
          counts.list.find(
            (v) => v.total === counts.list[0].total + 1 && v.active === counts.list[0].active,
          ),
        "updated counts",
      );
      record("updated counts", totals);
    } finally {
      ws.close();
    }
    const pending = await start("restart", { mode: "restart" });
    assert.equal(pending.structuredContent.run.status, "running");
    process.kill(auth.pid, "SIGKILL");
  });
  await writeFile(join(dir, "workflows/ready"), "ready");
  await server(async (db) => {
    const row = await until(
      () =>
        db
          .prepare(
            "SELECT status,result_json FROM workflow_runs WHERE idempotency_key='restart' AND ended_at IS NOT NULL",
          )
          .get(),
      "restarted body",
    );
    assert.equal(row.result_json, '"after restart"');
    record("process restart", row);
  });
  // The released engine must be able to recover a signal saved by either backend.
  await writeFile(
    join(dir, "workflows/posted.mjs"),
    'T3.workflow("posted",{version:1,payload:Schema.Struct({}),returns:Schema.String},()=>Effect.map(T3.wait("payload",{returns:Schema.String,channel:"arrived"}),Option.getOrThrow));',
  );
  await withServer(
    binaries[0],
    dir,
    async (db, get, auth) => {
      const token = await mcpClient(auth, "full-access");
      const started = await outsideCall(auth.base, token, "t3_workflow", {
        action: "start",
        workflow: "posted",
        idempotencyKey: "consume",
      });
      assert.equal(started.isError, false, started.content[0].text);
      const id = started.structuredContent.run.runId;
      const run = await until(
        () =>
          db
            .prepare(
              "SELECT result_json,status FROM workflow_runs WHERE run_id=? AND ended_at IS NOT NULL",
            )
            .get(id),
        "recovered signal",
      );
      assert.equal(run.status, "completed");
      record("released engine consumed buffered signal", JSON.parse(run.result_json));
      assert.equal(JSON.parse(run.result_json), "original");
    },
    env,
  );
  return output.length;
}
try {
  await exercise(binaries[0], join(root, "ref"), true);
  console.log(
    (await exercise(binaries[1], join(root, "go"), false)) +
      " workflow CLI and MCP results matched",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
