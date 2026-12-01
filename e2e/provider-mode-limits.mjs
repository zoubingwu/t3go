// Compare the settings the shipped server exposes to a paired client.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, writeFile, rm, realpath } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, firstFrame, withServer } from "./server-fixture.mjs";
import { at, thread } from "./thread-fixture.mjs";
const method = "server.getProviderRuntimeModeLimits";
const tmp = await realpath(
  await mkdtemp(path.join(os.tmpdir(), "t3-mode-limits-")),
);
async function exercise(binary) {
  const home = path.join(tmp, "server"),
    cwd = path.join(tmp, "project"),
    custom = path.join(tmp, "custom"),
    user = path.join(home, ".claude");
  const observed = {};
  async function write(file, value) {
    await mkdir(path.dirname(file), { recursive: true });
    await writeFile(
      file,
      typeof value === "string" ? value : JSON.stringify(value),
    );
  }
  try {
    await mkdir(cwd, { recursive: true });
    await mkdir(user, { recursive: true });
    const cfg = (config, extra = {}) => ({
      driver: "claudeAgent",
      enabled: true,
      config,
      ...extra,
    });
    await write(path.join(home, "userdata/settings.json"), {
      providerInstances: {
        custom: cfg({ homePath: custom }),
        inline: cfg({
          homePath: custom,
          launchArgs: `--settings '{"disableAutoMode":"disable"}'`,
        }),
        argument: cfg({
          homePath: custom,
          launchArgs: '--settings "./a file.json"',
        }),
        last: cfg({
          homePath: custom,
          launchArgs: `--settings missing --settings='{"permissions":{"disableAutoMode":"disable"}}'`,
        }),
        missinglast: cfg({
          homePath: custom,
          launchArgs: `--settings "./a file.json" --settings missing`,
        }),
        escaped: cfg({
          homePath: custom,
          launchArgs: String.raw`--settings ./a\ file.json`,
        }),
        commented: cfg({
          homePath: custom,
          launchArgs: `--settings '{/* local */"disableAutoMode":"disable",}'`,
        }),
        after: cfg({
          homePath: custom,
          launchArgs: `-- --settings '{"disableAutoMode":"disable"}'`,
        }),
        swallowed: cfg({
          homePath: custom,
          launchArgs: `--append-system-prompt --settings '{"disableAutoMode":"disable"}'`,
        }),
        bad: cfg({ homePath: custom, launchArgs: "--settings" }),
        off: cfg({ homePath: custom }, { enabled: false }),
        tildehome: cfg(
          {},
          {
            environment: [{ name: "CLAUDE_CONFIG_DIR", value: "~/../custom" }],
          },
        ),
        paddedhome: cfg(
          {},
          {
            environment: [
              { name: "CLAUDE_CONFIG_DIR", value: " " + custom + " " },
            ],
          },
        ),
        envhome: cfg(
          {},
          { environment: [{ name: "CLAUDE_CONFIG_DIR", value: custom }] },
        ),
      },
    });
    await withServer(
      binary,
      home,
      async (db, http, auth) => {
        const c = await connect(auth);
        try {
          async function query(name, id = "claudeAgent", dir = cwd, expect) {
            const r = await c.call(method, { instanceId: id, cwd: dir });
            assert.equal(r._tag, "Success", JSON.stringify(r));
            const reason = r.value.limits[0]?.reason ?? null;
            assert.deepEqual(r.value, {
              limits: reason ? [{ mode: "auto", reason }] : [],
            });
            if (expect !== undefined) assert.equal(reason, expect, name);
            observed[name] = reason;
          }
          const project = path.join(cwd, ".claude/settings.json"),
            local = path.join(cwd, ".claude/settings.local.json");
          const disabled = { disableAutoMode: "disable" },
            nested = { permissions: disabled };
          if (process.env.T3GO_CLAUDE_MANAGED_FIXTURE) {
            await query("machine-only", "claudeAgent", cwd, "managed-settings");
            for (const [name, doc] of Object.entries({
              empty: {},
              model: { model: "sonnet" },
              unknown: { unknownField: true },
              bypass: {
                permissions: { disableBypassPermissionsMode: "disable" },
              },
              label: { managedSourcesBehavior: "first-wins" },
              merge: { managedSourcesBehavior: "merge", model: "sonnet" },
              allow: { allowedTools: ["Read"] },
              nestedEmpty: { permissions: {} },
              disabled,
              autoFalse: { disableAutoMode: false },
              broken: "invalid",
            })) {
              await write(path.join(user, "remote-settings.json"), doc);
              await query("machine with remote " + name);
            }
            return;
          }
          await query("clean", "claudeAgent", cwd, null);
          const cases = [
            ["project", disabled],
            ["false", { disableAutoMode: false }],
            ["nested", nested],
            ["invalid", { disableAutoMode: true }],
            ["JSONC", '/*comment*/{"disableAutoMode":"disable",}'],
            ["BOM", '\uFEFF{"disableAutoMode":"disable"}'],
            ["broken", "{oops"],
            [
              "mixed invalid",
              {
                ...disabled,
                permissions: { disableBypassPermissionsMode: false },
              },
            ],
            [
              "nested false",
              { ...disabled, permissions: { disableAutoMode: false } },
            ],
            ["bad permissions", { ...disabled, permissions: 7 }],
            ["bad string", { ...disabled, model: 7 }],
            ["trailing", '{"disableAutoMode":"disable",}'],
            [
              "bypass only",
              { permissions: { disableBypassPermissionsMode: "disable" } },
            ],
            ["unrelated invalid", { ...disabled, env: { X: 1 } }],
          ];
          for (const [label, doc] of cases) {
            await write(project, doc);
            await query(label);
          }
          await write(local, nested);
          await query("local", "claudeAgent", cwd, "project-settings");
          await query("codex", "codex", cwd, null);
          await query("missing", "unknown", cwd, null);
          await query("not a directory", "claudeAgent", local);
          await query("subdirectory", "claudeAgent", path.join(cwd, "sub"));
          const managed = path.join(home, "worktrees", "repo", "topic");
          db.prepare(
            "INSERT INTO projection_projects(project_id,title,workspace_root,scripts_json,created_at,updated_at) VALUES('p','Project',?,'[]',?,?)",
          ).run(cwd, at, at);
          thread(db, "t");
          const edit = db.prepare(
            "UPDATE orchestration_v2_projection_threads SET archived_at=?,payload_json=json_set(payload_json,'$.branch',?,'$.worktreePath',?,'$.archivedAt',?) WHERE thread_id='t'",
          );
          edit.run(null, "topic", managed, null);
          await query(
            "missing managed active",
            "claudeAgent",
            managed,
            "project-settings",
          );
          edit.run(at, "topic", managed, at);
          await query(
            "missing managed archived",
            "claudeAgent",
            managed,
            "project-settings",
          );
          edit.run(at, null, managed, at);
          await query("no branch", "claudeAgent", managed, null);
          edit.run(null, "topic", managed + "/", null);
          await query(
            "normalized managed path",
            "claudeAgent",
            managed,
            "project-settings",
          );
          await mkdir(managed, { recursive: true });
          await query(
            "existing managed directory",
            "claudeAgent",
            managed,
            null,
          );
          await rm(managed, { recursive: true });
          db.prepare(
            "UPDATE projection_projects SET deleted_at=? WHERE project_id='p'",
          ).run(at);
          await query("deleted managed project", "claudeAgent", managed, null);
          await write(path.join(user, "settings.json"), disabled);
          await query("user wins", "claudeAgent", cwd, "user-settings");
          await write(path.join(user, "remote-settings.json"), disabled);
          await query("managed wins", "claudeAgent", cwd, "managed-settings");
          await write(path.join(custom, "settings.json"), nested);
          await query("custom", "custom");
          await query("disabled instance", "off");
          await query("instance environment", "envhome");
          await query(
            "instance environment tilde",
            "tildehome",
            cwd,
            "user-settings",
          );
          await query(
            "instance environment whitespace",
            "paddedhome",
            cwd,
            "user-settings",
          );
          await write(path.join(custom, "remote-settings.json"), disabled);
          await query("custom remote", "custom");
          await write(path.join(custom, "remote-settings.json"), "invalid");
          await query("invalid remote", "custom");
          await write(
            path.join(custom, "remote-settings.json"),
            '﻿{"disableAutoMode":"disable"}',
          );
          await query("remote BOM", "custom");
          await rm(custom, { recursive: true });
          await rm(path.join(cwd, ".claude"), { recursive: true });
          await write(path.join(cwd, "a file.json"), nested);
          for (const id of [
            "inline",
            "argument",
            "last",
            "missinglast",
            "escaped",
            "commented",
            "after",
            "swallowed",
            "bad",
          ])
            await query("launch " + id, id);
          for (const [n, p] of Object.entries({
            empty: {},
            badID: { instanceId: 22, cwd },
            badCwd: { instanceId: "codex", cwd: " " },
            extra: { instanceId: "codex", cwd: "  " + cwd + "  ", extra: 1 },
          })) {
            observed[n] = await c.call(method, p);
          }
          const scopes = db
            .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
            .get().scopes;
          try {
            db.prepare("UPDATE auth_sessions SET scopes='[]'").run();
            observed.denied = await firstFrame(auth, method, {
              instanceId: "codex",
              cwd,
            });
            assert.equal(observed.denied._tag, "Failure");
          } finally {
            db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
          }
        } finally {
          c.close();
        }
      },
      { CLAUDE_CONFIG_DIR: user },
    );
  } finally {
    for (const dir of [home, cwd, custom])
      await rm(dir, { recursive: true, force: true });
  }
  return observed;
}
try {
  const [official, go] = process.argv.slice(2),
    expected = await exercise(official),
    actual = await exercise(go);
  for (const key of Object.keys(expected))
    assert.deepEqual(actual[key], expected[key], key);
  console.log(
    Object.keys(expected).length + " provider mode observations matched",
  );
} finally {
  await rm(tmp, { recursive: true, force: true });
}
