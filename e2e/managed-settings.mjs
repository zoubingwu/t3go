// In an isolated Linux container, mount fixtures/managed-settings-policy.json at /etc/t3code/policy.json.
import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer } from "node:http";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { binaryRelease, connect, withServer } from "./server-fixture.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";

const [binary] = process.argv.slice(2);
const dir = await mkdtemp(join(tmpdir(), "t3-managed-settings-"));
const file = join(dir, "userdata", "settings.json");
const storedModel = { instanceId: "codex", model: "stored" };
const lock = { instanceId: "codex", model: "locked" };
const style = { customInstructions: "User style" };
const provider = { driver: "codex", enabled: false, config: { binaryPath: "/fixture-codex", setupMode: "managed" } };
const mock = createServer((req, res) => {
  assert.equal(req.url, "/api/models");
  res.end(JSON.stringify({ data: [{ id: "policy-model" }] }));
});
mock.listen(18491, "127.0.0.1");
await once(mock, "listening");
try {
  await mkdir(join(dir, "userdata"));
  await writeFile(
    file,
    JSON.stringify({
      defaultModelSelection: storedModel,
      workflowsEnabled: true,
      sourceControlWritingStyle: style,
      backgroundActivity: { schemaVersion: 1, profile: "performance", overrides: {} },
      automaticGitFetchInterval: 15000,
      providerInstances: { managed: provider },
    }),
  );
  for (const restart of [false, true]) {
    await withServer(binary, dir, async (db, _get, auth) => {
      const socket = await connect(auth);
      try {
        const success = async (method, input) => {
          const result = await socket.call(method, input);
          assert.equal(result._tag, "Success", JSON.stringify(result));
          return result.value;
        };
        const config = await success("server.getConfig", {});
        assert.deepEqual(config.settings.defaultModelSelection, lock);
        assert.equal(config.settings.defaultRuntimeMode, restart ? "full-access" : "auto");
        assert.equal(config.settings.enableProviderUpdateChecks, restart);
        assert.equal(config.settings.automaticGitFetchInterval, 0);
        assert.deepEqual(config.settings.backgroundActivity, {
          schemaVersion: 1, profile: "balanced", overrides: {},
        });
        assert.deepEqual(config.settings.providerInstances.managed, {
          ...provider, config: { setupMode: "managed" },
        });
        assert.ok(config.managedPolicy.lockedSettings.includes("defaultModelSelection"));
        assert.deepEqual(config.settings.sourceControlWritingStyle, {
          ...style,
          mode: "custom",
          followChangeRequestTemplates: restart,
        });
        const definitions = await success("workflows.getDefinition", {});
        const discovered = await socket.call("server.listTextGeneratorModels", { id: "fixture" });
        if (restart) return;

        const scripts = [{ id: "fixture", name: "Fixture", command: "true", icon: "play", runOnWorktreeCreate: false }];
        const create = { type: "project.create", projectId: "project", title: "Original", workspaceRoot: dir };
        const project = db.prepare("SELECT title FROM projection_projects WHERE project_id='project'");
        const native = binaryRelease(binary).banner.startsWith("t3go ");
        const refused = await socket.call("projects.mutate", { ...create, commandId: "locked-create", scripts });
        assert.equal(refused._tag, "Failure");
        if (native) {
          assert.equal(project.get(), undefined);
          await success("projects.mutate", { ...create, commandId: "create" });
        }
        assert.equal(project.get().title, "Original");
        const update = await socket.call("projects.mutate", {
          type: "project.update", projectId: "project", title: "Changed", commandId: "locked-update", scripts,
        });
        assert.equal(update._tag, "Failure");
        assert.equal(project.get().title, native ? "Original" : "Changed");

        const conflicting = { instanceId: "codex", model: "other" };
        for (const [path, patch] of [
          ["defaultModelSelection", { defaultModelSelection: storedModel }],
          ["defaultModelSelection", { projectSettingsOverrides: { p: { defaultModelSelection: conflicting } } }],
          ["backgroundActivity", { automaticGitFetchInterval: 10000 }],
        ]) {
          const result = await socket.call("server.updateSettings", { patch });
          assert.equal(result._tag, "Failure");
          assert.equal(result.cause[0].error.operation, "write-managed-setting");
          assert.equal(result.cause[0].error.managedSetting, path);
        }
        const allowed = await success("server.updateSettings", {
          patch: {
            defaultModelSelection: lock,
            defaultRuntimeMode: "full-access",
            branchNamePrefix: "fixture",
            providerInstances: { managed: provider },
          },
        });
        assert.deepEqual(allowed.defaultModelSelection, lock);
        assert.equal(allowed.defaultRuntimeMode, "full-access");
        const disk = JSON.parse(await readFile(file, "utf8"));
        assert.deepEqual(disk.defaultModelSelection, storedModel);
        assert.equal(disk.defaultRuntimeMode, "full-access");
        assert.deepEqual(disk.sourceControlWritingStyle, style);
        assert.equal(disk.workflowsEnabled, true);
        assert.equal(disk.backgroundActivity.profile, "performance");
        assert.equal(disk.automaticGitFetchInterval, 15000);
        assert.match(definitions.problems[0]?.message ?? "", /Workflows are off/);
        assert.equal(discovered._tag, "Success", JSON.stringify(discovered));
        assert.ok(discovered.value.models.some((model) => model.id === "policy-model"));
        const token = await mcpClient(auth, "full-access");
        const preferences = await outsideCall(auth.base, token, "t3_environment_preferences_update", {
          enableProviderUpdateChecks: true,
        });
        assert.equal(preferences.isError, false, preferences.content[0].text);
        assert.equal(preferences.structuredContent.enableProviderUpdateChecks, true);
        await success("server.updateSettings", {
          patch: { sourceControlWritingStyle: { followChangeRequestTemplates: true } },
        });
        const edited = JSON.parse(await readFile(file, "utf8"));
        assert.equal(edited.enableProviderUpdateChecks, true);
        assert.deepEqual(edited.sourceControlWritingStyle, {
          ...style,
          followChangeRequestTemplates: true,
        });
      } finally {
        socket.close();
      }
    });
  }
} finally {
  mock.close();
  await rm(dir, { recursive: true, force: true });
}
