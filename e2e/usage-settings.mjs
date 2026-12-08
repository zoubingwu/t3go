import assert from "node:assert/strict";
import { createServer } from "node:http";
import { once } from "node:events";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";

const bin = process.argv[2];
const dir = await mkdtemp(join(tmpdir(), "t3-usage-"));
const time = new Date();
const day = time.toISOString().slice(0, 10);
const quota = createServer(async (req, res) => {
  if (req.headers.authorization !== "Bearer fixture-key") {
    res.writeHead(401).end();
    return;
  }
  await new Promise((resolve) => setTimeout(resolve, 7000));
  res.end(JSON.stringify({ version: 1, accounts: [{ id: "fixture", label: "Local quota", windows: [
    { id: "weekly", kind: "weekly", label: "Weekly", usedPercent: 42 },
  ] }] }));
});
quota.listen(0, "127.0.0.1");
await once(quota, "listening");
try {
  const sessions = join(dir, ".codex", "sessions", ...day.split("-"));
  await mkdir(sessions, { recursive: true });
  const counters = { input_tokens: 100, cached_input_tokens: 60, output_tokens: 20, reasoning_output_tokens: 10, total_tokens: 120 };
  const usage = { timestamp: time.toISOString(), type: "event_msg", payload: {
    type: "token_count", info: { last_token_usage: counters, total_token_usage: counters },
  } };
  const rows = [
    { type: "session_meta", payload: { id: "session" } },
    { type: "turn_context", payload: { model: "fixture-model" } },
    usage,
    usage,
  ];
  await writeFile(join(sessions, "rollout-fixture.jsonl"), rows.map((r) => JSON.stringify(r)).join("\n") + "\n");
  const managedHome = join(dir, "managed-home");
  const shadowHome = join(dir, "managed-shadow");
  const managedSessions = join(managedHome, "sessions", ...day.split("-"));
  const shadowSessions = join(shadowHome, "sessions", ...day.split("-"));
  await mkdir(managedSessions, { recursive: true });
  await mkdir(shadowSessions, { recursive: true });
  const managedRows = [
    { type: "session_meta", payload: { id: "managed-session" } },
    { type: "turn_context", payload: { model: "managed-fixture-model" } },
    usage,
  ];
  await writeFile(join(managedSessions, "rollout-managed-fixture.jsonl"),
    managedRows.map((r) => JSON.stringify(r)).join("\n") + "\n");
  await writeFile(join(shadowSessions, "rollout-shadow-fixture.jsonl"),
    [managedRows[0], { ...managedRows[1], payload: { model: "shadow-fixture-model" } }, usage]
      .map((r) => JSON.stringify(r)).join("\n") + "\n");
  await withServer(bin, dir, async (_, _get, auth) => {
    const ws = await connect(auth, ["httpUsageLimitSources"]);
    try {
      const call = async (method, payload) => {
        const reply = await ws.call(method, payload);
        assert.equal(reply._tag, "Success", JSON.stringify(reply));
        return reply.value;
      };
      const events = ws.stream("subscribeServerConfig", { usageLimitSources: true });
      await until(() => events.list.some((event) => event.type === "snapshot"), "config stream");
      const source = { kind: "http", url: "http://127.0.0.1:" + quota.address().port + "/limits", managementKey: "fixture-key" };
      const settings = await call("server.updateSettings", { patch: {
        usageLimitSources: { fixture: source, second: source },
        providerInstances: { managed: { driver: "codex", config: { setupMode: "managed", homePath: managedHome, shadowHomePath: shadowHome } } },
        usageModelAliases: { "fixture-model": "alias" },
        usagePriceOverrides: { alias: {
          inputCostPerMillionTokens: 10, cacheReadCostPerMillionTokens: 1, outputCostPerMillionTokens: 20,
        } },
      } });
      assert.notEqual(settings.usageLimitSources.fixture.managementKey, source.managementKey);
      const snapshot = await until(() => events.list.find((v) =>
        v.type === "usageLimitSourcesUpdated" && v.payload.sources.length === 2)?.payload.sources, "quota snapshot");
      assert.deepEqual(snapshot.map((row) => row.id), ["fixture", "second"]);
      assert.deepEqual(snapshot.map((row) => row.quotaAccounts?.[0].windows[0].usedPercent), [42, 42]);
      assert.ok(!(await readFile(join(dir, "userdata/settings.json"), "utf8")).includes(source.managementKey));
      const params = { sinceDay: day, untilDay: day, timeZone: "UTC" };
      const summary = await call("server.getUsageSummary", params);
      assert.equal(summary.contractVersion, 6);
      assert.deepEqual(summary.buckets.map((b) => b.model).sort(), ["alias", "managed-fixture-model"]);
      const timeZone = "America/New_York";
      const localDay = new Intl.DateTimeFormat("sv-SE", { timeZone, year: "numeric", month: "2-digit", day: "2-digit" }).format(time);
      const local = await call("server.getUsageSummary", { sinceDay: localDay, untilDay: localDay, timeZone });
      assert.deepEqual(local.buckets.map((b) => b.model).sort(), ["alias", "managed-fixture-model"]);
      const managed = summary.buckets.find((b) => b.model === "managed-fixture-model");
      assert.equal(managed.records, 1);
      assert.equal(managed.totals.outputTokens, 20);
      const bucket = summary.buckets.find((b) => b.model === "alias");
      assert.equal(bucket.model, "alias");
      assert.equal(bucket.records, 1);
      assert.equal(bucket.totals.uncachedInputTokens, 40);
      assert.equal(bucket.totals.cachedInputTokens, 60);
      assert.ok(Math.abs(bucket.costUsd - 0.00086) < 1e-9);
      assert.deepEqual((await call("server.getUsageSummary", { ...params, modelFilter: { exclude: [{ model: "fixture-model" }, { model: "managed-fixture-model" }, { model: "shadow-fixture-model" }] } })).buckets, []);
      const removed = await call("server.updateSettings", { patch: { usageLimitSources: { fixture: null, second: null } } });
      assert.deepEqual(removed.usageLimitSources, {});
    } finally {
      ws.close();
    }
  });
} finally {
  quota.close();
  await rm(dir, { recursive: true, force: true });
}
