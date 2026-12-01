// Drive both generations of project settings through paired, isolated servers.
import assert from "node:assert/strict";
import {
  mkdtemp,
  mkdir,
  readFile,
  rm,
  symlink,
  lstat,
  writeFile,
  rename,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

const keys = [
  "projectSettingsOverrides",
  "projectSettingsFolded",
  "projectAutoPullOverrides",
  "projectAgentBrowserAccessOverrides",
  "projectScriptOverrides",
  "defaultAutoPull",
  "defaultProjectScripts",
];
const pick = (value) =>
  Object.fromEntries(keys.filter((k) => k in value).map((k) => [k, value[k]]));
const script = {
  id: "start",
  name: "Start",
  command: "echo start",
  icon: "play",
  runOnWorktreeCreate: false,
};

async function exercise(binary, reference) {
  const base = await mkdtemp(path.join(os.tmpdir(), "t3go-project-settings-"));
  const file = path.join(base, "userdata", "settings.json");
  const records = [];
  function check(label, value) {
    if (reference)
      assert.deepEqual([label, value], reference[records.length], label);
    records.push([label, value]);
  }
  const disk = async () => pick(JSON.parse(await readFile(file, "utf8")));
  try {
    for (const name of ["a", "b", "c"]) await mkdir(path.join(base, name));
    await withServer(binary, base, async (db, _, c) => {
      const rpc = (method, payload = {}) => firstFrame(c, method, payload);
      let cmd = 0;
      const project = async (id, op, fields, commandId = String(++cmd)) => {
        const p = await rpc("projects.mutate", {
          type: "project." + op,
          projectId: id,
          commandId,
          ...fields,
        });
        assert.equal(p._tag, "Success", JSON.stringify(p));
        check(
          op + " " + id,
          Object.fromEntries(
            [
              "id",
              "defaultThreadEnvMode",
              "autoPull",
              "scripts",
              "defaultModelSelection",
            ].map((k) => [k, p.value[k]]),
          ),
        );
      };
      const snapshot = async (label) => {
        const s = await rpc("server.getSettings");
        assert.equal(s._tag, "Success");
        check(label, pick(s.value));
      };
      const patch = async (label, p, expect = "Success") => {
        const r = await rpc("server.updateSettings", { patch: p });
        assert.equal(r._tag, expect, JSON.stringify(r).slice(0, 500));
        check(label, r._tag === "Success" ? pick(r.value) : r);
        check(label + " persisted", await disk());
      };
      await snapshot("fresh");
      for (const id of ["a", "b", "c"])
        await project(id, "create", {
          title: id,
          workspaceRoot: path.join(base, id),
          ...(id === "c" ? { scripts: [script] } : {}),
        });
      await snapshot("create with scripts");
      await project("a", "update", {
        defaultThreadEnvMode: "worktree",
        autoPull: true,
        defaultModelSelection: { instanceId: "codex", model: "gpt-5" },
      });
      await snapshot("project mutation mirrors");
      await patch("project editor", {
        projectSettingsOverrides: {
          a: {
            defaultAutoPull: false,
            branchNamePrefix: " hello ",
            providerInstances: { " custom ": { enabled: false } },
          },
        },
      });
      await project(
        "a",
        "update",
        { defaultThreadEnvMode: "local", autoPull: true },
        "replayable",
      );
      await patch("old client", {
        projectAutoPullOverrides: { a: false, b: true },
        projectAgentBrowserAccessOverrides: { b: false },
        projectScriptOverrides: { b: [script] },
      });
      await project(
        "a",
        "update",
        { defaultThreadEnvMode: "local", autoPull: true },
        "replayable",
      );
      await snapshot("receipt replay");
      await project("a", "update", {
        defaultThreadEnvMode: null,
        defaultModelSelection: null,
      });
      await snapshot("inherit model and thread environment");
      await patch("canonical takes precedence", {
        projectSettingsOverrides: { a: { branchNamePrefix: "p" } },
        projectAutoPullOverrides: { a: true, b: null },
      });
      await patch("ignored new keys", {
        projectSettingsOverrides: {
          a: { futureValue: 22, worktreeSubmodules: "future" },
        },
      });
      await patch("normalized project id", {
        projectAutoPullOverrides: { " b ": false },
      });
      await patch("provider clear", {
        projectSettingsOverrides: { a: { providerInstances: {} } },
      });
      await patch("writing style defaults", {
        projectSettingsOverrides: {
          c: {
            sourceControlWritingStyle: {},
            responseStreamingMode: "paragraph",
            worktreeCleanup: { mode: "off" },
          },
        },
      });
      for (const [i, invalid] of [
        { projectSettingsOverrides: { a: { defaultAutoPull: "yes" } } },
        { projectSettingsOverrides: { a: { defaultRuntimeMode: "bad" } } },
        { projectSettingsOverrides: { " ": null } },
        { projectSettingsOverrides: { a: 5 } },
        { projectAutoPullOverrides: null },
        { projectAutoPullOverrides: { a: 42 } },
        { projectSettingsOverrides: { a: { sidebarAutoSettleAfterDays: -1 } } },
        { projectScriptOverrides: { b: [{}] } },
      ].entries())
        await patch(
          "invalid " + i,
          { defaultAutoPull: true, ...invalid },
          "Failure",
        );
      const old = db.prepare("SELECT scopes FROM auth_sessions").get().scopes;
      db.prepare("UPDATE auth_sessions SET scopes=?").run(
        '["orchestration:read"]',
      );
      await patch(
        "read only",
        { projectAutoPullOverrides: { b: true } },
        "Failure",
      );
      db.prepare("UPDATE auth_sessions SET scopes=?").run(old);
      db.prepare("UPDATE auth_sessions SET scopes=?").run('["settings:write"]');
      for (const [name, p] of [
        ["machine scripts", { defaultProjectScripts: [] }],
        ["legacy scripts", { projectScriptOverrides: { b: [script] } }],
        [
          "canonical scripts",
          { projectSettingsOverrides: { b: { defaultProjectScripts: [] } } },
        ],
        ["access change", { requireConnectDeviceApproval: false }],
      ])
        await patch("scope " + name, p, "Failure");
      await patch("old script removal allowed", {
        projectScriptOverrides: { b: null },
      });
      db.prepare("UPDATE auth_sessions SET scopes=?").run(old);
      await patch("machine scripts", { defaultProjectScripts: [script] });
      await patch("reset machine scripts", { defaultProjectScripts: [] });
      const socket = await connect(c);
      try {
        const subscription = socket.stream("subscribeServerConfig", {}, false);
        const initial = await until(
          () => subscription.list[0],
          "initial configuration",
        );
        check("configuration snapshot", [
          initial.type,
          pick(initial.config.settings),
        ]);
        const prefix = async (value) =>
          rpc("server.updateSettings", {
            patch: {
              projectSettingsOverrides: { a: { branchNamePrefix: value } },
            },
          });
        const expected = Array.from({ length: 16 }, (_, i) => "window-" + i);
        for (const value of expected)
          assert.equal((await prefix(value))._tag, "Success");
        await until(
          () => subscription.chunks() >= 8,
          "configuration window fills",
        );
        check("outstanding frames", subscription.chunks());
        assert.equal(subscription.chunks(), 8);
        const observed = () =>
          Array.from(
            new Set(
              subscription.list
                .filter((x) => x.type === "settingsUpdated")
                .map(
                  (x) =>
                    x.payload.settings.projectSettingsOverrides.a
                      ?.branchNamePrefix,
                )
                .filter((v) => expected.includes(v)),
            ),
          );
        while (!observed().includes(expected.at(-1))) {
          const before = subscription.chunks();
          subscription.ack();
          await until(
            () => subscription.chunks() > before,
            "release one config frame",
          );
        }
        assert.deepEqual(observed(), expected);
        check("ordered settings deltas", observed());
        subscription.stop();
      } finally {
        socket.close();
      }
      const batch = await Promise.all(
        ["a", "b", "c"].map((id) =>
          rpc("server.updateSettings", {
            patch: { projectAutoPullOverrides: { [id]: true } },
          }),
        ),
      );
      assert(batch.every((r) => r._tag === "Success"));
      await snapshot("concurrent saves");
      await project("c", "delete", {});
      await snapshot("deleted project cleanup");
      await patch("reset entry", { projectSettingsOverrides: { a: null } });
      await patch("old client resets scripts", {
        projectScriptOverrides: { b: null },
      });
    });
    // Exercise a pre-fold database together with a user-managed settings symlink.
    const stored = JSON.parse(await readFile(file, "utf8"));
    delete stored.projectSettingsFolded;
    stored.projectSettingsOverrides = {
      a: { unknownFromNewer: { a: 1 }, branchNamePrefix: "existing" },
      ghost: { defaultAutoPull: true },
      c: { worktreeCleanup: { mode: "off" }, defaultAutoPull: true },
    };
    stored.projectAutoPullOverrides = { a: false };
    stored.projectScriptOverrides = { a: null };
    stored.projectAgentBrowserAccessOverrides = { b: false };
    await writeFile(file, JSON.stringify(stored));
    const target = path.join(base, "user-settings.json");
    await rename(file, target);
    await symlink(target, file);
    await withServer(binary, base, async (db, _, c) => {
      const snapshot = () => firstFrame(c, "server.getSettings", {});
      const s = await snapshot();
      check("migration and startup sweep", pick(s.value));
      assert.equal(s.value.projectSettingsOverrides.a.defaultAutoPull, false);
      assert.equal(s.value.projectSettingsFolded, true);
      assert.equal(s.value.projectSettingsOverrides.ghost, undefined);
      const r = await firstFrame(c, "server.updateSettings", {
        patch: {
          projectSettingsOverrides: {
            a: { branchNamePrefix: "replacement", unknownFromClient: 44 },
          },
        },
      });
      check("preserve newer stored keys", pick(r.value));
      const clear = await firstFrame(c, "server.updateSettings", {
        patch: { projectSettingsOverrides: { a: null } },
      });
      check("reset migrated override", pick(clear.value));
      check(
        "settings symlink after write",
        (await lstat(file)).isSymbolicLink(),
      );
      check("settings symlink target", await disk());
      const ws = await connect(c);
      try {
        const sub = ws.stream("subscribeServerConfig", {});
        await until(() => sub.list.length, "watch settings file");
        const raw = JSON.parse(await readFile(target, "utf8"));
        const modified = { ...raw, defaultAutoPull: true };
        const text =
          JSON.stringify(modified).slice(0, -1) + ", /* host selection */}";
        await writeFile(target + ".next", text);
        await rename(target + ".next", target);
        const found = await until(
          () =>
            sub.list.find(
              (x) =>
                x.type === "settingsUpdated" &&
                x.payload.settings.defaultAutoPull === true,
            ),
          "external edit of symlink target",
        );
        check("external settings delta", pick(found.payload.settings));
        await writeFile(target, "{oops");
        const fallback = await until(
          () =>
            sub.list.find(
              (x) =>
                x.type === "settingsUpdated" &&
                !x.payload.settings.projectSettingsFolded &&
                !x.payload.settings.defaultAutoPull,
            ),
          "fallback on file parse error",
        );
        check(
          "invalid file diagnostics defaults",
          pick(fallback.payload.settings),
        );
        const failed = await firstFrame(c, "server.updateSettings", {
          patch: { defaultAutoPull: true },
        });
        assert.equal(await readFile(target, "utf8"), "{oops");
        assert.equal(failed.cause[0].error.settingsPath, file);
        failed.cause[0].error.settingsPath = "<settings>";
        check("invalid file rejects write", failed);
        const command = {
          type: "project.update",
          commandId: "committed-before-settings",
          projectId: "a",
          autoPull: true,
        };
        const rejected = await firstFrame(c, "projects.mutate", command);
        assert.equal(rejected._tag, "Failure");
        check(
          "settings failure after committed event",
          JSON.parse(JSON.stringify(rejected).replaceAll(file, "<settings>")),
        );
        const replay = await firstFrame(c, "projects.mutate", command);
        check("receipt after settings failure", [
          replay._tag,
          replay.value?.autoPull,
        ]);
        assert.equal(await readFile(target, "utf8"), "{oops");
        const bad = JSON.stringify({
          defaultAutoPull: true,
          projectSettingsOverrides: { a: { defaultAutoPull: "yes" } },
        });
        await writeFile(target, bad);
        await new Promise((r) => setTimeout(r, 250));
        const wrong = await firstFrame(c, "server.updateSettings", {
          patch: { defaultAutoPull: true },
        });
        check(
          "invalid persisted project field",
          JSON.parse(JSON.stringify(wrong).replaceAll(file, "<settings>")),
        );
        assert.equal(await readFile(target, "utf8"), bad);
        await writeFile(target, text);
        await until(
          () =>
            sub.list.filter(
              (x) =>
                x.type === "settingsUpdated" &&
                x.payload.settings.defaultAutoPull,
            ).length >= 2,
          "config file recovers",
        );
        sub.stop();
      } finally {
        ws.close();
      }
      const row = db
        .prepare(
          "SELECT auto_pull FROM projection_projects WHERE project_id='a'",
        )
        .get();
      assert.equal(row.auto_pull, 1);
    });
    await withServer(binary, base, async (_db, _, c) => {
      const s = await firstFrame(c, "server.getSettings", {});
      check("restart after reset", pick(s.value));
      assert.equal(s.value.projectSettingsOverrides.a, undefined);
    });
    if (reference) assert.equal(records.length, reference.length);
    return records;
  } finally {
    await rm(base, { recursive: true, force: true });
  }
}
const [official, go] = process.argv.slice(2).map((p) => path.resolve(p));
const reference = await exercise(official);
await exercise(go, reference);
console.log(
  reference.length +
    " matching project mutation, settings, permission and storage observations",
);
