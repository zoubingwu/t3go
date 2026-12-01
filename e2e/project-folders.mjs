// Compare the project picker, persisted folder grants, and live disk discovery.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  mkdir,
  mkdtemp,
  realpath,
  rename,
  rm,
  symlink,
  writeFile,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { firstFrame, until, withServer } from "./server-fixture.mjs";

async function exercise(binary, reference) {
  const base = await realpath(
    await mkdtemp(path.join(os.tmpdir(), "t3-folders-")),
  );
  const at = (...parts) => path.join(base, ...parts);
  const root = at("project");
  const folder = (name, where = at(name)) => ({ name, path: where });
  const dir = (p) => mkdir(p, { recursive: true });
  const write = (p, text) => writeFile(p, text);
  const records = [];
  function check(label, value) {
    const normalized = JSON.parse(
      JSON.stringify(value).replaceAll(base, "$BASE"),
    );
    if (reference)
      assert.deepEqual(normalized, reference[records.length]?.[1], label);
    records.push([label, normalized]);
  }
  let seq = 0;
  try {
    for (const repo of [
      "api",
      "wrapper/nested",
      "deep/group/repo",
      "modules/sub",
      ".hidden",
      "node_modules/pkg",
      "vendor/git",
    ]) {
      await dir(path.join(root, repo, ".git"));
    }
    for (const name of [
      "external/.git",
      "extra",
      "one",
      "two",
      "moved",
      "empty",
      "project/plain",
      "project/linked",
      "bulk",
    ])
      await dir(at(name));
    await write(path.join(root, "linked", ".git"), "gitdir: missing\n");
    await symlink(at("external"), path.join(root, "alias"));
    await symlink(path.join(root, "api"), path.join(root, "alias-api"));
    await write(at("file"), "plain");
    const ws = path.join(root, "a.code-workspace");
    const manifest = {
      folders: [
        { path: "../external", name: " External " },
        { path: "./plain" },
        { path: "./linked" },
        { path: "." },
        { path: ".." },
        { path: "does-not-exist" },
        { path: "../file" },
        { path: "api", name: " " + "x".repeat(127) + "😀ZZ" },
        { path: "modules/sub" },
        { path: "vendor/git" },
        {},
        { uri: "unused" },
      ],
    };
    await write(
      ws,
      "/* workspace */" + JSON.stringify(manifest).replace(/]}$/, "],}"),
    );
    await write(path.join(root, "b.code-workspace"), "{}");
    await write(
      path.join(root, ".gitmodules"),
      '[submodule "x"] path = "modules/"\\\nsub/// ; keep out\n',
    );
    await write(
      path.join(root, "t3.json"),
      '{"ignoreRepositories":["vendor"],}',
    );
    await withServer(binary, base, async (db, _, c) => {
      const rpc = (method, p) => firstFrame(c, method, p);
      const call = async (label, method, p, tag = "Success") => {
        const r = await rpc(method, p);
        assert.equal(r._tag, tag, JSON.stringify(r));
        check(label, r);
        return r.value;
      };
      const scan = (label, workspaceRoot, tag) =>
        call(label, "workspace.scanFolders", { workspaceRoot }, tag);
      const list = (label, id = "p", tag) =>
        call(label, "workspace.listFolders", { projectId: id }, tag);
      const mutate = (p) => rpc("projects.mutate", p);
      const command = (type, fields = {}, id = "p", cmd = String(++seq)) => ({
        type: "project." + type,
        commandId: cmd,
        projectId: id,
        ...fields,
      });
      const doMutate = async (label, p, tag = "Success") => {
        const r = await mutate(p);
        assert.equal(r._tag, tag, JSON.stringify(r));
        check(label, tag === "Success" ? r.value.trackedFolders : r);
        const row = db
          .prepare(
            "SELECT event_type,payload_json FROM orchestration_events WHERE command_id=?",
          )
          .get(p.commandId);
        const event = row && JSON.parse(row.payload_json);
        check(
          label + " event",
          row
            ? [
                row.event_type,
                event.trackedFolders ?? null,
                event.workspaceRoot ?? null,
              ]
            : null,
        );
        const receipt = db
          .prepare(
            "SELECT command_type,status FROM orchestration_command_receipts WHERE command_id=?",
          )
          .get(p.commandId);
        check(label + " receipt", receipt ?? null);
        return r.value;
      };
      const initial = await scan(
        "manifest, submodules, symlinks and depth",
        " ~/project ",
      );
      assert.equal(initial.folders[0].path, at("external"));
      assert.equal(
        initial.folders.find((f) => f.path === path.join(root, "api")).name
          .length,
        127,
      );
      assert(!initial.folders.some((f) => f.path.endsWith("modules/sub")));
      await write(ws, '{"folders":[{"path":null}]}');
      assert.equal(
        (await scan("invalid manifest ignores second file", root))
          .codeWorkspaceFile,
        null,
      );
      await write(ws, JSON.stringify(manifest));
      await scan("missing scan", at("absent"), "Failure");
      await scan("scan a file", at("file"), "Failure");
      await call("bad scan", "workspace.scanFolders", {}, "Failure");
      await call(
        "bad list",
        "workspace.listFolders",
        { projectId: "   " },
        "Failure",
      );
      await list("unknown project", "unknown", "Failure");
      await doMutate(
        "empty creation",
        command(
          "create",
          { title: "empty", workspaceRoot: at("empty") },
          "empty",
        ),
      );
      const created = await doMutate(
        "creation discovers only owned repos",
        command("create", {
          title: "P",
          workspaceRoot: root,
          trackedFolders: [folder("extra")],
        }),
      );
      assert.deepEqual(
        created.trackedFolders.filter((f) => !f.discovered),
        [folder("extra")],
      );
      assert(
        !created.trackedFolders.some((f) =>
          ["external", "alias", "git", "linked"].includes(
            path.basename(f.path),
          ),
        ),
      );
      await list("fresh live list");
      const original = db
        .prepare(
          "SELECT tracked_folders_json FROM projection_projects WHERE project_id='p'",
        )
        .get().tracked_folders_json;
      const replaceStored = db.prepare(
        "UPDATE projection_projects SET tracked_folders_json=? WHERE project_id='p'",
      );
      for (const [label, value] of [
        ["bad JSON", "{"],
        ["bad array", "{}"],
        ["bad stored folder", "[null]"],
      ]) {
        replaceStored.run(value);
        await list(label, "p", "Failure");
        await call(
          "layout with " + label,
          "workspace.layoutCommands",
          { projectId: "p" },
          "Failure",
        );
      }
      replaceStored.run(original);
      await list("repaired project projection");

      for (const [label, f] of [
        ["relative", folder("x", "relative")],
        ["parent", folder("x", base)],
        ["own", folder("x", root)],
        ["missing", folder("absent")],
        ["regular file", folder("file")],
      ]) {
        await doMutate(
          label,
          command("update", { trackFolders: [f] }),
          "Failure",
        );
      }
      await doMutate(
        "duplicate additions",
        command("update", { trackFolders: [folder("one"), folder("one")] }),
        "Failure",
      );
      await doMutate(
        "bad shape",
        command("update", { trackFolders: [{}] }),
        "Failure",
      );
      await doMutate(
        "over input limit",
        command("update", { trackFolders: Array(129).fill(folder("one")) }),
        "Failure",
      );
      const response = await fetch(c.base + "/api/projects/mutate", {
        method: "POST",
        headers: { cookie: c.cookie, "content-type": "application/json" },
        body: JSON.stringify(
          command("update", { trackFolders: [folder("absent")] }),
        ),
      });
      const err = await response.json();
      assert.match(err.traceId, /^[a-f0-9]{32}$/);
      delete err.traceId;
      check("invalid HTTP folder", [response.status, err]);
      await doMutate(
        "replace including normalized path",
        command("update", {
          trackedFolders: [
            folder("Renamed", at("extra") + "/./"),
            folder("External", at("external")),
            folder("Custom", path.join(root, "api")),
          ],
        }),
      );
      const once = command("update", { trackFolders: [folder("one")] });
      await doMutate("incremental", once);
      await doMutate("replay", once);
      await doMutate(
        "existing tracked path",
        command("update", {
          trackFolders: [folder("ignored label", at("one"))],
        }),
      );
      await doMutate(
        "untrack and re-add",
        command("update", {
          trackFolders: [folder("new label", at("one"))],
          untrackFolders: [at("one")],
        }),
      );
      await rename(at("extra"), at("extra.off"));
      await doMutate(
        "missing tracked path preserved",
        command("update", { untrackFolders: [at("one")] }),
      );
      assert.equal(
        (await list("missing state")).folders.find(
          (f) => f.path === at("extra"),
        ).state,
        "missing",
      );
      await doMutate(
        "reject move under tracked path",
        command("update", { workspaceRoot: at("external") }),
        "Failure",
      );
      await doMutate(
        "same root, empty edits",
        command("update", {
          workspaceRoot: root + "/.",
          trackFolders: [],
          untrackFolders: [],
        }),
      );
      await doMutate("move", command("update", { workspaceRoot: at("moved") }));
      await doMutate(
        "clear explicit",
        command("update", { trackedFolders: [] }),
      );
      const [a, b] = await Promise.all(
        ["one", "two"].map((n) =>
          mutate(command("update", { trackFolders: [folder(n)] })),
        ),
      );
      check("concurrent edits", [a._tag, b._tag]);
      const both = (
        await rpc("workspace.listFolders", { projectId: "p" })
      ).value.folders.sort((a, b) => a.name.localeCompare(b.name));
      assert.deepEqual(
        both.map((f) => f.name),
        ["one", "two"],
      );
      check("merged", both);
      // Release scheduling can choose either commit order. Restore a fixed order for subsequent observations.
      await doMutate(
        "replace after concurrency",
        command("update", { trackedFolders: [folder("one"), folder("two")] }),
      );
      const listCap = Array.from(
        { length: 130 },
        (_, i) => "r" + String(i).padStart(3, "0"),
      );
      for (const n of listCap) await dir(at("bulk", n, ".git"));
      assert.equal((await scan("scan cap", at("bulk"))).folders.length, 128);
      const capped = await doMutate(
        "explicit entry has priority over discovered cap",
        command(
          "create",
          {
            workspaceRoot: at("bulk"),
            title: "bulk",
            trackedFolders: [folder("one")],
          },
          "bulk",
        ),
      );
      assert.equal(capped.trackedFolders.length, 128);
      assert.equal(capped.trackedFolders.at(-1).name, "one");
      await write(at("bulk", "t3.json"), '{"ignoreRepositories":["."]}');
      assert.equal(
        (await list("ignore whole project", "bulk")).folders.length,
        1,
      );
      await write(
        at("bulk", "t3.json"),
        '{"defaultThreadEnvMode":false,"ignoreRepositories":["."]}',
      );
      assert.equal(
        (await list("invalid t3.json ignored", "bulk")).folders.length,
        128,
      );
      const old = db.prepare("SELECT scopes FROM auth_sessions").get().scopes;
      db.prepare("UPDATE auth_sessions SET scopes=?").run(
        '["orchestration:operate"]',
      );
      await scan("scan permissions", root, "Failure");
      await list("list permissions", "p", "Failure");
      await call(
        "schema before authorization",
        "workspace.scanFolders",
        { workspaceRoot: null },
        "Failure",
      );
      db.prepare("UPDATE auth_sessions SET scopes=?").run(
        '["filesystem:read"]',
      );
      const fail = await mutate(command("update", { trackFolders: [] }));
      check("mutation permissions", fail);
      assert.equal(fail._tag, "Failure");
      db.prepare("UPDATE auth_sessions SET scopes=?").run(old);
      const repo = at("bare-layout");
      const metadata = path.join(repo, "metadata");
      const git = (...args) =>
        execFileSync("git", args, {
          stdio: "pipe",
          env: {
            ...process.env,
            HOME: base,
            GIT_CONFIG_NOSYSTEM: "1",
            GIT_CONFIG_GLOBAL: at("unused"),
          },
        });
      git("init", "--bare", metadata);
      git(
        "--git-dir=" + metadata,
        "-c",
        "user.name=T",
        "-c",
        "user.email=t@local",
        "worktree",
        "add",
        "--orphan",
        "-b",
        "main",
        path.join(repo, "main"),
      );
      await write(path.join(repo, ".git"), "gitdir: metadata\n");
      await doMutate(
        "refuse worktree container",
        command(
          "create",
          { workspaceRoot: repo, title: "container" },
          "container",
        ),
        "Failure",
      );
      await doMutate(
        "refuse rehome into container",
        command("update", { workspaceRoot: repo }),
        "Failure",
      );
    });
    await dir(at("moved", "new", ".git"));
    await withServer(binary, base, async (db, get, c) => {
      const read = async (method, p) => (await firstFrame(c, method, p)).value;
      const live = await read("workspace.listFolders", { projectId: "p" });
      check("live after restart", live);
      assert.equal(live.folders[0].name, "new");
      await get("/api/projects");
      const stored = await until(() => {
        const raw = db
          .prepare(
            "SELECT tracked_folders_json FROM projection_projects WHERE project_id='p'",
          )
          .get();
        const f = JSON.parse(raw.tracked_folders_json);
        return f.some((x) => x.name === "new") && f;
      }, "snapshot persists discovery");
      check("discovered persisted after restart", stored);
      const sync = db
        .prepare(
          "SELECT payload_json FROM orchestration_events WHERE command_id LIKE 'project-folders:p:%' ORDER BY sequence DESC LIMIT 1",
        )
        .get();
      check(
        "discovery event after restart",
        JSON.parse(sync.payload_json).trackedFolders,
      );
    });
    if (reference) assert.equal(records.length, reference.length);
    return records;
  } finally {
    await rm(base, { recursive: true, force: true });
  }
}
const [official, go] = process.argv.slice(2);
const ref = await exercise(official);
await exercise(go, ref);
console.log(ref.length + " matching project folder observations");
