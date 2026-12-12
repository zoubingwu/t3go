// Compare consent changes and workspace limits with a local OpenCode server.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { createServer } from "node:http";
import { fileURLToPath } from "node:url";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, withServer } from "./server-fixture.mjs";

const root = await mkdtemp(join(tmpdir(), "t3-usage-"));
const resetsAt = 1800000000000;
const meter = { limited: false, percent: 23.5, resetsAt };
const workspace = { id: "demo", name: "Demo", usageURL: "https://example.org/usage" };
const budget = {
  id: "monthly", limit: 40, spent: 10, scope: "each", per: "set",
  coverage: "all", models: [], shared: false, resetsAt,
};
let data;
const server = createServer((req, res) => {
  const path = new URL(req.url, "http://localhost").pathname;
  // Usage discovery must work even when the model catalog is unavailable.
  if (path === "/api/model") return res.writeHead(503).end("{}");
  const routes = {
    "/api/info": { version: "2.2.6", pid: 1234, urls: [], paths: { tmp: "/tmp/opencode" } },
    "/api/provider": { location: { directory: "/" }, data: [{ id: "zen", name: "Zen", integrationID: "opencode" }] },
    "/api/experimental/usage/limits": { location: { directory: "/" }, data },
  };
  res.writeHead(routes[path] ? 200 : 404, { "content-type": "application/json" });
  res.end(JSON.stringify(routes[path] ?? {}));
});
await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));

async function observe(binary, dir) {
  await mkdir(join(dir, "userdata"), { recursive: true });
  await writeFile(join(dir, "userdata/settings.json"), JSON.stringify({
    enableProviderUpdateChecks: false,
    providerInstances: { codex: { driver: "codex", enabled: false } },
  }));
  const binaryPath = join(dir, "opencode");
  const fixture = fileURLToPath(new URL("./opencode-tools.mjs", import.meta.url));
  const args = [process.execPath, fixture, "provider", "1.15.13", join(dir, "requests")];
  const command = args.map((v) => "'" + v.replaceAll("'", "'\\''") + "'").join(" ");
  await writeFile(binaryPath, '#!/bin/sh\nexec ' + command + ' "$@"\n', { mode: 0o755 });
  data = null;
  return withServer(binary, dir, async (_, __, auth) => {
    const client = await connect(auth);
    const call = async (method, input) => {
      const reply = await client.call(method, input);
      assert.equal(reply._tag, "Success", JSON.stringify(reply));
      return reply.value;
    };
    const limits = async () => {
      const { providers } = await call("server.refreshProviders", { instanceId: "opencode" });
      const { checkedAt, ...value } = providers.find((p) => p.instanceId === "opencode").usageLimits;
      assert.ok(Number.isFinite(Date.parse(checkedAt)));
      return value;
    };
    const setAccess = async (usageAccess, enabled, local = false) => {
      const instance = {
        driver: "opencode", enabled, usageAccess,
        ...(local ? { environment: [{ name: "OPENCODE_AUTH_CONTENT", value: "{}" }] } : {}),
        config: local ? { binaryPath } : { serverUrl: "http://127.0.0.1:" + server.address().port },
      };
      const settings = await call("server.updateSettings", {
        patch: {}, providerInstanceMutation: { operation: "upsert", instanceId: "opencode", instance },
      });
      assert.equal(settings.providerInstances.opencode.usageAccess, usageAccess);
      return limits();
    };
    try {
      const initial = await limits();
      const disabled = await setAccess("allowed", false);
      const denied = await setAccess("denied", true);
      const allowed = await setAccess("allowed", true);
      data = { workspace, budgets: [budget], go: {
        rolling: meter, weekly: { ...meter, limited: true }, monthly: meter,
      } };
      const workspaceLimits = await limits();
      const model = { providerID: "zen", modelID: "test", name: "Test", spent: 5 };
      data = { workspace, budgets: [{ ...budget, coverage: "models", per: "model", models: [model] }] };
      const modelLimits = await limits();
      data = null;
      const revoked = await setAccess("denied", true);
      // Use an empty local account and malformed host auth to detect unintended fallback.
      const localDenied = await setAccess("denied", true, true);
      const localAllowed = await setAccess("allowed", true, true);
      const localRevoked = await setAccess("denied", true, true);
      return {
        initial, disabled, denied, allowed, workspaceLimits, modelLimits, revoked,
        localDenied, localAllowed, localRevoked,
      };
    } finally {
      client.close();
    }
  }, { PATH: dir, OPENCODE_AUTH_CONTENT: "invalid", OPENCODE_API_KEY: "" });
}

try {
  const expected = await observe(process.argv[2], join(root, "official"));
  assert.equal(expected.initial.needsUsageAccess, true);
  assert.equal(expected.workspaceLimits.windows.length, 4);
  assert.equal(expected.revoked.needsUsageAccess, true);
  assert.equal(expected.localAllowed.unavailable.reason, "unsupported");
  assert.equal(expected.localRevoked.needsUsageAccess, true);
  const actual = await observe(process.argv[3], join(root, "go"));
  assert.deepEqual(actual, expected);
  console.log("OpenCode usage access and workspace limits match");
} finally {
  server.close();
  await rm(root, { recursive: true, force: true });
}
