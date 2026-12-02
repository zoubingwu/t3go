import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { firstFrame, until, withServer } from "./server-fixture.mjs";

async function exercise(binary) {
  const root = await mkdtemp(join(tmpdir(), "t3go-credit-"));
  try {
    const env = await peerProvider(root);
    env.PATH = join(root, "bin");
    const mode = join(root, "redeem");
    env.T3GO_FIXTURE_REDEEM = mode;
    const commands = () =>
      readFileSync(env.T3GO_FIXTURE_LOG, "utf8").trim().split("\n").filter(Boolean).map(JSON.parse);
    const calls = () =>
      commands()
        .filter(([m]) => m === "account/rateLimitResetCredit/consume")
        .map(([, p]) => p);
    const config = (driver, enabled, fields = {}) => ({ driver, enabled, config: fields });
    await mkdir(join(root, "userdata"));
    await writeFile(
      join(root, "userdata/settings.json"),
      JSON.stringify({
        providerInstances: {
          shadow: config("codex", true),
          separate: config("codex", true, { homePath: join(root, "separate") }),
          off: config("codex", false),
          missing: config("codex", true, { binaryPath: "absent-codex" }),
          other: config("cursor", true),
        },
      }),
    );
    const seen = {};
    await withServer(
      binary,
      root,
      async (db, get, auth) => {
        const redeem = (payload) => firstFrame(auth, "provider.consumeResetCredit", payload);
        for (const [label, input] of Object.entries({
          missingCLI: { instanceId: "missing" },
          unknown: { instanceId: "absent" },
          disabled: { instanceId: "off" },
          unsupported: { instanceId: "other" },
          claudeEmpty: { instanceId: "claudeAgent" },
          absentSource: { sourceId: "absent", accountId: "acct", creditId: "credit" },
          empty: {},
          blank: { instanceId: " " },
          badCredit: { instanceId: "codex", creditId: " " },
          incompleteSource: { sourceId: "hub", accountId: "acct" },
          nullableCredit: { instanceId: "off", creditId: null },
          sourceExtra: { instanceId: "off", sourceId: "absent", accountId: "a", creditId: "c" },
        }))
          seen[label] = await redeem(input);
        for (const outcome of [
          "noCredit",
          "nothingToReset",
          "alreadyRedeemed",
          "reset",
          "error",
          "error",
          "noCredit",
        ]) {
          const before = calls().length;
          await writeFile(mode, outcome);
          const r = await redeem({
            instanceId: before === 5 ? "shadow" : "codex",
            creditId: "unused-by-codex",
          });
          seen["redemption " + before] = r;
          assert.equal(calls().length, before + 1);
          const params = calls().at(-1);
          assert.deepEqual(Object.keys(params), ["idempotencyKey"]);
          assert.match(params.idempotencyKey, /^[a-f0-9-]{36}$/i);
          if (before > 0)
            assert.equal(
              params.idempotencyKey === calls().at(-2).idempotencyKey,
              before === 5 || before === 6,
            );
        }
        await writeFile(mode, "invalid");
        seen.invalidReply = await redeem({ instanceId: "codex" });
        await writeFile(mode, "noCredit");
        const before = calls().length;
        await writeFile(mode + ".gate", "");
        const a = redeem({ instanceId: "codex" });
        await until(() => calls().length === before + 1, "first redemption");
        const b = redeem({ instanceId: "shadow" }),
          c = redeem({ instanceId: "separate" });
        await until(() => calls().length === before + 2, "independent account");
        await rm(mode + ".gate");
        seen.concurrent = await Promise.all([a, b, c]);
        assert.equal(calls().length, before + 3);
        assert.equal(
          new Set(
            calls()
              .slice(before)
              .map((p) => p.idempotencyKey),
          ).size,
          3,
        );
        for (const scope of ["orchestration:read", "providers:manage"]) {
          db.prepare("UPDATE auth_sessions SET scopes=?").run(JSON.stringify([scope]));
          seen[scope] = await redeem({ instanceId: "absent" });
        }
      },
      env,
    );
    return seen;
  } finally {
    await rm(root, { recursive: true, force: true });
  }
}
const [upstream, native] = process.argv.slice(2).map((p) => resolve(p));
const official = await exercise(upstream);
const go = await exercise(native);
for (const key of Object.keys(official)) assert.deepEqual(go[key], official[key], key);
console.log(Object.keys(official).length + " reset credit observations matched.");
