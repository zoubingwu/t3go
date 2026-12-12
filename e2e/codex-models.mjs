// Compare the initial ChatGPT catalog and live model changes against a released server.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, realpath, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { connect, until, withServer } from "./server-fixture.mjs";

const root = await realpath(await mkdtemp(join(tmpdir(), "t3-models-")));
const model = (id, tiers = {}) => ({
  id, model: id, displayName: id, description: "Local model", isDefault: true,
  supportedReasoningEfforts: [{ reasoningEffort: "low", description: "Low" }],
  defaultReasoningEffort: "low", inputModalities: ["text"], supportsPersonality: false,
  hidden: false, ...tiers,
});

async function observe(binary, dir) {
  await mkdir(join(dir, "userdata"), { recursive: true });
  const env = await peerProvider(dir);
  env.PATH = join(dir, "bin");
  env.T3GO_FIXTURE_MODELS = JSON.stringify([model("stale")]);
  env.T3GO_FIXTURE_CODEX_QUOTA = join(dir, "account.json");
  const catalog = (models, route = {}) =>
    writeFile(env.T3GO_FIXTURE_CODEX_QUOTA, JSON.stringify({ models, route, error: "offline" }));
  await catalog([model("first", {
    serviceTiers: [{ id: "priority", name: "Fast", description: "Faster responses" }],
  })], { service_tier: "fast" });
  await writeFile(join(dir, "userdata/settings.json"), JSON.stringify({
    enableProviderUpdateChecks: false, providerHealthRefreshInterval: 0,
  }));
  return withServer(binary, dir, async (_, __, auth) => {
    const c = await connect(auth);
    try {
      const reply = await c.call("server.refreshProviders", { instanceId: "codex" });
      const initial = reply.value.providers.find((p) => p.instanceId === "codex").models;
      assert.equal(initial[0].slug, "first");
      const stream = c.stream("subscribeServerConfig", { providerStatusDeltas: true });
      await until(() => stream.list.some((v) => v.type === "snapshot"), "config snapshot");
      const activity = await c.call("server.reportClientActivity", {
        clientId: "picker", clientKind: "web", visible: true, focused: true,
        recentlyInteracted: true, observedAt: new Date().toISOString(),
        scopes: [{ type: "provider-status", instanceId: "codex" }],
      });
      assert.equal(activity._tag, "Success");
      const interval = await c.call("server.updateSettings", {
        patch: { providerHealthRefreshInterval: 500 },
      });
      assert.equal(interval._tag, "Success");
      await catalog([
        model("second", { additionalSpeedTiers: ["fast"] }),
        model("plain", { isDefault: false }),
      ]);
      const updated = await until(
        () => stream.list.filter((v) => v.type === "providerStatusDeltas")
          .flatMap((v) => v.payload.providers)
          .find((p) => p.instanceId === "codex" && p.models?.some((m) => m.slug === "second"))?.models,
        "automatic model refresh",
      );
      stream.stop();
      return { initial, updated };
    } finally {
      c.close();
    }
  }, env);
}

try {
  const expected = await observe(process.argv[2], join(root, "official"));
  const actual = await observe(process.argv[3], join(root, "go"));
  assert.deepEqual(actual, expected);
  console.log("Codex catalog refresh and service tiers match");
} finally {
  await rm(root, { recursive: true, force: true });
}
