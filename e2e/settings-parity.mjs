// Compare saved model and general settings through the public RPC, including a restart.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";

const firstModel = {
  instanceId: "codex",
  model: "gpt-5",
  options: [{ id: "reasoningEffort", value: "high" }],
};
const secondModel = { instanceId: "codex", model: "gpt-5-mini" };
const favorite = { provider: "codex", model: "gpt-5" };
const migration = {
  favorites: [favorite],
  providerModelPreferences: { codex: { hiddenModels: [], modelOrder: ["gpt-5"] } },
};
const hidden = { codex: { hiddenModels: ["gpt-5-mini"], modelOrder: ["gpt-5-mini", "gpt-5"] } };
const worktrees = ["/fixture/worktrees", "/fixture/worktrees-other"];
const updates = [
  [
    {
      defaultModelSelection: firstModel,
      fallbackModelSelection: firstModel,
      speechPostProcessingModelSelection: firstModel,
    },
  ],
  [
    {
      defaultModelSelection: { provider: "codex", model: " gpt-5-mini ", options: null },
      fallbackModelSelection: null,
    },
    { defaultModelSelection: secondModel, fallbackModelSelection: null },
  ],
  [{ defaultModelSelection: null }],
  [{ defaultModelSelection: secondModel }],
  [{ textGenerationModelSelection: firstModel }],
  [
    { textGenerationModelSelection: { options: [{ id: "review", value: true }] } },
    {
      textGenerationModelSelection: {
        ...firstModel,
        options: [...firstModel.options, { id: "review", value: true }],
      },
    },
  ],
  [
    { textGenerationModelSelection: { options: [] } },
    {
      textGenerationModelSelection: { instanceId: firstModel.instanceId, model: firstModel.model },
    },
  ],
  [
    { textGenerationModelSelection: { model: secondModel.model } },
    { textGenerationModelSelection: secondModel },
  ],
  [{ migrateModelPreferences: migration }, migration],
  [{ favorites: [] }],
  [{ setModelFavorites: [{ ...favorite, favorite: true }] }, { favorites: [favorite] }],
  [{ setModelFavorites: [{ ...favorite, favorite: false }] }, { favorites: [] }],
  [{ migrateModelPreferences: migration }, { favorites: [] }],
  [
    {
      setModelsHidden: [{ provider: "codex", model: secondModel.model, hidden: true }],
      setProviderModelOrder: {
        provider: "codex",
        modelOrder: [secondModel.model, firstModel.model],
      },
    },
    { providerModelPreferences: hidden },
  ],
  [
    { worktreesDirectory: " " + worktrees[0] + " " },
    { worktreesDirectory: worktrees[0], previousWorktreesDirectories: [] },
  ],
  [
    { worktreesDirectory: worktrees[1] },
    { worktreesDirectory: worktrees[1], previousWorktreesDirectories: [worktrees[0]] },
  ],
  [
    { idleCompaction: "beforeCacheExpires" },
    { idleCompaction: "beforeCacheExpires", compactIdleThreads: true },
  ],
  [{ compactIdleThreads: false }, { idleCompaction: "onReturn", compactIdleThreads: false }],
  [
    {
      pullRequestMergeMethod: "squash",
      hiddenThreadTags: ["docs"],
      snoozePresets: [{ kind: "after", minutes: 30 }],
    },
  ],
  [{ offeredSourceControlProviders: { github: true } }],
  [
    { offeredSourceControlProviders: { gitlab: false } },
    { offeredSourceControlProviders: { github: true, gitlab: false } },
  ],
  [{ speechProjectCustomWords: [{ term: "TiDB", aliases: ["T I D B"] }] }],
  [
    {
      storageCleanup: { worktreeAfterDays: 3 },
      worktreeCleanup: { mode: "custom", rules: { worktreeOnMerge: true } },
    },
    {
      worktreeCleanup: {
        mode: "custom",
        rules: {
          worktreeKeepWhen: "uncommitted-changes",
          worktreeAfterDays: 3,
          worktreeSettledAfterDays: null,
          worktreeOnMerge: true,
          worktreeOnDelete: false,
          worktreeUnchanged: false,
        },
      },
    },
  ],
  [{ usageModelAliases: { a: "model-a", b: "model-b" } }],
  [{ usageModelAliases: { a: null } }, { usageModelAliases: { b: "model-b" } }],
  [
    {
      usagePriceOverrides: {
        "gpt-5": { inputCostPerMillionTokens: 5, outputCostPerMillionTokens: 20 },
      },
    },
  ],
  [{ usagePriceOverrides: { "gpt-5": null } }, { usagePriceOverrides: {} }],
];
for (const binary of process.argv.slice(2)) {
  const dir = await mkdtemp(join(tmpdir(), "t3-settings-parity-"));
  let saved;
  try {
    await mkdir(join(dir, "userdata"));
    await writeFile(
      join(dir, "userdata", "settings.json"),
      JSON.stringify({
        defaultModelSelection: { provider: "codex", model: "gpt-5-mini", options: null },
      }),
    );
    for (const restart of [false, true]) {
      await withServer(binary, dir, async (_, _get, auth) => {
        const ws = await connect(auth);
        const getSettings = async () => (await ws.call("server.getSettings", {})).value;
        try {
          if (restart) {
            assert.deepEqual(await getSettings(), saved);
            return;
          }
          assert.deepEqual((await getSettings()).defaultModelSelection, secondModel);
          const changes = ws.stream("subscribeServerConfig", {});
          await until(() => changes.list.some((v) => v.type === "snapshot"), "settings snapshot");
          for (const [patch, expected = patch] of updates) {
            const result = await ws.call("server.updateSettings", { patch });
            assert.equal(result._tag, "Success", JSON.stringify({ patch, cause: result.cause }));
            for (const [key, value] of Object.entries(expected))
              assert.deepEqual(result.value[key], value, key);
          }
          await until(
            () =>
              changes.list.some(
                (v) =>
                  v.type === "settingsUpdated" &&
                  v.payload.settings.defaultModelSelection?.options?.[0]?.value === "high",
              ),
            "updated default model broadcast",
          );
          changes.stop();
          saved = await getSettings();
          for (const patch of [{ defaultRuntimeMode: "invalid" }, { defaultModelSelection: {} }]) {
            const invalid = await ws.call("server.updateSettings", { patch });
            assert.equal(invalid._tag, "Failure", JSON.stringify(patch));
            assert.deepEqual(await getSettings(), saved);
          }
        } finally {
          ws.close();
        }
      });
    }
    console.log(binary + " matches settings updates and persistence after restart");
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
