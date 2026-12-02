// Compare pool ordering, cancellation and admission after a pause through the public workflow tool.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, realpath, rm, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { withServer, until } from "./server-fixture.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";

const [official, go] = process.argv.slice(2).map((p) => resolve(p));
const root = await realpath(await mkdtemp(join(tmpdir(), "t3go-pools-")));
const bin = join(root, "bin");
await mkdir(bin);
await symlink(process.execPath, join(bin, "node"));
const env = { PATH: bin + ":" + process.env.PATH };
const source = `
import { existsSync } from "node:fs";
const payload=Schema.Struct({mode:Schema.String,size:Schema.Number});
const options={version:1,payload,resumeAfter:[]};
const gate=()=>Effect.map(T3.wait("finish",{returns:Schema.String}),Option.getOrThrow);
T3.workflow("shared",options,({size})=>T3.within("workers",{limit:size},gate()));
T3.workflow("serial",{...options,concurrency:1},({mode})=>T3.within(mode==="nested"?"serial":"second",{limit:1},
 Effect.gen(function*(){
  if(mode==="fragile")yield* T3.step("check",{returns:Schema.String},Effect.suspend(()=>existsSync(new URL("./ready",import.meta.url))?Effect.succeed("ready"):Effect.fail("retry")));
  return yield* gate();
 })));
`;
const records = new Map();
async function exercise(first, second, dir, reference, switched) {
  await mkdir(join(dir, "workflows"), { recursive: true });
  await mkdir(join(dir, "userdata"));
  await writeFile(join(dir, "workflows/pools.mjs"), source);
  await writeFile(join(dir, "userdata/settings.json"), '{"workflowsEnabled":true}');
  const ids = {};
  function record(label, data) {
    if (reference) records.set(label, data);
    else assert.deepEqual(data, records.get(label), label);
  }
  async function serve(binary, visit) {
    await withServer(
      binary,
      dir,
      async (db, _, auth) => {
        const token = await mcpClient(auth, "full-access");
        async function tool(args, ok = true) {
          const r = await outsideCall(auth.base, token, "t3_workflow", args);
          assert.equal(!r.isError, ok, JSON.stringify(r));
          return ok ? r.structuredContent : r.content[0].text;
        }
        const places = (key) =>
          db
            .prepare("SELECT pool,state FROM workflow_pool_places WHERE run_id=? ORDER BY seq")
            .all(ids[key])
            .map((p) => [p.pool, p.state]);
        async function start(key, workflow = "shared", size = 2) {
          ids[key] = (
            await tool({
              action: "start",
              workflow,
              idempotencyKey: key,
              input: { mode: key, size },
            })
          ).run.runId;
        }
        async function state(key, status, detail) {
          await until(
            () => {
              const row = db
                .prepare("SELECT status,detail FROM workflow_runs WHERE run_id=?")
                .get(ids[key]);
              if (status !== "paused") assert.notEqual(row?.status, "paused", row?.detail);
              return row?.status === status && (detail === undefined || row.detail === detail);
            },
            key + " " + status + " " + detail,
          );
        }
        async function view(label, key) {
          const { run, steps } = await tool({ action: "read", runId: ids[key] });
          record(label, [
            run.status,
            run.detail,
            run.result,
            steps.map((s) => [s.name, s.attempts, s.status, s.detail, s.ahead ?? null, s.result]),
            places(key),
          ]);
        }
        const finish = (key) =>
          tool({ action: "signal", runId: ids[key], wait: "finish", value: key });
        const cancel = (key) => tool({ action: "cancel", runId: ids[key], reason: "release" });
        try {
          await visit({ start, state, view, tool, finish, cancel, places });
        } catch (err) {
          console.error(
            binary,
            db.prepare("SELECT idempotency_key,status,detail FROM workflow_runs").all(),
            db.prepare("SELECT pool,name,state FROM workflow_pool_places").all(),
          );
          throw err;
        }
      },
      env,
    );
  }
  await serve(first, async ({ start, state, view, tool, finish, cancel, places }) => {
    if (!switched) {
      for (const key of ["a", "b"]) {
        await start(key);
        await state(key, "waiting", "finish");
      }
      for (const [key, size] of [
        ["lock", 1],
        ["later", 3],
        ["last", 3],
      ]) {
        await start(key, "shared", size);
        await state(key, "waiting", "queue workers");
        await view("queued " + key, key);
      }
      record(
        "pool signal rejected",
        await tool(
          { action: "signal", runId: ids.lock, wait: "@pool:workers", value: null },
          false,
        ),
      );
      await finish("a");
      await state("a", "completed");
      await view("one free", "later");
      await cancel("later");
      await state("later", "cancelled");
      await view("after removal", "last");
      await finish("b");
      await state("lock", "waiting", "finish");
      await view("exclusive", "lock");
      await cancel("lock");
      await state("last", "waiting", "finish");
      await finish("last");
      await state("last", "completed");
      await view("released", "last");
      await start("nested", "serial");
      await state("nested", "paused");
      await view("recursive lock", "nested");
      await cancel("nested");
    }
    await start("fragile", "serial");
    await state("fragile", "paused");
    await view("paused owner", "fragile");
    await start("busy", "serial");
    await state("busy", "waiting", "finish");
    await start("queued", "serial");
    await state("queued", "waiting", "queue serial");
    await writeFile(join(dir, "workflows/ready"), "go");
    await tool({ action: "resume", runId: ids.fragile });
    await state("fragile", "waiting", "queue serial");
    assert.deepEqual(places("fragile"), [
      ["serial", "returning"],
      ["second", "returning"],
    ]);
    await view("regaining", "fragile");
    await view("returner ahead", "queued");
  });
  await serve(second, async ({ state, view, finish, cancel }) => {
    await state("busy", "waiting", "finish");
    await cancel("busy");
    await state("fragile", "waiting", "finish");
    await view("resumed once", "fragile");
    await finish("fragile");
    await state("fragile", "completed");
    await view("resumed result", "fragile");
    await state("queued", "waiting", "finish");
    await finish("queued");
    await state("queued", "completed");
    await view("queued result", "queued");
  });
}
try {
  await exercise(official, official, join(root, "ref"), true, false);
  await exercise(go, go, join(root, "go"), false, false);
  await exercise(official, go, join(root, "to-go"), false, true);
  await exercise(go, official, join(root, "to-ref"), false, true);
  console.log(
    records.size + " workflow pool comparisons matched, including restarts in both directions",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
