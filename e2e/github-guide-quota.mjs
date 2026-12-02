import assert from "node:assert/strict";
import { readFile, rm, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { firstFrame } from "./server-fixture.mjs";

export async function guideQuotaCases(root, auth, generate, settled, seen) {
  const file = join(root, "quota.json"),
    future = 2400000000;
  const snapshot = {
    limitId: "codex",
    limitName: null,
    credits: null,
    rateLimitReachedType: null,
    planType: "pro",
    primary: { usedPercent: 100, windowDurationMins: 300, resetsAt: future },
    secondary: { usedPercent: 7, windowDurationMins: 10080, resetsAt: null },
    individualLimit: { limit: "100", used: "100", remainingPercent: 0, resetsAt: future },
  };
  const limits = {
    rateLimits: snapshot,
    rateLimitsByLimitId: null,
    accountId: null,
    rateLimitResetCredits: null,
  };
  const refresh = async (config) => {
    const log = join(root, "provider.log");
    const before = (await readFile(log, "utf8")).length;
    await writeFile(file, JSON.stringify(config));
    const r = await firstFrame(auth, "server.refreshProviders", { instanceId: "codex" });
    const row = r.value?.providers.find((p) => p.instanceId === "codex");
    assert.ok(row, JSON.stringify(r));
    const traffic = (await readFile(log, "utf8")).slice(before);
    assert.equal(traffic.includes('"account/rateLimits/read"'), !config.route);
    const { checkedAt, ...usage } = row.usageLimits;
    return usage;
  };
  const subject = async (label, config, runner, verify) => {
    const usage = await refresh(config);
    try {
      verify(usage);
    } catch (cause) {
      throw new Error(label + " " + JSON.stringify(usage), { cause });
    }
    await writeFile(join(root, "claude-calls"), "");
    await writeFile(join(root, "guide-calls"), "");
    await generate();
    const state = await settled();
    assert.equal(state.run, null, JSON.stringify(state));
    const call = JSON.parse(
      await readFile(join(root, runner === "claude" ? "claude-calls" : "guide-calls"), "utf8"),
    );
    seen[label] = {
      usage,
      selection: state.guide.modelSelection,
      model: call.args[call.args.indexOf("--model") + 1],
    };
  };
  await subject("Codex exhausted", { limits }, "claude", (u) =>
    assert.equal(u.windows.find((w) => w.id === "primary").usedPercent, 100),
  );
  await subject("failed quota refresh preserves windows", { error: true }, "claude", (u) =>
    assert.ok(u.windows.length),
  );
  await subject(
    "Codex credit cap with remaining plan",
    {
      limits: {
        ...limits,
        rateLimitsByLimitId: {
          codex: { ...snapshot, primary: { ...snapshot.primary, usedPercent: 0 } },
        },
      },
    },
    "codex",
    (u) => assert.equal(u.windows.find((w) => w.id === "individual").usedPercent, 100),
  );
  await subject(
    "Codex expired quota",
    {
      limits: {
        ...limits,
        rateLimits: { ...snapshot, primary: { ...snapshot.primary, resetsAt: 1000 } },
      },
    },
    "codex",
    (u) =>
      assert.equal(u.windows.find((w) => w.id === "primary").resetsAt, "1970-01-01T00:16:40.000Z"),
  );
  await subject(
    "Codex custom endpoint skips quota",
    { limits, route: { openai_base_url: "https://local.example/api" } },
    "codex",
    (u) => assert.equal(u.unavailable.reason, "unsupported"),
  );
  const invalid = await refresh({
    limits: {
      ...limits,
      rateLimits: { ...snapshot, individualLimit: { remainingPercent: 0, resetsAt: future } },
    },
  });
  assert.match(invalid.unavailable.message, /-32602/);
  seen["invalid quota response"] = invalid;
  const credit = {
    status: "available",
    expiresAt: future,
    grantedAt: 1700000000,
    id: "one",
    resetType: "codexRateLimits",
  };
  const monthly = await refresh({
    limits: {
      ...limits,
      rateLimits: { ...snapshot, planType: "free", primary: { usedPercent: 115 }, secondary: null },
      rateLimitResetCredits: { availableCount: 1, credits: [credit] },
    },
  });
  assert.equal(monthly.resetCredits.availableCount, 1);
  assert.equal(monthly.windows.find((w) => w.id === "primary").kind, "monthly");
  seen["monthly allowance and reset credits"] = monthly;
  await rm(file);
}
