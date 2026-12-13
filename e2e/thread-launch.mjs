// Launch through the release RPC and compare the resulting replies, events and receipts.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtemp, mkdir, realpath, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { withServer, firstFrame, until } from "./server-fixture.mjs";

const [official, go] = process.argv.slice(2);
const base = await realpath(
  await mkdtemp(path.join(os.tmpdir(), "t3-launch-")),
);
const root = path.join(base, "project"),
  linked = path.join(base, "linked"),
  other = path.join(base, "other");
async function exercise(binary, reference) {
  const observed = [],
    allocated = new Map();
  const normalize = (v) =>
    JSON.parse(
      JSON.stringify(v, (k, x) =>
        typeof x !== "string"
          ? x
          : (allocated.get(x) ??
            (/^\d{4}-\d\d-\d\dT[\d:.]+Z$/.test(x) ? "$TIME" : x)),
      ),
    );
  const check = (label, value) => {
    const v = normalize(value);
    if (reference)
      assert.deepEqual([label, v], reference[observed.length], label);
    observed.push([label, v]);
  };
  const git = (...a) =>
    execFileSync("git", ["-C", root, ...a], {
      stdio: "pipe",
      encoding: "utf8",
    }).trim();
  const template = {
    projectId: "p",
    title: "  An existing checkout  ",
    runtimeMode: "auto",
    interactionMode: "default",
    modelSelection: { instanceId: "codex", model: "example" },
    workspaceStrategy: { type: "root" },
  };
  let allocatedId;
  try {
    await mkdir(root, { recursive: true });
    await mkdir(other);
    git("init", "-b", "main");
    git(
      "-c",
      "user.name=a",
      "-c",
      "user.email=a@local",
      "commit",
      "--allow-empty",
      "-m",
      "base",
    );
    git("worktree", "add", "-b", "topic", linked);
    const request = (c, p) =>
      firstFrame(c, "orchestration.launchThread", { ...template, ...p });
    await withServer(binary, base, async (db, _, c) => {
      for (const [id, dir] of [
        ["p", root],
        ["q", other],
      ]) {
        const v = await firstFrame(c, "projects.mutate", {
          type: "project.create",
          commandId: "pc-" + id,
          projectId: id,
          title: "Project " + id,
          workspaceRoot: dir,
        });
        assert.equal(v._tag, "Success");
      }
      const success = async (label, p, allocatedName) => {
        const r = await request(c, p);
        assert.equal(r._tag, "Success", JSON.stringify(r));
        if (allocatedName) {
          assert.match(r.value.threadId, /^thread:project:p:[a-f0-9-]{36}$/);
          allocated.set(r.value.threadId, allocatedName);
        }
        check(label, [
          r.value.threadId,
          r.value.resumed,
          r.value.projection.thread,
          r.value.sequence ?? null,
        ]);
        return r.value;
      };
      const fail = async (label, p) => {
        const r = await request(c, p);
        assert.equal(r._tag, "Failure", label);
        check(label, r);
      };
      const records = async (label, cmd, wait = true) => {
        if (wait)
          await until(
            () =>
              db
                .prepare(
                  "select count(*) as n from orchestration_command_receipts where command_id=?",
                )
                .get(cmd + ":workspace").n,
            "workspace metadata",
          );
        const rr = db
          .prepare(
            "select command_id,aggregate_kind,aggregate_id,command_type,status,result_sequence,error from orchestration_command_receipts where command_id in (?,?) order by result_sequence,command_id",
          )
          .all(cmd, cmd + ":workspace");
        check(label + " receipts", rr);
        const ev = db
          .prepare(
            "select stream_id,stream_version,command_id,event_type,actor_kind,payload_json from orchestration_events where command_id in (?,?) order by sequence",
          )
          .all(cmd, cmd + ":workspace");
        check(
          label + " events",
          ev.map(({ payload_json, ...rest }) => ({
            ...rest,
            payload: JSON.parse(payload_json),
          })),
        );
      };
      const a = { commandId: "first" };
      const first = await success("root branch from Git", a, "$AUTO");
      allocatedId = first.threadId;
      await records("generated thread", a.commandId);
      await success("retry without client id", a);
      await records("no repeated writes", a.commandId);
      const e = {
        commandId: "existing",
        threadId: "named",
        creationSource: "mobile",
        workspaceStrategy: { type: "existing_worktree", worktreePath: linked },
      };
      await success("existing checkout infers branch", e);
      await records("existing", e.commandId);
      await success("changed strategy on replay", {
        ...e,
        workspaceStrategy: { type: "root", branch: "other" },
      });
      await records("binding persisted", e.commandId);
      const manual = {
        commandId: "manual",
        threadId: "s p/\u4e2d\u6587",
        workspaceStrategy: {
          type: "existing_worktree",
          worktreePath: linked,
          branch: "topic",
        },
      };
      await success("explicit branch and thread id", manual);
      await records("manual", manual.commandId);
      const change = {
        commandId: "claim",
        threadId: "named",
        reuseExistingThread: true,
        title: "ignored",
        workspaceStrategy: { type: "root", branch: "main" },
      };
      await success("reuse empty checkout thread", change);
      await records("empty draft rebound", change.commandId);
      await success("reuse replay", change);
      await fail("missing project", {
        commandId: "absent",
        projectId: "missing",
      });
      await fail("reuse without id", {
        commandId: "no-id",
        reuseExistingThread: true,
      });
      await fail("reuse unknown thread", {
        commandId: "no-thread",
        threadId: "unknown",
        reuseExistingThread: true,
      });
      await fail("reuse outside project", {
        ...change,
        commandId: "wrong",
        projectId: "q",
      });
      await fail("generated thread project changed", { ...a, projectId: "q" });
      await fail("id conflict", { ...e, threadId: "other-id" });
      await fail("duplicate thread", { ...e, commandId: "duplicate" });
      await fail("rejected command retry", { ...e, commandId: "duplicate" });
      await records("rejection", "duplicate", false);
      const scopes = db
        .prepare("select scopes from auth_sessions limit 1")
        .get().scopes;
      db.prepare("update auth_sessions set scopes=?").run(
        '["filesystem:read"]',
      );
      await fail("missing operate permission", { commandId: "denied" });
      await fail("decode before scope", { commandId: "denied", title: 42 });
      db.prepare("update auth_sessions set scopes=?").run(scopes);
      for (const [i, p] of [
        { commandId: " " },
        { title: " " },
        { modelSelection: { model: "x" } },
        { workspaceStrategy: { type: "existing_worktree" } },
        { workspaceStrategy: { type: "other" } },
      ].entries())
        await fail("bad launch " + i, { commandId: "invalid", ...p });
      await fail("disabled default provider", {
        commandId: "disabled-pi",
        modelSelection: { instanceId: "pi", model: "sample" },
      });
      const wt = (branch, baseRef = "main") => ({
        type: "worktree",
        baseRef,
        branch,
      });
      await success("plain folder uses root", {
        commandId: "plain-folder", projectId: "q", threadId: "plain-folder", workspaceStrategy: wt("new"),
      });
      await records("plain folder", "plain-folder");
      for (const [label, projectId, strategy] of [
        ["missing base", "p", wt("new", "missing")],
        ["existing branch", "p", wt("topic")],
        ["namespace conflict", "p", wt("topic/nested")],
        [
          "untracked repository",
          "p",
          { ...wt("new"), repositories: [{ path: other }] },
        ],
      ])
        await fail(label, {
          projectId,
          commandId: "preflight-" + label,
          workspaceStrategy: strategy,
        });
      const requestNew = {
        threadId: "new-worktree",
        commandId: "new-worktree",
        workspaceStrategy: wt("from-ui"),
      };
      const started = await request(c, requestNew);
      assert.equal(started._tag, "Success", JSON.stringify(started));
      check("worktree accepted", [
        started.value.threadId,
        started.value.resumed,
      ]);
      await records("created checkout", requestNew.commandId);
      const binding = (id) =>
        JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?",
            )
            .get(id).payload_json,
        );
      const bound = binding(requestNew.threadId);
      check("bound checkout branch", [
        bound.branch,
        bound.worktreePath,
        execFileSync(
          "git",
          ["-C", bound.worktreePath, "branch", "--show-current"],
          { encoding: "utf8" },
        ).trim(),
      ]);
      await success("worktree replay with conflicting branch", requestNew);
      for (const name of ["one", "two"]) {
        const dir = path.join(other, name);
        await mkdir(dir);
        execFileSync("git", ["-C", dir, "init", "-qb", "main"]);
        execFileSync("git", [
          "-C",
          dir,
          "-c",
          "user.name=Fixture",
          "-c",
          "user.email=t@local",
          "commit",
          "--allow-empty",
          "-qm",
          "init",
        ]);
      }
      const selected = path.join(other, "two");
      const multi = {
        projectId: "q",
        commandId: "multi",
        threadId: "multi",
        workspaceStrategy: {
          ...wt("subset"),
          repositories: [{ path: selected }, { path: selected }],
        },
      };
      assert.equal((await request(c, multi))._tag, "Success");
      await records("multi-repository binding", "multi");
      const m = binding("multi");
      const task = (
        await firstFrame(c, "workspace.taskFolder", {
          worktreePath: m.worktreePath,
        })
      ).value.taskFolder;
      check("explicit repository subset", task);
      assert.deepEqual(
        task.repositories.map((r) => r.repositoryPath),
        [selected],
      );
      await writeFile(
        path.join(root, "t3.json"),
        JSON.stringify({ worktreeLayout: { create: "mkdir local-only" } }),
      );
      const launchFirst = {
        commandId: "with-message",
        threadId: "with-message",
        workspaceStrategy: wt("blocked-by-approval"),
        initialMessage: {
          messageId: "first-message",
          text: "hello",
          attachments: [],
        },
      };
      // The unapproved layout stops before contacting a provider. Inspect the durable run after it settles.
      const failedMessage = await request(c, launchFirst);
      assert.equal(
        failedMessage._tag,
        "Success",
        JSON.stringify(failedMessage),
      );
      check("message command accepted once", [
        failedMessage.value.resumed,
        failedMessage.value.sequence,
      ]);
      await until(
        () =>
          db
            .prepare(
              "SELECT count(*) AS n FROM orchestration_command_receipts WHERE command_id='with-message:fail'",
            )
            .get().n,
        "preparation failure",
      );
      const replayMessage = await request(c, {
        ...launchFirst,
        initialMessage: {
          messageId: "retry-message",
          text: "different",
          attachments: [],
        },
      });
      assert.equal(replayMessage._tag, "Success");
      check("failed preparation replay", replayMessage);
      const history = db
        .prepare(
          "SELECT stream_version,event_type,command_id,event_id,correlation_id,actor_kind,metadata_json,payload_json FROM orchestration_events WHERE stream_id='with-message' ORDER BY sequence",
        )
        .all();
      for (const [
        i,
        { event_id, metadata_json, payload_json, ...fields },
      ] of history.entries()) {
        assert.match(event_id, /^event:[a-f\d-]{36}$/);
        check("preparation event " + i, {
          ...fields,
          metadata: JSON.parse(metadata_json),
          payload: JSON.parse(payload_json),
        });
      }
      const receipts = db
        .prepare(
          "SELECT command_type,command_id,result_sequence,status FROM orchestration_command_receipts WHERE aggregate_id='with-message' ORDER BY result_sequence",
        )
        .all();
      check("preparation receipts", receipts);
      for (const table of [
        "threads",
        "provider_threads",
        "runs",
        "run_attempts",
        "nodes",
        "messages",
        "turn_items",
      ]) {
        const persisted = db
          .prepare(
            "SELECT * FROM orchestration_v2_projection_" +
              table +
              " WHERE thread_id='with-message' ORDER BY rowid",
          )
          .all();
        check(
          "preparation stored " + table,
          persisted.map(({ payload_json, ...scalar }) => ({
            ...scalar,
            payload: JSON.parse(payload_json),
          })),
        );
      }
      db.exec(
        "CREATE TRIGGER fail_first_message BEFORE INSERT ON orchestration_v2_projection_messages WHEN NEW.thread_id='fault' BEGIN SELECT RAISE(ABORT,'cannot write first message'); END",
      );
      const fault = {
        ...launchFirst,
        threadId: "fault",
        commandId: "fault",
        initialMessage: {
          messageId: "fault-message",
          text: "retry me",
          attachments: [],
        },
      };
      const rejected = await request(c, fault);
      assert.equal(rejected._tag, "Failure");
      check("failed atomic launch is rejected", rejected);
      check(
        "failed initial transaction leaves no claim",
        [
          "orchestration_v2_projection_threads",
          "orchestration_events",
          "orchestration_command_receipts",
        ].map(
          (table, i) =>
            db
              .prepare(
                "SELECT count(*) AS n FROM " +
                  table +
                  " WHERE " +
                  ["thread_id", "stream_id", "aggregate_id"][i] +
                  "='fault'",
              )
              .get().n,
        ),
      );
      db.exec("DROP TRIGGER fail_first_message");
      const retryFault = await request(c, fault);
      assert.equal(retryFault._tag, "Success", JSON.stringify(retryFault));
      check("retry after storage repair", retryFault.value.resumed);
      await until(
        () =>
          db
            .prepare(
              "SELECT count(*) AS n FROM orchestration_command_receipts WHERE command_id='fault:fail'",
            )
            .get().n,
        "retried preparation",
      );
      await rm(path.join(root, "t3.json"));
      const both = await Promise.all(
        [0, 1].map(() =>
          request(c, {
            ...manual,
            commandId: "parallel",
            threadId: "parallel",
          }),
        ),
      );
      assert(both.every((x) => x._tag === "Success"));
      check(
        "one concurrent acceptance",
        both.map((x) => x.value.resumed).sort(),
      );
      await records("concurrent writes", "parallel");
    });
    await withServer(binary, base, async (db, _, c) => {
      const r = await request(c, { commandId: "first" });
      assert.equal(r.value.threadId, allocatedId);
      check("restart recovered id and receipt", [
        r.value.threadId,
        r.value.resumed,
        r.value.projection.thread,
      ]);
      check(
        "total after restart",
        db
          .prepare(
            "select count(*) as n from orchestration_v2_projection_threads",
          )
          .get().n,
      );
    });
    if (reference) assert.equal(observed.length, reference.length);
    return observed;
  } finally {
    await rm(base, { recursive: true, force: true });
  }
}
const r = await exercise(official);
await exercise(go, r);
console.log(r.length + " matching launch observations");
