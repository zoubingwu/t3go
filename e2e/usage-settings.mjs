import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, withServer } from "./server-fixture.mjs";

const bin = process.argv[2];
const dir = await mkdtemp(join(tmpdir(), "t3-usage-"));
const time = new Date();
const day = time.toISOString().slice(0, 10);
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
  await withServer(bin, dir, async (_, _get, auth) => {
    const ws = await connect(auth, ["httpUsageLimitSources"]);
    try {
      const call = async (method, payload) => {
        const reply = await ws.call(method, payload);
        assert.equal(reply._tag, "Success", JSON.stringify(reply));
        return reply.value;
      };
      const source = { kind: "http", url: "http://127.0.0.1:1/limits", managementKey: "fixture-key", enabled: false };
      const settings = await call("server.updateSettings", { patch: {
        usageLimitSources: { fixture: source },
        usageModelAliases: { "fixture-model": "alias" },
        usagePriceOverrides: { alias: {
          inputCostPerMillionTokens: 10, cacheReadCostPerMillionTokens: 1, outputCostPerMillionTokens: 20,
        } },
      } });
      assert.notEqual(settings.usageLimitSources.fixture.managementKey, source.managementKey);
      assert.ok(!(await readFile(join(dir, "userdata/settings.json"), "utf8")).includes(source.managementKey));
      const params = { sinceDay: day, untilDay: day, timeZone: "UTC" };
      const summary = await call("server.getUsageSummary", params);
      assert.equal(summary.contractVersion, 6);
      assert.equal(summary.buckets.length, 1);
      const [bucket] = summary.buckets;
      assert.equal(bucket.model, "alias");
      assert.equal(bucket.records, 1);
      assert.equal(bucket.totals.uncachedInputTokens, 40);
      assert.equal(bucket.totals.cachedInputTokens, 60);
      assert.ok(Math.abs(bucket.costUsd - 0.00086) < 1e-9);
      assert.deepEqual((await call("server.getUsageSummary", { ...params, modelFilter: { exclude: [{ model: "fixture-model" }] } })).buckets, []);
      const removed = await call("server.updateSettings", { patch: { usageLimitSources: { fixture: null } } });
      assert.deepEqual(removed.usageLimitSources, {});
    } finally {
      ws.close();
    }
  });
} finally {
  await rm(dir, { recursive: true, force: true });
}
