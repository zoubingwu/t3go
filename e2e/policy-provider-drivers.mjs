// Compare a machine restricted to a single provider with both released servers.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, withServer } from "./server-fixture.mjs";

async function run(binary, dir) {
  await mkdir(join(dir, "userdata"), { recursive: true });
  const config = { kind: "openaiCompatible", baseUrl: "http://127.0.0.1:1", apiKey: "fake-key" };
  const policy = JSON.parse(await readFile("/etc/t3code/policy.json", "utf8"));
  const [allowed] = policy.limits.providers.allowedDrivers;
  const denied = allowed === "codex" ? "claudeAgent" : "codex";
  const bin = join(dir, "bin"),
    probe = join(bin, "forbidden");
  await mkdir(bin, { recursive: true });
  await writeFile(probe, '#!/bin/sh\nprintf run >> "$HOME/attempts"\nexit 3\n', { mode: 0o755 });
  const selection = { instanceId: denied, model: "previous" };
  await writeFile(
    join(dir, "userdata/settings.json"),
    JSON.stringify({
      enableProviderUpdateChecks: false,
      textGenerators: { fixture: config },
      textGenerationModelSelection: selection,
      sourceControlWriterModelSelection: selection,
      reviewGuideModelSelection: selection,
      providerInstances: {
        named: {
          driver: denied,
          displayName: "Denied named",
          enabled: true,
          accentColor: "#abcdef",
          config: { binaryPath: probe },
        },
      },
    }),
  );
  return withServer(
    binary,
    dir,
    async (_, __, auth) => {
      const client = await connect(auth),
        results = {};
      try {
        results.visible = (await client.call("server.getSettings", {})).value.textGenerators;
        for (const [name, fields] of [
          ["saved", {}],
          ["draft", { config }],
          ["test", { config, test: true }],
        ]) {
          results[name] = await client.call("server.listTextGeneratorModels", {
            id: "fixture",
            ...fields,
          });
          assert.equal(
            results[name].cause[0].error.detail,
            "Your organization's provider policy turns off text generators.",
          );
        }
        const server = (await client.call("server.getConfig", {})).value;
        results.policy = server.managedPolicy;
        results.selections = [
          server.settings.textGenerationModelSelection,
          server.settings.sourceControlWriterModelSelection,
          server.settings.reviewGuideModelSelection,
        ];
        results.diskInstance = server.settings.providerInstances.named.enabled;
        const readRow = (rows) => {
          const row = { ...rows.find((r) => r.instanceId === "named") };
          delete row.checkedAt;
          return row;
        };
        results.startup = readRow(server.providers);
        assert.equal(results.startup.availability, "unavailable");
        results.refresh = readRow(
          (await client.call("server.refreshProviders", { instanceId: "named" })).value.providers,
        );
        await assert.rejects(readFile(join(dir, "attempts")), { code: "ENOENT" });
        const put = async (name, patch, mutation) => {
          const reply = await client.call("server.updateSettings", {
            patch,
            providerInstanceMutation: mutation,
          });
          if (reply._tag === "Success")
            return (results[name] = Object.keys(reply.value.providerInstances).sort());
          for (const c of reply.cause)
            if (c.error?.settingsPath) c.error.settingsPath = "settings.json";
          return (results[name] = reply);
        };
        const before = server.settings.providerInstances.named;
        await put(
          "echo denied instance",
          {},
          { operation: "upsert", instanceId: "named", instance: before },
        );
        await put(
          "deny new enabled",
          {},
          { operation: "create", instanceId: "new", instance: { driver: denied, enabled: true } },
        );
        await put(
          "allow new disabled",
          {},
          { operation: "create", instanceId: "new", instance: { driver: denied, enabled: false } },
        );
        await put(
          "deny re-enable",
          {},
          { operation: "upsert", instanceId: "new", instance: { driver: denied, enabled: true } },
        );
        await put(
          "allow listed",
          {},
          { operation: "create", instanceId: "ok", instance: { driver: allowed, enabled: false } },
        );
        await put("deny project enable", {
          projectSettingsOverrides: { demo: { providerInstances: { named: { enabled: true } } } },
        });
        return results;
      } finally {
        client.close();
      }
    },
    { PATH: join(dir, "bin") },
  );
}

const root = await mkdtemp(join(tmpdir(), "t3-allowed-"));
try {
  const expected = await run(process.argv[2], join(root, "official"));
  const actual = await run(process.argv[3], join(root, "go"));
  for (const key of Object.keys(expected)) assert.deepEqual(actual[key], expected[key], key);
  console.log(
    Object.keys(expected).length +
      " matching managed provider settings, restrictions and RPC replies",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
