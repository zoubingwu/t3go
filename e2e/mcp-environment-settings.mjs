// Exercise preference persistence across two server versions through the public MCP endpoint.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, readFile, writeFile, rm } from "node:fs/promises";
import { join, resolve } from "node:path";
import { tmpdir } from "node:os";
import { withServer, firstFrame } from "./server-fixture.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
const [upstream, native] = process.argv.slice(2).map((p) => resolve(p));
const dir = await mkdtemp(join(tmpdir(), "t3-prefs-"));
const read = "t3_environment_read",
  write = "t3_environment_preferences_update";
async function exercise(binary, restart, home) {
  await mkdir(home);
  const records = {};
  let before;
  await withServer(
    binary,
    home,
    async (db, get, auth) => {
      const full = await mcpClient(auth, "full-access"),
        reader = await mcpClient(auth, "read-only"),
        limited = await mcpClient(auth, "auto");
      const descriptor = await (await get("/.well-known/t3/environment")).json();
      async function call(label, name, args, token = full, failed = false, headers = {}) {
        const result = await outsideCall(auth.base, token, name, args, headers);
        assert.equal(result?.isError, failed, label + " " + result?.content[0].text);
        records[label] = result.content[0].text.replaceAll(descriptor.environmentId, "<env>");
        if (!failed) assert.deepEqual(JSON.parse(result.content[0].text), result.structuredContent);
        return result.structuredContent;
      }
      const first = await call("initial", read, {}, reader);
      assert.deepEqual(first.platform, descriptor.platform);
      assert.equal(first.label, descriptor.label);
      await call("same environment", read, { environmentId: descriptor.environmentId }, reader);
      await call("read only write", write, {}, reader, true);
      await call("limited write", write, {}, limited, true);
      await call("plan write", write, {}, full, true, { "T3-Mode-Limit": "full-access/plan" });
      await call("unknown field", write, { theme: true }, full, true);
      await call("bad profile", write, { backgroundActivity: { profile: "fast" } }, full, true);
      await call("missing profile", write, { backgroundActivity: {} }, full, true);
      await call(
        "bad style",
        write,
        { sourceControlWritingStyle: { mode: "bad", followChangeRequestTemplates: "yes" } },
        full,
        true,
      );
      const keys = [
        "automaticGitFetchInterval",
        "providerHealthRefreshInterval",
        "backgroundActivityProfile",
        "backgroundActivity",
        "sourceControlWritingStyle",
        "defaultThreadEnvMode",
        "newWorktreesStartFromOrigin",
        "enableProviderUpdateChecks",
      ];
      async function stored() {
        const raw = JSON.parse(
          await readFile(join(home, "userdata/settings.json"), "utf8").catch(() => "{}"),
        );
        return Object.fromEntries(
          keys.filter((k) => Object.hasOwn(raw, k)).map((k) => [k, raw[k]]),
        );
      }
      for (const [label, patch] of [
        ["empty", {}],
        [
          "update",
          {
            defaultThreadEnvMode: "worktree",
            newWorktreesStartFromOrigin: false,
            enableProviderUpdateChecks: false,
            backgroundActivity: { profile: "performance" },
            sourceControlWritingStyle: {
              customInstructions: "  \u63cf\u8ff0 changes  ",
              mode: "custom",
              followChangeRequestTemplates: false,
            },
          },
        ],
        [
          "battery",
          {
            backgroundActivity: { profile: "battery-saver" },
            sourceControlWritingStyle: { mode: "conventional_commits" },
          },
        ],
        ["balanced", { backgroundActivity: { profile: "balanced" } }],
        [
          "clear",
          { defaultThreadEnvMode: null, sourceControlWritingStyle: { customInstructions: "" } },
        ],
        [
          "long instructions",
          { sourceControlWritingStyle: { customInstructions: "📝".repeat(4001) } },
        ],
      ]) {
        const prefs = await call(label, write, patch);
        records[label + " file"] = await stored();
        assert.deepEqual((await call(label + " read", read, {}, reader)).preferences, prefs);
      }
      for (const [label, patch] of [
        [
          "custom rates",
          {
            backgroundActivity: {
              profile: "custom",
              baseProfile: "performance",
              overrides: { automaticGitFetchInterval: 1234.12345678, pauseWhenOnBattery: true },
            },
          },
        ],
        ["legacy edit", { providerHealthRefreshInterval: 60000 }],
        [
          "replace overrides",
          { backgroundActivity: { overrides: { pauseWhenHostLocked: false } } },
        ],
        [
          "preset overrides legacy",
          {
            backgroundActivity: { profile: "battery-saver" },
            backgroundActivityProfile: "performance",
            automaticGitFetchInterval: 289,
          },
        ],
        [
          "clear style instructions",
          {
            sourceControlWritingStyle: { followChangeRequestTemplates: true },
            newWorktreesStartFromOrigin: true,
            defaultThreadEnvMode: "local",
          },
        ],
        ["legacy preset", { backgroundActivityProfile: "performance" }],
        [
          "legacy custom preset",
          { backgroundActivityProfile: "battery-saver", automaticGitFetchInterval: 301 },
        ],
        [
          "invalid duration",
          { backgroundActivity: { overrides: { hostPowerMonitorActiveInterval: "later" } } },
        ],
        ["invalid style", { sourceControlWritingStyle: { mode: "invalid" } }],
        ["zero duration", { automaticGitFetchInterval: "NaN" }],
        ["restore preset", { backgroundActivity: { profile: "balanced" } }],
      ]) {
        const reply = await firstFrame(auth, "server.updateSettings", { patch });
        if (label.startsWith("invalid")) {
          assert.equal(reply._tag, "Failure", label);
          records["rpc " + label] = reply.cause;
          continue;
        }
        assert.equal(reply._tag, "Success", label + " " + JSON.stringify(reply.cause));
        records["rpc " + label] = Object.fromEntries(
          keys.filter((k) => Object.hasOwn(reply.value, k)).map((k) => [k, reply.value[k]]),
        );
        records["rpc " + label + " file"] = await stored();
      }
      before = (await call("final", read, {})).preferences;
      assert.equal(before.sourceControlWritingStyle.truncated, true);
      assert.equal([...before.sourceControlWritingStyle.customInstructions].length, 4000);
    },
    { PATH: "/usr/bin:/bin" },
  );
  await withServer(
    restart,
    home,
    async (db, get, auth) => {
      const token = await mcpClient(auth, "read-only");
      assert.deepEqual(
        (await outsideCall(auth.base, token, read, {})).structuredContent.preferences,
        before,
      );
    },
    { PATH: "/usr/bin:/bin" },
  );
  const saved = join(home, "userdata/settings.json");
  const legacy = JSON.parse(await readFile(saved, "utf8"));
  legacy.backgroundActivityProfile = "performance";
  legacy.automaticGitFetchInterval = 39000;
  legacy.sourceControlWritingStyle = "  keep this style  ";
  await writeFile(saved, JSON.stringify(legacy));
  await withServer(
    binary,
    home,
    async (db, get, auth) => {
      const token = await mcpClient(auth, "full-access");
      const result = await outsideCall(auth.base, token, write, {
        sourceControlWritingStyle: { followChangeRequestTemplates: false },
      });
      assert.equal(result.isError, false, result.content[0].text);
      assert.equal(result.structuredContent.backgroundActivity.profile, "custom");
      records["legacy string style"] = result.structuredContent.sourceControlWritingStyle;
      assert.equal(records["legacy string style"].customInstructions, "keep this style");
    },
    { PATH: "/usr/bin:/bin" },
  );
  return records;
}
try {
  const original = await exercise(upstream, native, join(dir, "original"));
  const go = await exercise(native, upstream, join(dir, "go"));
  for (const key of Object.keys(original)) assert.deepEqual(go[key], original[key], key);
  console.log(
    Object.keys(original).length +
      " environment settings observations and both restart directions matched",
  );
} finally {
  await rm(dir, { recursive: true, force: true });
}
