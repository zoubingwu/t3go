// Compare the workflow editor through a paired socket, including external edits and restart.
import assert from "node:assert/strict";
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import os from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

const binaries = process.argv.slice(2);
assert.equal(binaries.length, 2);
const root = mkdtempSync(path.join(os.tmpdir(), "t3go-definitions-"));
const bin = path.join(root, "bin");
mkdirSync(bin);
symlinkSync(process.execPath, path.join(bin, "node"));
const code =
  'import { prefix } from "./.helper.mjs";\nconst v: number = 2;\nexport default T3.workflow(prefix + "-review", { version: v, payload: Schema.Struct({ id: Schema.String }), asks: { approve: "Approve review?" }, triggers: [T3.webhook("review")] }, () => Effect.void);\n';
const name = "review.mts";
async function scenario(binary, dir) {
  mkdirSync(dir);
  const folder = path.join(dir, "workflows");
  const samples = [];
  const record = (label, value) => samples.push([label, value]);
  const env = { PATH: bin + path.delimiter + process.env.PATH };
  async function stage(visit, override = {}) {
    await withServer(
      path.resolve(binary),
      dir,
      async (db, _get, session) => {
        const rpc = await connect(session);
        const call = async (tag, p = {}) => {
          const frame = await rpc.call("workflows." + tag + "Definition", p);
          assert.equal(frame._tag, "Success", JSON.stringify(frame));
          return frame.value;
        };
        async function readWhen(check) {
          for (let n = 0; n < 100; n++) {
            const v = await call("get");
            if (check(v)) return v;
            await delay(100);
          }
          assert.fail("workflow catalog did not settle");
        }
        try {
          await visit({ call, readWhen, db, session, rpc });
        } finally {
          rpc.close();
        }
      },
      { ...env, ...override },
    );
  }
  await stage(async ({ call, db, session }) => {
    record("off read", await call("get"));
    record("off snapshot", await firstFrame(session, "workflows.subscribe", {}));
    record("off about", await firstFrame(session, "workflows.about", { subject: "go" }));
    record("off run", await firstFrame(session, "workflows.get", { runId: "fixture" }));
    record("off counts", await firstFrame(session, "workflows.counts", {}));
    record("off write", await call("save", { name, source: code }));
    record("off delete", await call("delete", { name }));
    assert.equal(existsSync(folder), false);
    const saved = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
    db.prepare("UPDATE auth_sessions SET scopes=?").run("[]");
    for (const [tag, p] of [
      ["get", {}],
      ["save", { name, source: code }],
      ["delete", { name }],
    ]) {
      const denied = await firstFrame(session, "workflows." + tag + "Definition", p);
      assert.equal(denied._tag, "Failure");
      record("deny " + tag, denied);
    }
    record("denied snapshot", await firstFrame(session, "workflows.subscribe", {}));
    record("denied about", await firstFrame(session, "workflows.about", { subject: "go" }));
    record("denied run", await firstFrame(session, "workflows.get", { runId: "fixture" }));
    record("denied counts", await firstFrame(session, "workflows.counts", {}));
    db.prepare("UPDATE auth_sessions SET scopes=?").run(saved);
  });
  const settings = path.join(dir, "userdata/settings.json");
  const config = existsSync(settings) ? JSON.parse(readFileSync(settings)) : {};
  config.workflowsEnabled = true;
  writeFileSync(settings, JSON.stringify(config));
  mkdirSync(folder, { recursive: true });
  writeFileSync(path.join(folder, ".helper.mjs"), 'export const prefix="pr";');
  await stage(async ({ call, readWhen, db, session, rpc }) => {
    record("empty", await call("get"));
    record("invalid name", await call("save", { name: "../escape.ts", source: code }));
    record("missing", await call("delete", { name: "absent.ts" }));
    const saved = await call("save", { name, source: code });
    assert.equal(saved.changed, true, JSON.stringify(saved));
    record("save", saved);
    const catalog = await call("get");
    assert.deepEqual(catalog.files[0].workflows, ["pr-review@2"]);
    record("catalog", catalog);
    record("same", await call("save", { name, source: code }));
    for (const [tag, p] of [
      ["save", { name }],
      ["delete", { name: 12 }],
    ]) {
      const malformed = await firstFrame(session, "workflows." + tag + "Definition", p);
      assert.equal(malformed._tag, "Failure");
      record("malformed " + tag, malformed);
    }
    db.prepare(
      "INSERT INTO workflow_runs (run_id,workflow,version,engine_tag,idempotency_key,title,status,started_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?)",
    ).run(
      "fixture",
      "pr-review",
      2,
      "pr-review@2",
      "fixture",
      "Check",
      "paused",
      "2026-01-01",
      "2026-01-01",
    );
    db.prepare(
      "INSERT INTO workflow_waits (run_id,name,workflow,token,schema_json,request_json,opened_at) VALUES ('fixture','approve','pr-review','token','{}','{}','2026-01-01')",
    ).run();
    const counts = rpc.stream("workflows.counts", {});
    const initial = await until(() => counts.list[0], "run and question counts");
    assert.deepEqual(initial, { needsYou: 2, active: 1, total: 1 });
    record("paused and question", initial);
    db.exec("DELETE FROM workflow_waits WHERE run_id='fixture'");
    db.exec(`UPDATE workflow_runs SET pauses=1, updated_at='2099-02-01T00:00:00.000Z',
      tags_json='["review"]',subject_json='{"kind":"repo","key":"go","address":{},"title":"Go","url":null}'
      WHERE run_id='fixture';
      INSERT INTO workflow_steps (run_id,name,kind,status,started_at,attempts,thread_id,environment_id,result_json,said)
        VALUES ('fixture','report','agent','completed','2026-01-01',2,'thread','linked','{"ok":true}','ready'),
        ('fixture','take','queue','running','2026-01-02',1,NULL,NULL,NULL,NULL);
      INSERT INTO workflow_pool_places(pool,size,run_id,name,state) VALUES
        ('workers',1,'earlier','take','queued'),('workers',1,'fixture','take','queued'),('workers',1,'return','take','returning');
      INSERT INTO workflow_run_references (run_id,kind,key,address_json,title,state,steps_json,origin,noted_at)
        VALUES ('fixture','repo','go','{"id":1}','Go','open','["report"]','step','2026-01-01');`);
    const issue = {
      projectId: "work",
      tracker: "github",
      host: "github.com",
      scope: "Owner/Repo",
      key: "7",
    };
    const pr = { projectId: "work", host: "github.com", repository: "Owner/Repo", number: 9 };
    const url = "https://github.com/Owner/Repo/issues/7";
    db.prepare(
      "UPDATE workflow_runs SET subject_kind='issue',subject_url=?, subject_key=? WHERE run_id='fixture'",
    ).run(url, JSON.stringify(["github", "github.com", "owner/repo", "7"]));
    db.exec(`INSERT INTO workflow_waits (run_id,name,workflow,token,schema_json,request_json,opened_at)
      VALUES ('fixture','approve','pr-review','token','{}','{"kind":"review","choices":["ok"]}','2026-01-01'),
        ('elsewhere','another','else','token','{}','{}','2026-01-02');
      INSERT INTO workflow_runs(run_id,workflow,version,engine_tag,idempotency_key,title,status,started_at,updated_at,ended_at,subject_kind,subject_key)
      VALUES ('pull','review',1,'review@1','pull','PR','completed','2026-03-03','2026-03-03','2026-03-03','pullRequest','["github.com","owner/repo",9]')`);
    const listing = rpc.stream("workflows.subscribe", { changes: true });
    const initialList = await until(() => listing.list[0], "workflow snapshot");
    assert.equal(initialList.workflows[0].name, "pr-review");
    record("initial list", initialList);
    record("whole list", await firstFrame(session, "workflows.subscribe", {}));
    record("malformed listing", await rpc.call("workflows.subscribe", { changes: 99 }));
    for (const [label, p, expected] of [
      ["url", { subject: url }, ["fixture"]],
      ["issue", { subject: "alias", issue }, ["fixture"]],
      ["deduplicate", { subject: url, issue }, ["fixture"]],
      ["union", { subject: url, pullRequest: pr }, ["pull", "fixture"]],
      ["issue precedence", { subject: "alias", issue, pullRequest: pr }, ["fixture"]],
      ["bare subject", { subject: "missing" }, []],
    ]) {
      const about = await rpc.call("workflows.about", p);
      assert.equal(about._tag, "Success", JSON.stringify(about));
      assert.deepEqual(
        about.value.runs.map((r) => r.runId),
        expected,
      );
      record("about " + label, about);
    }
    record(
      "invalid about",
      await rpc.call("workflows.about", {
        subject: "bad",
        pullRequest: { repository: "r", number: 0 },
      }),
    );
    db.exec("DELETE FROM workflow_waits; DELETE FROM workflow_runs WHERE run_id='pull'");
    db.exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1004)
      INSERT INTO workflow_runs(run_id,workflow,version,engine_tag,idempotency_key,title,status,started_at,updated_at,ended_at,subject_url)
      SELECT printf('s%04d',i),'sort',1,'sort@1',printf('s%04d',i),'Sort',iif(i%2=0,'completed','skipped'),
        printf('2099-%04d',i/7),'2026','2026','many' FROM n`);
    const page = await rpc.call("workflows.about", { subject: "many" });
    assert.equal(page.value.runs.length, 500);
    record(
      "bounded about order",
      page.value.runs.map((r) => r.runId),
    );
    const bounded = await firstFrame(session, "workflows.subscribe", { changes: true });
    record(
      "bounded listing order",
      bounded.runs.map((r) => r.runId),
    );
    assert.equal(bounded.runs.length, 1001);
    db.exec("DELETE FROM workflow_runs WHERE workflow='sort'");
    const detail = await rpc.call("workflows.get", { runId: "fixture" });
    assert.equal(detail._tag, "Success", JSON.stringify(detail));
    assert.equal(detail.value.run.resumesAt, "2099-02-01T00:05:00.000Z");
    assert.equal(detail.value.steps[1].ahead, 2);
    record("run with steps and references", detail);
    db.exec("UPDATE workflow_runs SET held=1 WHERE run_id='fixture'");
    record("held run", await rpc.call("workflows.get", { runId: "fixture" }));
    db.exec("UPDATE workflow_runs SET engine_tag='old@1' WHERE run_id='fixture'");
    record("retired run", await rpc.call("workflows.get", { runId: "fixture" }));
    record("missing run", await rpc.call("workflows.get", { runId: "unknown" }));
    record("malformed run", await rpc.call("workflows.get", { runId: 123 }));
    const held = await call("delete", { name });
    assert.equal(held.changed, false);
    record("held version", held);
    record("held replacement", await call("save", { name, source: "export default [];" }));
    db.prepare("DELETE FROM workflow_runs WHERE run_id='fixture'").run();
    const clash = await call("save", { name: "second.mts", source: code });
    assert.equal(clash.changed, false);
    record("duplicate", clash);
    const invalid = await call("save", { name, source: "export default 42;" });
    assert.equal(invalid.changed, false);
    record("invalid export", invalid);
    record(
      "throws",
      await call("save", {
        name,
        source: '\nthrow new Error("stop", {cause:new Error("detail")});',
      }),
    );
    assert.equal(readFileSync(path.join(folder, name), "utf8"), code);
    writeFileSync(path.join(folder, name), 'throw new Error("external edit")');
    const broken = await readWhen((c) => c.problem && c.files[0]?.problems.length);
    assert.deepEqual(broken.files[0].workflows, ["pr-review@2"]);
    record("last good", broken);
    const refreshed = await until(
      () => counts.list.find((v) => v.total === 0),
      "counts after reload",
    );
    record("counts after reload", refreshed);
    record(
      "reloaded listing",
      await until(
        () => listing.list.find((v) => v.definition?.problem?.includes("external edit")),
        "list after reload",
      ),
    );
    listing.stop();
    await until(() => listing.exit(), "list subscription interrupt");
    assert.equal(listing.exit()._tag, "Failure");
    counts.stop();
    await until(() => counts.exit(), "count subscription interrupt");
    assert.equal(counts.exit()._tag, "Failure");
    writeFileSync(path.join(folder, name), code);
    record("restored", await readWhen((c) => c.problem === null));
    writeFileSync(path.join(folder, "bad name.ts"), code);
    record("invalid filename", await readWhen((c) => c.problem && c.problems.length > 0));
    for (const enabled of [false, true]) {
      const setting = await rpc.call("server.updateSettings", {
        patch: { workflowsEnabled: enabled },
      });
      assert.equal(setting._tag, "Success");
      record(
        "live switch " + enabled,
        await readWhen((c) => (enabled ? c.files.length === 1 : c.files.length === 0)),
      );
    }
  });
  await stage(async ({ call, db }) => {
    record("restart", await call("get"));
    record("delete", await call("delete", { name }));
    record("deleted", await call("get"));
    db.exec(
      "INSERT INTO workflow_runs (run_id,workflow,version,engine_tag,idempotency_key,title,status,started_at,updated_at,ended_at) VALUES ('ended','pr-review',2,'pr-review@2','ended','End','completed','2026-01-01','2026-01-01','2026-01-01')",
    );
  });
  await stage(
    async ({ call, session }) => {
      const historical = await firstFrame(session, "workflows.counts", {});
      assert.deepEqual(historical, { needsYou: 0, active: 0, total: 1 });
      record("historical counts", historical);
      record("historical listing", await firstFrame(session, "workflows.subscribe", {}));
      record("ended run", await firstFrame(session, "workflows.get", { runId: "ended" }));
      record("single read", await call("get"));
      record("single save", await call("save", { name, source: code }));
      record("single other", await call("save", { name: "other.mts", source: code }));
      record("single delete", await call("delete", { name }));
      record("single final", await call("get"));
    },
    { T3CODE_WORKFLOWS: path.join(folder, name) },
  );
  return JSON.parse(JSON.stringify(samples).replaceAll(dir, "<home>"));
}
try {
  const official = await scenario(binaries[0], path.join(root, "reference"));
  const go = await scenario(binaries[1], path.join(root, "candidate"));
  for (let i = 0; i < official.length; i++) assert.deepEqual(go[i], official[i], official[i][0]);
  console.log(official.length + " workflow definition results matched");
} finally {
  rmSync(root, { recursive: true, force: true });
}
