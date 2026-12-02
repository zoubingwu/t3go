// Compare execution through the external MCP tool and a restart of its server.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, realpath, rm, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { withServer, until } from "./server-fixture.mjs";

const binaries = process.argv.slice(2).map((p) => resolve(p));
assert.equal(binaries.length, 2);
const root = await realpath(await mkdtemp(join(tmpdir(), "t3go-step-")));
const bin = join(root, "bin");
await mkdir(bin);
await symlink(process.execPath, join(bin, "node"));
const source = `
import { appendFileSync, existsSync } from "node:fs";
const options = {returns:Schema.String};
const done = (name, value) => T3.step(name, options, Effect.succeed(value));
const number = Schema.NumberFromString;
T3.workflow("steps",{
  version:1,payload:Schema.Struct({mode:Schema.String}),resumeAfter:[],
  onEnd(input,{outcome}) {return Effect.sync(()=>appendFileSync(new URL("./cleanups",import.meta.url),input.mode+"="+outcome+"\\n"))}
},({mode})=>Effect.gen(function*(){
  yield* T3.title("First");
  yield* T3.tags(["pr","go","pr"]);
  yield* T3.title("Work "+mode);
  if(mode==="store") {
    const counter=T3.store.entry("prefix_%count",Schema.Number);
    const discarded=T3.store.entry("prefix_%discarded",Schema.String);
    const inc=counter.update(current=>Option.getOrElse(current,()=>0)+1);
    const count=yield* T3.step("counter",{returns:Schema.Number},Effect.gen(function*(){
      yield* Effect.all([inc,inc,inc,inc],{concurrency:"unbounded"});
      yield* T3.store.transaction(Effect.gen(function*(){
        yield* discarded.set("before");
        yield* Effect.ignore(T3.store.transaction(Effect.andThen(discarded.set("inside"),Effect.fail("rollback"))));
        if(Option.getOrThrow(yield* discarded.get)!=="before") throw new Error("nested rollback lost");
        yield* discarded.delete;
      }));
      yield* Effect.ignore(T3.store.transaction(Effect.andThen(counter.set(99),Effect.fail("rollback"))));
      return Option.getOrThrow(yield* counter.get);
    }));
    return {count,entries:yield* T3.step("list",{returns:Schema.Json},T3.store.entries("prefix_%",Schema.Number))};
  }
  if(mode==="dup"){
    yield* done("twice","ok");
    return yield* done("twice","again");
  }
  if(mode==="invalid") return yield* T3.step("bad",options,Effect.succeed(3));
  if(mode==="stop") return yield* T3.stop("finish here");
  if(mode==="skip") return yield* T3.skip("skip now");
  if(mode==="typed") return yield* T3.step("value",{returns:number},Effect.succeed(42));
  if(mode==="try") return yield* T3.step.try("maybe",options,Effect.fail("no"));
  if(mode==="retry"){
    let attempts=0;
    return yield* T3.step("repeat",{...options,retry:{times:2}},Effect.suspend(()=>++attempts<3?Effect.fail("retry"):Effect.succeed("ok")));
  }
  if(mode==="parallel"){
    return yield* Effect.all([done("left","1"),done("right","2")],{concurrency:"unbounded"});
  }
  const first=yield* T3.step("write"+"😀".repeat(130),options,Effect.sync(()=>{
    appendFileSync(new URL("./writes",import.meta.url),"write\\n");
    return "x".repeat(7998)+"😀"+"x".repeat(100);
  }));
  const path=new URL("./ready",import.meta.url);
  yield* T3.step("gate",options,Effect.suspend(()=>existsSync(path)?Effect.succeed("ready"):Effect.fail("not ready")));
  return {length:first.length,last:first.slice(-5)};
}));
`;
const reference = new Map();
async function exercise(binary, dir, isReference, resumer = binary) {
  const switched = binary !== resumer;
  await mkdir(join(dir, "workflows"), { recursive: true });
  await mkdir(join(dir, "userdata"));
  await writeFile(join(dir, "userdata/settings.json"), '{"workflowsEnabled":true}');
  await writeFile(join(dir, "workflows/steps.mjs"), source);
  const env = { PATH: bin + ":" + process.env.PATH };
  let id;
  function record(label, value) {
    if (isReference) reference.set(label, value);
    else assert.deepEqual(value, reference.get(label), label);
  }
  async function serve(check, server = binary) {
    await withServer(
      server,
      dir,
      async (db, _get, auth) => {
        const token = await mcpClient(auth, "full-access");
        const call = async (args) => {
          const r = await outsideCall(auth.base, token, "t3_workflow", args);
          assert.equal(r.isError, false, r.content[0].text);
          return r.structuredContent;
        };
        async function inspect(mode, runId, status) {
          await until(
            () =>
              db
                .prepare(
                  "SELECT status FROM workflow_runs WHERE run_id=? AND status IN ('completed','paused','stopped','skipped')",
                )
                .get(runId),
            mode,
          );
          const { run, steps } = await call({ action: "read", runId });
          assert.equal(run.status, status, JSON.stringify([run, steps]));
          record(mode, [
            run.runId,
            run.title,
            run.tags,
            run.detail,
            run.result,
            run.pauses,
            steps
              .map((s) => [
                s.name,
                s.kind,
                s.attempts,
                s.status,
                s.detail,
                s.result,
                s.startedAt != null,
                s.endedAt != null,
              ])
              .sort((a, b) => a[0].localeCompare(b[0])),
          ]);
        }
        await check(call, inspect, auth, db);
      },
      env,
    );
  }
  await serve(async (call, inspect, auth, db) => {
    for (const [mode, status] of Object.entries({
      typed: "completed",
      retry: "completed",
      try: "completed",
      parallel: "completed",
      store: "completed",
      invalid: "paused",
      dup: "paused",
      stop: "stopped",
      skip: "skipped",
      replay: "paused",
    })) {
      if (switched && mode !== "replay") continue;
      const started = await call({
        action: "start",
        workflow: "steps",
        idempotencyKey: mode,
        input: { mode },
      });
      id = started.run.runId;
      await inspect(mode, id, status);
      if (mode === "store") {
        const { entries } = await call({ action: "store", key: "prefix_%" });
        assert.deepEqual(entries, [{ key: "prefix_%count", value: 4 }]);
        record("store read from MCP", entries);
      }
    }
    assert.equal(await readFile(join(dir, "workflows/writes"), "utf8"), "write\n");
    process.kill(auth.pid, "SIGKILL");
  });
  await writeFile(join(dir, "workflows/ready"), "ready");
  await serve(async (call, inspect) => {
    await call({ action: "resume", runId: id });
    await inspect("replayed", id, "completed");
    assert.equal(await readFile(join(dir, "workflows/writes"), "utf8"), "write\n");
    const cleanups = await readFile(join(dir, "workflows/cleanups"), "utf8");
    if (switched) assert.equal(cleanups, "replay=completed\n");
    else record("cleanups", cleanups);
  }, resumer);
}
try {
  await exercise(binaries[0], join(root, "official"), true);
  await exercise(binaries[1], join(root, "go"), false);
  await exercise(binaries[0], join(root, "official-to-go"), false, binaries[1]);
  await exercise(binaries[1], join(root, "go-to-official"), false, binaries[0]);
  console.log(
    reference.size +
      " workflow execution scenarios matched, including resumes across both server implementations",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
