// The same workflow definitions and MCP calls run against both released and Go servers.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, realpath, rm, symlink, writeFile } from "node:fs/promises";
import { DatabaseSync } from "node:sqlite";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { withServer, until } from "./server-fixture.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
const [official, go] = process.argv.slice(2).map((p) => resolve(p));
const root = await realpath(await mkdtemp(join(tmpdir(), "t3go-children-")));
await mkdir(join(root, "bin"));
await symlink(process.execPath, join(root, "bin/node"));
const env = { PATH: join(root, "bin") + ":" + process.env.PATH };
const source = `
const opts={version:1,payload:Schema.String,resumeAfter:[]};
const old=T3.workflow("child",{...opts,payload:Schema.Struct({mode:Schema.String,n:Schema.NumberFromString}),returns:Schema.String},({mode,n})=>Effect.gen(function*(){
 if(mode==="gate")return Option.getOrThrow(yield* T3.wait("finish",{returns:Schema.String}));
 if(mode==="stop")return yield* T3.stop("stop now");
 if(mode==="skip")return yield* T3.skip("skip now");
 return "version 1 "+n;
}));
T3.workflow("child",{...opts,version:2},()=>Effect.succeed("version 2"));
T3.workflow("parent",opts,mode=>T3.invoke("result",old,{mode,n:42},mode==="collision"?{key:"detached"}:undefined));
T3.workflow("launcher",opts,()=>T3.step("launch",{returns:Schema.Json},Effect.gen(function*(){
 const subject="https://example.org/work";
 const {runId}=yield* T3.start(old,{mode:"gate",n:1},{key:"detached",subject});
 const rows=yield* T3.runs({workflow:old,keyPrefix:"det",subject});
 return {runId,rows:rows.map(({id,key,workflow,subject})=>({id,key,workflow,subject}))};
})));
T3.workflow("controls",opts,target=>T3.step("control",{returns:Schema.Json},Effect.gen(function*(){
 const missing=yield* T3.cancel("missing","nothing").pipe(Effect.catchTag("WorkflowRunNotFoundError",e=>Effect.succeed(e.runId)));
 const withdrawn=yield* T3.withdraw({run:target,name:"absent"});
 yield* T3.cancel(target,"from a workflow");
 return {missing,withdrawn};
})));
`;
const expected = new Map();
async function exercise(first, second, dir, reference) {
  await mkdir(join(dir, "workflows"), { recursive: true });
  await mkdir(join(dir, "userdata"));
  await writeFile(join(dir, "userdata/settings.json"), '{"workflowsEnabled":true}');
  await writeFile(join(dir, "workflows/children.mjs"), source);
  let parent, child, untold, ended, orphan, abandoned;
  function check(label, value) {
    if (reference) expected.set(label, value);
    else assert.deepEqual(value, expected.get(label), label);
  }
  const serve = (binary, visit) =>
    withServer(
      binary,
      dir,
      async (db, _, auth) => {
        const token = await mcpClient(auth, "full-access");
        async function tool(a) {
          const r = await outsideCall(auth.base, token, "t3_workflow", a);
          assert.ok(!r.isError, JSON.stringify(r));
          return r.structuredContent;
        }
        const start = async (workflow, idempotencyKey, input) =>
          (await tool({ action: "start", workflow, idempotencyKey, input })).run.runId;
        const state = (id, status) =>
          until(
            () => {
              const row = db
                .prepare("SELECT status,detail FROM workflow_runs WHERE run_id=?")
                .get(id);
              if (status !== "paused") assert.notEqual(row?.status, "paused", row?.detail);
              return row?.status === status;
            },
            id + " " + status,
          );
        async function view(id, label) {
          const { run, steps } = await tool({ action: "read", runId: id });
          check(label, [
            run.status,
            run.detail,
            run.result,
            steps.map((s) => [s.name, s.kind, s.status, s.detail, s.result]),
          ]);
          return run;
        }
        const childOf = (id) =>
          until(
            () =>
              db.prepare("SELECT run_id FROM workflow_runs WHERE parent_run_id=?").get(id)?.run_id,
            "child of " + id,
          );
        await visit({ tool, start, state, view, childOf });
      },
      env,
    );
  await serve(first, async ({ tool, start, state, view, childOf }) => {
    for (const mode of ["fast", "skip", "stop"]) {
      const id = await start("parent", mode, mode);
      await state(id, "completed");
      await view(id, mode);
      await view(await childOf(id), mode + " child");
    }
    const launcher = await start("launcher", "launch", "");
    await state(launcher, "completed");
    const launched = await view(launcher, "detached start and list");
    const detached = launched.result.runId;
    const conflict = await start("parent", "collision", "collision");
    await state(conflict, "paused");
    await view(conflict, "collision");
    const control = await start("controls", "controls", detached);
    await state(control, "completed");
    await view(control, "controls");
    await view(detached, "cancelled from step");
    const cancelled = await start("parent", "cancel", "gate");
    const part = await childOf(cancelled);
    await state(part, "waiting");
    await state(cancelled, "waiting");
    await tool({ action: "cancel", runId: cancelled, reason: "family" });
    await state(part, "cancelled");
    await view(part, "cascade");
    untold = await start("parent", "untold", "gate");
    ended = await childOf(untold);
    await state(untold, "waiting");
    await state(ended, "waiting");
    abandoned = await start("parent", "abandoned", "gate");
    orphan = await childOf(abandoned);
    await state(abandoned, "waiting");
    await state(orphan, "waiting");
    parent = await start("parent", "restart", "gate");
    child = await childOf(parent);
    await state(parent, "waiting");
    await state(child, "waiting");
  });
  // Simulate two interruption points in the release's multi-transaction cancellation:
  // the child ended before its parent was told, or the parent ended before cancelling the child.
  const db = new DatabaseSync(join(dir, "userdata/statev2.sqlite"));
  try {
    const end = db.prepare(
      "UPDATE workflow_runs SET status='cancelled',ended_at=?,detail='interrupted',result_json='null' WHERE run_id=?",
    );
    for (const id of [ended, abandoned]) end.run(new Date().toISOString(), id);
  } finally {
    db.close();
  }
  await serve(second, async ({ tool, state, view }) => {
    await tool({ action: "signal", runId: child, wait: "finish", value: "from child" });
    await state(parent, "completed");
    await view(parent, "restart");
    await view(child, "restart child");
    await state(untold, "completed");
    await view(untold, "recovered outcome");
    await state(orphan, "cancelled");
    await view(orphan, "recovered cancellation");
  });
}
try {
  await exercise(official, official, join(root, "reference"), true);
  for (const [a, b, label] of [
    [go, go, "go"],
    [official, go, "takeover"],
    [go, official, "return"],
  ])
    await exercise(a, b, join(root, label), false);
  console.log(
    expected.size + " child workflow comparisons passed, including both restart directions",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
