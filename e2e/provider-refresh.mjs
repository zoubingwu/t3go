// Exercise provider refresh, per-workspace catalogs, named instances, and the config stream.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, realpath, rm, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { tmpdir } from "node:os";
import { connect, until, withServer } from "./server-fixture.mjs";
import { mcpClient, peerProvider } from "./peer-mcp-checks.mjs";

import { outsideCall } from "./mcp-transport.mjs";

const root = await realpath(await mkdtemp(join(tmpdir(), "t3-refresh-")));
async function observe(binary, dir) {
  await mkdir(dir);
  const env = await peerProvider(dir);
  env.PATH = join(dir, "bin");
  env.T3GO_FIXTURE_SKILLS = JSON.stringify([
    {
      name: "notes",
      path: "/fixture/skills/notes.md",
      enabled: true,
      description: "Workspace notes",
      scope: "repo",
      interface: { displayName: "Notes" },
    },
  ]);
  env.T3GO_FIXTURE_MODELS = JSON.stringify([
    {
      id: "fixture",
      model: "fixture",
      displayName: "Fixture",
      description: "local model",
      isDefault: true,
      supportedReasoningEfforts: [{ reasoningEffort: "low", description: "Low" }],
      defaultReasoningEffort: "low",
      inputModalities: ["text"],
      supportsPersonality: false,
      hidden: false,
    },
  ]);
  const versions = {
    broken: ["0.148.99", "broken"],
    oldestUnsupported: ["0.149.0", "unsupported"],
    lastUnsupported: ["0.155.99", "unsupported"],
    oldestSupported: ["0.156.0", "supported"],
    prerelease: ["0.159.0-preview.1", "unknown"],
  };
  const versionFile = join(dir, "installed-version");
  await writeFile(versionFile, versions.broken[0]);
  const settings = {
    enableProviderUpdateChecks: false,
    providerInstances: {
      local: { driver: "codex", enabled: true, displayName: "Extra Codex", accentColor: "#aa00aa" },
      ...Object.fromEntries(
        Object.entries(versions).map(([id, [version]]) => [
          id,
          {
            driver: "codex",
            enabled: true,
            environment:
              id === "broken"
                ? [{ name: "T3GO_FIXTURE_VERSION_FILE", value: versionFile }]
                : [{ name: "T3GO_FIXTURE_VERSION", value: version }],
          },
        ]),
      ),
      off: { driver: "codex", enabled: false },
      future: { driver: "futureKind", enabled: true },
    },
  };
  await mkdir(join(dir, "userdata"));
  await writeFile(join(dir, "userdata/settings.json"), JSON.stringify(settings));
  const cwd = join(dir, "project");
  await mkdir(cwd);
  return withServer(
    binary,
    dir,
    async (db, http, auth) => {
      const c = await connect(auth);
      const out = {};
      function normalize(value) {
        return JSON.parse(
          JSON.stringify(value, (key, item) => {
            if (key === "checkedAt") {
              assert.ok(Number.isFinite(Date.parse(item)));
              return "clock";
            }
            // The optional maintenance check can publish after a health probe completes.
            if (key === "versionAdvisory") {
              assert.equal(item.status, "unknown");
              return undefined;
            }
            return typeof item === "string" ? item.replaceAll(dir, "HOME") : item;
          }),
        );
      }
      const call = async (args) => {
        const reply = await c.call("server.refreshProviders", args);
        assert.equal(reply._tag, "Success", JSON.stringify(reply));
        return reply.value.providers;
      };
      try {
        for (const [key, payload] of Object.entries({
          invalidId: { instanceId: 3 },
          invalidFlag: { fresh: "yes" },
          invalidCwd: { cwd: "" },
        })) {
          const bad = await c.call("server.refreshProviders", payload);
          assert.equal(bad._tag, "Failure");
          out[key] = bad.cause;
        }
        const machine = await call({ fresh: null, extraField: "ignored" });
        assert.ok(machine.some((p) => p.instanceId === "local" && p.enabled));
        assert.equal(machine.find((p) => p.instanceId === "codex").status, "ready");
        out.machine = normalize(machine);
        for (const [id, [version, expected]] of Object.entries(versions)) {
          const provider = machine.find((provider) => provider.instanceId === id);
          assert.equal(provider.version, version);
          assert.equal(provider.compatibilityAdvisory.status, expected);
          out[id] = provider.compatibilityAdvisory;
        }
        out.instance = normalize(await call({ instanceId: "local" }));
        out.unknown = normalize(
          await call({ instanceId: "missing", workspaceSnapshotsOnDemand: true }),
        );
        for (const [key, args] of Object.entries({
          cwd: { instanceId: "codex", cwd, workspaceSnapshotsOnDemand: true },
          names: {
            instanceId: "codex",
            cwd,
            workspaceSnapshotsOnDemand: true,
            providerCatalogsOnDemand: true,
            machineCatalog: true,
            omitProviders: true,
          },
          missing: { instanceId: "missing", cwd, workspaceSnapshotsOnDemand: true },
          hidden: { omitProviders: true },
          manifest: { modelCatalogOnly: true, instanceId: "missing" },
        }))
          out[key] = normalize(await call(args));
        const stream = c.stream("subscribeServerConfig", {
          providerStatusDeltas: true,
          workspaceSnapshotsOnDemand: true,
          providerCatalogsOnDemand: true,
          providerCatalogDigests: true,
        });
        await until(
          () => stream.list.some((v) => v.type === "snapshot"),
          "subscribed provider config",
        );
        const reply = await c.call("server.updateSettings", {
          patch: {},
          providerInstanceMutation: {
            operation: "upsert",
            instanceId: "local",
            instance: { driver: "codex", enabled: false, displayName: "Other name" },
          },
        });
        assert.equal(reply._tag, "Success");
        const change = await until(
          () =>
            stream.list.find(
              (v) =>
                v.type === "providerStatusDeltas" &&
                v.payload.providers.some(
                  (p) => p.instanceId === "local" && !p.enabled && p.displayName === "Other name",
                ),
            ),
          "named provider change",
        );
        const changed = change.payload.providers.find((p) => p.instanceId === "local");
        out.delta = normalize({
          name: changed.displayName,
          status: changed.status,
          models: changed.models,
          skills: changed.skills,
          slashCommands: changed.slashCommands,
        });
        stream.stop();
        out.renamed = normalize(
          (await call({ instanceId: "local" })).find((p) => p.instanceId === "local"),
        );
        const scopes = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
        try {
          db.prepare("UPDATE auth_sessions SET scopes='[]'").run();
          const denied = await connect(auth);
          try {
            const reply = await denied.call("server.refreshProviders", {});
            assert.equal(reply._tag, "Failure");
            out.denied = reply.cause;
          } finally {
            denied.close();
          }
        } finally {
          db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
        }
        const created = await c.call("projects.mutate", {
          type: "project.create",
          commandId: "p",
          projectId: "p",
          title: "Versions",
          workspaceRoot: cwd,
        });
        assert.equal(created._tag, "Success");
        const token = await mcpClient(auth, "full-access");
        for (const [key, model] of [
          ["needsUpgrade", "gpt-6-astra"],
          ["unadvertised", "another-model"],
        ]) {
          const denied = await outsideCall(auth.base, token, "t3_thread_launch", {
            projectId: "p",
            title: "Model selection",
            modelSelection: { instanceId: "oldestUnsupported", model },
          });
          assert.equal(denied.isError, true);
          out[key] = denied.content;
        }
        assert.match(out.needsUpgrade[0].text, /v0\.153\.0 or newer/);
        assert.equal(
          db.prepare("SELECT COUNT(*) AS n FROM orchestration_v2_projection_threads").get().n,
          0,
        );
        const launch = (threadId) =>
          c.call("orchestration.launchThread", {
            commandId: "launch-" + threadId,
            threadId,
            projectId: "p",
            title: "Old CLI",
            modelSelection: { instanceId: "broken", model: "fixture" },
            runtimeMode: "auto",
            interactionMode: "default",
            workspaceStrategy: { type: "root" },
            initialMessage: { messageId: "msg-" + threadId, text: "hello", attachments: [] },
          });
        const run = await launch("broken-runtime");
        assert.equal(run._tag, "Success", JSON.stringify(run));
        const record = await until(
          () =>
            db
              .prepare(
                "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND status='failed'",
              )
              .get("broken-runtime"),
          "incompatible runtime failed",
        );
        out.brokenRuntime = { status: JSON.parse(record.payload_json).status };
        const signal = db
          .prepare(
            "SELECT payload_json FROM orchestration_events WHERE stream_id=? AND event_type='turn-item.updated' AND json_extract(payload_json,'$.title')='Provider session failed to open'",
          )
          .get("broken-runtime");
        const item = JSON.parse(signal.payload_json);
        assert.match(item.failure.message, /Codex 0\.148\.99 does not work/);
        for (const key of ["startedAt", "completedAt", "updatedAt"]) {
          assert.ok(Number.isFinite(Date.parse(item[key])));
          item[key] = "clock";
        }
        out.brokenRuntime.item = item;
        await writeFile(versionFile, "0.159.0");
        const fixed = await launch("updated-runtime");
        assert.equal(fixed._tag, "Success");
        out.afterUpgrade = await until(
          () =>
            db
              .prepare(
                "SELECT status FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND status='running'",
              )
              .get("updated-runtime")?.status,
          "updated CLI received the next turn",
        );
        return out;
      } finally {
        c.close();
      }
    },
    env,
  );
}
async function startup(binary, dir) {
  await mkdir(join(dir, "userdata"), { recursive: true });
  const env = await peerProvider(dir);
  env.PATH = join(dir, "bin");
  const gate = join(dir, "health-gate");
  env.T3GO_FIXTURE_HEALTH_GATE = gate;
  await writeFile(
    join(dir, "userdata/settings.json"),
    JSON.stringify({ enableProviderUpdateChecks: false }),
  );
  const cachePath = join(dir, "caches/codex.json");
  const observations = {};
  for (const label of ["cold", "warm", "wrongDriver", "wrongInstance", "corrupt"]) {
    if (label !== "cold" && label !== "warm") {
      const cache = JSON.parse(await readFile(cachePath, "utf8"));
      if (label === "wrongDriver") cache.driver = "other";
      if (label === "wrongInstance") cache.instanceId = "other";
      await writeFile(cachePath, label === "corrupt" ? "{" : JSON.stringify(cache));
    }
    await writeFile(gate, "1");
    await withServer(
      binary,
      dir,
      async (_, __, auth) => {
        const c = await connect(auth);
        try {
          const reply = await c.call("server.getConfig", {});
          assert.equal(reply._tag, "Success");
          const row = reply.value.providers.find((p) => p.instanceId === "codex");
          assert.ok(row, label);
          assert.equal(row.status, label === "warm" ? "ready" : "warning", label);
          const picker = await c.call("server.refreshProviders", { modelCatalogOnly: true }, 2000);
          assert.deepEqual(picker.value.providers, []);
          const fields = [
            "instanceId",
            "driver",
            "displayName",
            "installed",
            "enabled",
            "version",
            "status",
            "message",
            "auth",
            "models",
            "skills",
            "slashCommands",
            "compatibilityAdvisory",
          ];
          observations[label] = Object.fromEntries(
            fields.filter((k) => k in row).map((k) => [k, row[k]]),
          );
          await rm(gate);
          const r = await c.call("server.refreshProviders", { instanceId: "codex" });
          assert.equal(r.value.providers.find((p) => p.instanceId === "codex").status, "ready");
        } finally {
          c.close();
        }
      },
      env,
    );
  }
  return observations;
}
try {
  const expected = await observe(process.argv[2], join(root, "official"));
  const got = await observe(process.argv[3], join(root, "go"));
  Object.assign(expected, await startup(process.argv[2], join(root, "official-startup")));
  Object.assign(got, await startup(process.argv[3], join(root, "go-startup")));
  for (const key of Object.keys(expected)) assert.deepEqual(got[key], expected[key], key);
  console.log(
    Object.keys(expected).length + " matching provider refresh replies and subscription changes",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
