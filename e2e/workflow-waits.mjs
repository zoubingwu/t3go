// Compare wait registration and wake delivery through the shipped MCP and browser interfaces.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, realpath, rm, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { firstFrame, until, withServer } from "./server-fixture.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";

const [official, go] = process.argv.slice(2).map((p) => resolve(p));
const root = await realpath(await mkdtemp(join(tmpdir(), "t3go-waits-")));
const bin = join(root, "bin");
await mkdir(bin);
await symlink(process.execPath, join(bin, "node"));
const env = { PATH: bin + ":" + process.env.PATH };
const source = `
T3.workflow("waits",{version:1,payload:Schema.Struct({mode:Schema.String})},({mode})=>
 Effect.gen(function*(){
   if(mode==="clock" || mode==="zero"){
     yield* T3.sleep("nap",mode==="zero"?"0 millis":"1800 millis");
     return "awake";
   }
   const waiting = ["early","direct","restart","timeout"].includes(mode)
    ? T3.wait("gate",{returns:Schema.String,channel:"gate",...(mode==="timeout"?{timeout:"1 second"}:{})})
    : T3.ask("gate",{title:"Ship?",choices:["yes",{value:"no",requireReason:true}]});
   return Option.getOrElse(yield* waiting,()=>"closed");
 }));
const channel="team / alerts";
for(const name of ["listener","other-listener"]){
 T3.workflow(name,{version:1,payload:Schema.String},mode=>Effect.map(
  T3.wait("news",{channel,returns:mode==="number"?Schema.Number:Schema.String}),Option.getOrThrow));
}
T3.workflow("sender",{version:1,payload:Schema.String},mode=>T3.step("post",{returns:Schema.Json},Effect.gen(function*(){
 const address={workflow:"listener",channel};
 if(mode==="buffer"){
  return [yield* T3.signal(address,"expired",{ttl:"0 millis"}),yield* T3.signal(address,"first",{ttl:"10 minutes"}),yield* T3.signal(address,"second")];
 }
 const invalid=yield* T3.signal(address,{}, {id:"invalid"}).pipe(Effect.catchTag("WorkflowInputError",e=>Effect.succeed(e.problem)));
 const strings=yield* T3.signalAll(address,"only matching listeners");
 const others=yield* T3.signalAll({channel},"across workflows");
 const numbers=yield* T3.signalAll({channel},23);
 const none=yield* T3.signalAll({channel},0);
 return {invalid,strings,others,numbers,none};
})));
`;
const outcomes = new Map();
async function exercise(first, second, dir, reference, switched) {
  await mkdir(join(dir, "workflows"), { recursive: true });
  await mkdir(join(dir, "userdata"));
  await writeFile(join(dir, "workflows/waits.mjs"), source);
  await writeFile(join(dir, "userdata/settings.json"), '{"workflowsEnabled":true}');
  const ids = {};
  let clockDeadline;
  function record(key, value) {
    if (reference) outcomes.set(key, value);
    else assert.deepEqual(value, outcomes.get(key), key);
  }
  async function serve(binary, visit) {
    await withServer(
      binary,
      dir,
      async (db, _get, auth) => {
        const token = await mcpClient(auth, "full-access");
        const tool = async (args, ok = true) => {
          const r = await outsideCall(auth.base, token, "t3_workflow", args);
          assert.equal(!r.isError, ok, JSON.stringify(r));
          return ok ? r.structuredContent : r.content[0].text;
        };
        async function start(mode) {
          const r = await tool({
            action: "start",
            workflow: "waits",
            idempotencyKey: mode,
            input: { mode },
          });
          ids[mode] = r.run.runId;
        }
        async function status(mode, want) {
          await until(
            () => {
              const r = db
                .prepare("SELECT status,detail FROM workflow_runs WHERE run_id=?")
                .get(ids[mode]);
              assert.notEqual(r?.status, "paused", r?.detail);
              return r?.status === want;
            },
            mode + " " + want,
          );
        }
        async function result(mode) {
          await status(mode, "completed");
          const r = await tool({ action: "read", runId: ids[mode] });
          const clean = (value) => {
            if (!value?.answeredAt) return value;
            assert.ok(
              Number.isFinite(Date.parse(value.answeredAt)) && !value.answeredAt.startsWith("1970"),
            );
            if (mode === "rpc")
              assert.ok(
                db
                  .prepare("SELECT 1 FROM auth_sessions WHERE session_id=?")
                  .get(value.answeredBySession),
              );
            else assert.equal(value.answeredBySession, undefined);
            const { answeredAt, answeredBySession, ...rest } = value;
            return rest;
          };
          record(mode, [
            clean(r.run.result),
            r.steps.map((s) => [s.kind, s.attempts, s.detail, s.status, clean(s.result)]),
          ]);
        }
        await visit({ tool, start, status, result, auth, db });
      },
      env,
    );
  }
  await serve(first, async ({ tool, start, status, result, auth, db }) => {
    if (!switched) {
      const launch = async (workflow, key, input) => {
        ids[key] = (
          await tool({ action: "start", workflow, idempotencyKey: key, input })
        ).run.runId;
      };
      await launch("sender", "buffer", "buffer");
      await result("buffer");
      const mail = db
        .prepare("SELECT signal_id,expires_at,sender_json FROM workflow_mail ORDER BY rowid")
        .all();
      const kept = mail.filter((row) => row.signal_id.startsWith(ids.buffer + "/"));
      record(
        "authored signal ids",
        kept.filter((row) => !row.signal_id.endsWith("/0")).map((row) => row.signal_id),
      );
      const tenMinutes = kept.find((row) => row.signal_id.endsWith("/1"));
      assert.ok(
        Math.abs(
          Date.parse(tenMinutes.expires_at) -
            Date.parse(JSON.parse(tenMinutes.sender_json).answeredAt) -
            600000,
        ) < 1500,
      );
      for (const key of ["early-one", "early-two"]) {
        await launch("listener", key, "text");
        await result(key);
      }
      for (const [workflow, key, payload] of [
        ["listener", "first-text", "text"],
        ["listener", "num", "number"],
        ["listener", "second-text", "text"],
        ["other-listener", "across", "text"],
      ]) {
        await launch(workflow, key, payload);
        await status(key, "waiting");
      }
      await launch("sender", "broadcast", "broadcast");
      await result("broadcast");
      for (const key of ["first-text", "second-text", "across", "num"]) await result(key);
      const keyed = { action: "signal", workflow: "waits", channel: "gate" };
      for (const [signalId, value] of [
        ["bad", 32],
        ["first", "early"],
      ]) {
        record(signalId, await tool({ ...keyed, signalId, value }));
      }
      await start("early");
      await result("early");
      await start("direct");
      await status("direct", "waiting");
      record("invalid", await tool({ ...keyed, signalId: "invalid", value: true }, false));
      const send = { ...keyed, signalId: "direct", value: "one" };
      record("taken", await Promise.all([tool(send), tool(send)]));
      await result("direct");
      for (const mode of ["rpc", "withdraw", "answer"]) {
        await start(mode);
        await status(mode, "waiting");
        const runId = ids[mode];
        const sign = { action: "signal", runId, wait: "gate" };
        record(mode + " required", await tool({ ...sign, value: { choice: "no" } }, false));
        if (mode === "rpc")
          record(
            "rpc reply",
            await firstFrame(auth, "workflows.answer", {
              runId,
              name: "gate",
              choice: "no",
              reason: "later",
            }),
          );
        if (mode === "withdraw") {
          const req = { action: "withdraw", runId, wait: "gate", reason: "changed" };
          record("withdrawals", [(await tool(req)).withdrawal, (await tool(req)).withdrawal]);
        }
        if (mode === "answer")
          record(
            "answer receipt",
            await tool({
              ...sign,
              value: {
                choice: "yes",
                answeredAt: "1970-01-01",
                answeredBy: "forged",
                answeredBySession: "forged",
              },
            }),
          );
        await result(mode);
      }
      const baseAnswer = { runId: "missing", name: "gate", choice: "yes" };
      for (const [key, patch] of Object.entries({
        missing: {},
        badReason: { reason: 23 },
        badChoice: { choice: [] },
        badName: { name: 42 },
      })) {
        record(
          "rpc " + key,
          await firstFrame(auth, "workflows.answer", { ...baseAnswer, ...patch }),
        );
      }
      await start("cancel");
      await status("cancel", "waiting");
      const stopped = await tool({ action: "cancel", runId: ids.cancel });
      record("cancel waiting", [
        stopped.run.status,
        stopped.steps.map((s) => [s.status, s.detail]),
      ]);
      await start("timeout");
      await result("timeout");
    }
    if (!switched) {
      await start("zero");
      await result("zero");
    }
    await start("clock");
    clockDeadline = await until(
      () =>
        db
          .prepare(
            "SELECT deliver_at FROM cluster_messages WHERE entity_id=? AND entity_type='Workflow/-/DurableClock'",
          )
          .get(ids.clock)?.deliver_at,
      "durable clock",
    );
    await start("restart");
    await status("restart", "waiting");
  });
  await serve(second, async ({ tool, result, db }) => {
    record(
      "after restart",
      await tool({
        action: "signal",
        runId: ids.restart,
        wait: "gate",
        signalId: "restart",
        value: "survived",
      }),
    );
    await result("restart");
    await result("clock");
    const row = db
      .prepare(
        "SELECT deliver_at,processed,payload FROM cluster_messages WHERE entity_id=? AND entity_type='Workflow/-/DurableClock'",
      )
      .get(ids.clock);
    assert.equal(row.deliver_at, clockDeadline);
    assert.ok(Date.now() >= clockDeadline);
    assert.equal(JSON.parse(row.payload).wakeUp, clockDeadline);
    const journal = db
      .prepare(
        "SELECT m.entity_type,m.tag,m.payload,r.payload AS reply FROM cluster_messages m LEFT JOIN cluster_replies r ON r.id=m.last_reply_id WHERE m.entity_id=? AND (m.entity_type='Workflow/-/DurableClock' OR m.tag='deferred') ORDER BY m.entity_type",
      )
      .all(ids.clock);
    record(
      "clock journal",
      journal.map((m) => {
        const p = JSON.parse(m.payload);
        delete p.wakeUp;
        return [m.entity_type, m.tag, p, JSON.parse(m.reply)];
      }),
    );
  });
}
try {
  await exercise(official, official, join(root, "ref"), true, false);
  await exercise(go, go, join(root, "go"), false, false);
  await exercise(official, go, join(root, "to-go"), false, true);
  await exercise(go, official, join(root, "to-ref"), false, true);
  console.log(
    outcomes.size + " workflow wait comparisons passed, including both restart directions",
  );
} finally {
  await rm(root, { force: true, recursive: true });
}
