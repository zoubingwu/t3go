// Paired browser RPCs against live servers and task-folder records from the pinned schema.
import assert from "node:assert/strict";
import {
  mkdtemp,
  mkdir,
  realpath,
  rm,
  symlink,
  writeFile,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { firstFrame, withServer } from "./server-fixture.mjs";

async function exercise(binary, reference) {
  const base = await realpath(
    await mkdtemp(path.join(os.tmpdir(), "t3-layout-")),
  );
  const at = (...p) => path.join(base, ...p);
  const observations = [];
  const check = (name, v) => {
    const normalized = JSON.parse(JSON.stringify(v).replaceAll(base, "$BASE"));
    if (reference)
      assert.deepEqual(
        [name, normalized],
        reference[observations.length],
        name,
      );
    observations.push([name, normalized]);
  };
  const read = "workspace.layoutCommands",
    approve = "workspace.approveLayoutCommands",
    task = "workspace.taskFolder";
  const id = { projectId: "p" },
    create = "echo \u672c\u5730",
    remove = "echo remove";
  const rules = (a, b) => [
    { kind: "create", command: a },
    { kind: "remove", command: b },
  ];
  const file = (layout, more = {}) =>
    writeFile(
      at("p", "t3.json"),
      JSON.stringify({ worktreeLayout: layout, ...more }),
    );
  try {
    for (const p of ["p", "actual/sub"])
      await mkdir(at(p), { recursive: true });
    await symlink(at("actual"), at("alias"));
    await withServer(binary, base, async (db, _, c) => {
      const run = async (label, m, p, expect = "Success") => {
        const r = await firstFrame(c, m, p);
        assert.equal(r._tag, expect, label + " " + JSON.stringify(r));
        check(label, r);
        return r.value;
      };
      const state = (label) =>
        check(
          label,
          db
            .prepare(
              "SELECT project_id,kind,command_hash FROM layout_command_approvals ORDER BY project_id,kind",
            )
            .all(),
        );
      const save = (label, approvals, p = id, expect) =>
        run(label, approve, { ...p, approvals }, expect);
      const opened = await firstFrame(c, "projects.mutate", {
        ...id,
        type: "project.create",
        commandId: "create",
        title: "p",
        workspaceRoot: at("p"),
      });
      assert.equal(opened._tag, "Success");
      await run("no manifest", read, id);
      await run("unknown", read, { projectId: "missing" }, "Failure");
      await writeFile(
        at("p", "t3.json"),
        '{"worktreeLayout":{"create":"  echo \u672c\u5730 ","remove":"echo remove",},// comment\n}',
      );
      await run("trimmed commands", read, id);
      await run("read ignores approvals", read, {
        ...id,
        approvals: rules(create, remove),
      });
      state("read is side effect free");
      assert(
        (await save("approve", rules(create, remove))).commands.every(
          (x) => x.approved,
        ),
      );
      state("two hashes");
      await file({ create: create + ".", remove });
      await run("command changed", read, id);
      await save("approval text from old UI", rules(create, remove));
      state("old text digest");
      await file({ create, remove });
      await run("restored command", read, id);
      await save("withdraw create", [{ kind: "create", command: null }]);
      state("withdrawn");
      await save("duplicates last wins", [
        { kind: "create", command: create },
        { kind: "create", command: " echo \u672c\u5730 " },
      ]);
      state("exact UTF-8");
      await save("empty text and empty batch", [
        { kind: "remove", command: "" },
      ]);
      await save("empty list", []);
      await file({ create, remove }, { defaultThreadEnvMode: "invalid" });
      await run("invalid unrelated manifest field", read, id);
      await file({ create, remove });
      await save(
        "unknown project writes before read",
        [{ kind: "create", command: create }],
        { projectId: "missing" },
        "Failure",
      );
      state("unknown project storage");
      const scopes = db
        .prepare("SELECT scopes FROM auth_sessions")
        .get().scopes;
      const grant = (x) =>
        db.prepare("UPDATE auth_sessions SET scopes=?").run(JSON.stringify(x));
      grant(["filesystem:read"]);
      await run("read only can read", read, id);
      await save(
        "read only cannot approve",
        rules(create, remove),
        id,
        "Failure",
      );
      state("denied persisted");
      grant(["terminal:operate"]);
      await run("no read permission", read, id, "Failure");
      await save("terminal permission can approve", rules(create, remove));
      state("approved by terminal operator");
      for (const [i, p] of [
        {},
        { ...id },
        { ...id, approvals: [null] },
        { ...id, approvals: [{ kind: "other", command: null }] },
        { ...id, approvals: [{ kind: "create" }] },
        { ...id, approvals: [{ kind: "create", command: "x".repeat(4097) }] },
      ].entries())
        await run("malformed approval " + i, approve, p, "Failure");
      await run(
        "task requires filesystem read",
        task,
        { worktreePath: at("actual") },
        "Failure",
      );
      db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
      db.exec(
        "CREATE TRIGGER fail_remove BEFORE INSERT ON layout_command_approvals WHEN NEW.kind='remove' BEGIN SELECT RAISE(ABORT,'blocked'); END;",
      );
      await save(
        "second write failure",
        rules("first survived", "fails"),
        id,
        "Failure",
      );
      state("first update persisted");
      db.exec("DROP TRIGGER fail_remove");
      await save("retry after SQL failure", rules(create, remove));
      state("retried");
      await save("clear for concurrent approval", rules(null, null));
      const both = await Promise.all(
        rules(create, remove).map((a) =>
          firstFrame(c, approve, { ...id, approvals: [a] }),
        ),
      );
      assert(both.every((r) => r._tag === "Success"));
      state("concurrent separate kinds");
      assert(
        (
          await run("both concurrent approvals visible", read, id)
        ).commands.every((x) => x.approved),
      );
      await file({ create: "x".repeat(4096), remove });
      await save("longest command", [
        { kind: "create", command: "x".repeat(4096) },
      ]);
      await file({ create: " ".repeat(4096) + "x", remove });
      await run("encoded command too long", read, id);
      await file({ create, remove });
      const insert = db.prepare(
        "INSERT INTO task_folders(root,real_root,project_id,project_root,anchor,project_path,project_is_worktree,repositories_json,created_at) VALUES(?,?,?,?,?,?,?,?,?)",
      );
      insert.run(
        at("alias"),
        at("actual"),
        "p",
        at("p"),
        base,
        at("alias/p"),
        1,
        JSON.stringify([
          {
            repositoryPath: at("repo"),
            worktreePath: at("alias/repo"),
            name: "Repo",
            future: "absent",
          },
        ]),
        new Date().toISOString(),
      );
      insert.run(
        at("alias/sub"),
        at("actual/sub"),
        "p",
        at("p"),
        base,
        at("alias/sub/p"),
        0,
        "[]",
        new Date().toISOString(),
      );
      const find = (label, p, tag) =>
        run(label, task, { worktreePath: p }, tag);
      await find("relative", "relative");
      await find("unregistered", at("another"));
      await find("root", at("actual"));
      await find("alias", at("alias"));
      await find("nearest nested", at("alias/sub/missing/child"));
      await find("real nested", at("actual/sub/missing"));
      await find("prefix sibling", at("actual-more"));
      const corrupt = (str) =>
        db
          .prepare("UPDATE task_folders SET repositories_json=? WHERE root=?")
          .run(str, at("alias/sub"));
      corrupt("{");
      await find("invalid stored JSON", at("actual/sub"), "Failure");
      corrupt('[{"path":"invalid"}]');
      await find("invalid stored repository", at("actual/sub"), "Failure");
      corrupt("[]");
      await find("repaired row", at("actual/sub"));
      db.prepare(
        "UPDATE task_folders SET project_is_worktree=3 WHERE root=?",
      ).run(at("alias/sub"));
      await find("invalid stored bit", at("actual/sub"), "Failure");
      db.prepare(
        "UPDATE task_folders SET project_is_worktree=0 WHERE root=?",
      ).run(at("alias/sub"));
      await save("final create hash", [{ kind: "create", command: create }]);
    });
    await withServer(binary, base, async (db, _, c) => {
      check("restart commands", await firstFrame(c, read, id));
      check(
        "restart task folder",
        await firstFrame(c, task, { worktreePath: at("actual/sub/new") }),
      );
      check(
        "restart hash count",
        db.prepare("SELECT count(*) AS n FROM layout_command_approvals").get(),
      );
    });
    assert(!reference || observations.length === reference.length);
    return observations;
  } finally {
    await rm(base, { recursive: true, force: true });
  }
}
const [official, go] = process.argv.slice(2);
const ref = await exercise(official);
await exercise(go, ref);
console.log(
  ref.length + " matching layout approval and task folder observations",
);
