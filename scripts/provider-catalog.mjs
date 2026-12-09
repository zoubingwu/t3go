// Export the pinned release's built-in presentation and fallback model catalog with all drivers disabled.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { binaryRelease, connect, withServer } from "../e2e/server-fixture.mjs";

const binary = path.resolve(process.argv[2]);
assert.equal(binaryRelease(binary).version, "0.1.15");
const drivers = [
  "codex",
  "claudeAgent",
  "opencode",
  "antigravity",
  "fx",
  "kiro",
  "acpRegistry",
  "muse",
  "pi",
];
const dir = await mkdtemp(path.join(tmpdir(), "provider-catalog-"));
try {
  await mkdir(path.join(dir, "userdata"));
  await mkdir(path.join(dir, "bin"));
  const providerInstances = Object.fromEntries(
    [...drivers, "cursor"].map((driver) => [driver, { driver, enabled: false }]),
  );
  await writeFile(
    path.join(dir, "userdata/settings.json"),
    JSON.stringify({ providerInstances, enableProviderUpdateChecks: false }),
  );
  await withServer(
    binary,
    dir,
    async (_, http, auth) => {
      const ws = await connect(auth);
      try {
        const result = await ws.call("server.refreshProviders", {});
        assert.equal(result._tag, "Success");
        const catalog = {};
        for (const provider of result.value.providers) {
          assert.equal(provider.status, "disabled");
          if (provider.driver === "cursor") continue;
          const fields = [
            "displayName",
            "showInteractionModeToggle",
            "reportsContextWindow",
            "supportedRuntimeModes",
            "supportsConversationRollback",
            "supportsTextGeneration",
            ...(provider.driver === "claudeAgent" ? [] : ["models"]),
            "slashCommands",
            "auth",
            "setup",
          ];
          catalog[provider.driver] = Object.fromEntries(
            fields.filter((k) => k in provider).map((k) => [k, provider[k]]),
          );
        }
        assert.deepEqual(Object.keys(catalog).sort(), [...drivers].sort());
        await writeFile(
          new URL("../internal/server/provider_catalog.json", import.meta.url),
          JSON.stringify(catalog, null, 2) + "\n",
        );
      } finally {
        ws.close();
      }
    },
    { PATH: path.join(dir, "bin") },
  );
} finally {
  await rm(dir, { recursive: true, force: true });
}
