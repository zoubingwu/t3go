import assert from "node:assert/strict";
import { mkdir, readFile, stat, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { guideQuotaCases } from "./github-guide-quota.mjs";
import { firstFrame } from "./server-fixture.mjs";

export async function guideClaudeFixture(root, base, repo) {
  const home = join(root, "claude-home");
  await mkdir(home);
  await mkdir(join(base, "userdata"), { recursive: true });
  await writeFile(
    join(home, "settings.json"),
    JSON.stringify({
      permissions: { allow: ["Bash"], deny: ["Read(.env)"], additionalDirectories: ["/tmp"] },
      env: { FIRST: "1", OVERRIDE: "user" },
    }),
  );
  await writeFile(
    join(repo, "guide-settings.json"),
    JSON.stringify({
      permissions: { defaultMode: "bypassPermissions", deny: ["Read(.env)", "Read(secret)"] },
      env: { OVERRIDE: "launch" },
    }),
  );
  await writeFile(
    join(base, "userdata/settings.json"),
    JSON.stringify({
      textGenerators: {
        writing: { kind: "openaiCompatible", enabled: true, baseUrl: "http://127.0.0.1:1" },
      },
      providerInstances: {
        missingClaude: {
          driver: "claudeAgent",
          enabled: true,
          config: { binaryPath: join(root, "absent-claude") },
        },
        claudeAgent: {
          driver: "claudeAgent",
          enabled: true,
          config: {
            homePath: home,
            binaryPath: join(root, "claude"),
            launchArgs: "--settings ./guide-settings.json",
          },
        },
      },
    }),
  );
  const cli = await readFile(
    new URL("./fixtures/claude-review-guide.mjs", import.meta.url),
    "utf8",
  );
  await writeFile(join(root, "claude.mjs"), cli);
  await writeFile(
    join(root, "claude"),
    '#!/bin/sh\nexec "' + process.execPath + '" "' + join(root, "claude.mjs") + '" "$@"\n',
    { mode: 0o755 },
  );
}

export async function guideClaudeCases(root, auth, generate, settled, seen) {
  const model = {
    instanceId: "claudeAgent",
    model: "opus",
    options: [
      { id: "effort", value: "high" },
      { id: "fastMode", value: true },
    ],
  };
  const updated = await firstFrame(auth, "server.updateSettings", {
    patch: { reviewGuideModelSelection: model },
  });
  assert.equal(updated._tag, "Success", JSON.stringify(updated));
  const calls = join(root, "claude-calls");
  for (const mode of ["normal", "legacy", "error", "malformed", "invalid"]) {
    await writeFile(calls, "");
    await writeFile(join(root, "claude-behavior"), mode);
    assert.equal((await generate()).value.run._tag, "Running");
    const result = await settled();
    const entries = (await readFile(calls, "utf8"))
      .trim()
      .split("\n")
      .filter(Boolean)
      .map(JSON.parse);
    assert.equal(entries.length, mode === "legacy" ? 2 : 1, JSON.stringify(result));
    for (const {
      file,
      privateSettings,
      prompt,
      settings,
      entrypoint,
      inheritedSession,
    } of entries) {
      assert.ok(privateSettings);
      assert.equal(entrypoint, "t3-code");
      assert.equal(inheritedSession, null);
      assert.equal(await stat(file).catch(() => null), null);
      assert.deepEqual(settings.permissions, { deny: ["Read(.env)", "Read(secret)"] });
      assert.deepEqual(settings.env, { FIRST: "1", OVERRIDE: "launch" });
      assert.equal(settings.disableAllHooks, true);
      assert.ok(prompt.includes("Explain ownership."));
    }
    if (mode === "normal" || mode === "legacy") {
      assert.equal(result.run, null, JSON.stringify(result));
      assert.deepEqual(result.guide.modelSelection, model);
      seen["Claude " + mode] = entries.map(({ args, settings }) => ({ args, settings }));
    } else {
      assert.equal(result.run._tag, "Failed");
      seen["Claude " + mode] = { ...result.run, failedAt: "<time>" };
    }
  }
  const sourceModel = {
    instanceId: "claudeAgent",
    model: "opus",
    options: [{ id: "effort", value: "ultracode" }],
  };
  const writer = await firstFrame(auth, "server.updateSettings", {
    patch: { reviewGuideModelSelection: null, sourceControlWriterModelSelection: sourceModel },
  });
  assert.equal(writer._tag, "Success", JSON.stringify(writer));
  await writeFile(calls, "");
  await writeFile(join(root, "claude-behavior"), "normal");
  await generate();
  const viaWriter = await settled();
  assert.deepEqual(viaWriter.guide.modelSelection, sourceModel);
  const { args, settings } = JSON.parse(await readFile(calls, "utf8"));
  seen["Claude via source control writer"] = { args, settings };
  const generatorModel = { instanceId: "writing", model: "writer" };
  const missing = { instanceId: "missingClaude", model: "opus" };
  const patchSettings = async (patch) => {
    const result = await firstFrame(auth, "server.updateSettings", { patch });
    assert.equal(result._tag, "Success", JSON.stringify(result));
  };
  for (const [label, review, writer, preferred, runner] of [
    ["generator rejected for guide", generatorModel, sourceModel, sourceModel, "claude"],
    ["generator writer fallback", null, generatorModel, generatorModel, "codex"],
    ["missing executable fallback", missing, null, missing, "codex"],
  ]) {
    await patchSettings({
      reviewGuideModelSelection: review,
      sourceControlWriterModelSelection: writer,
    });
    await writeFile(join(root, "guide-calls"), "");
    await writeFile(calls, "");
    await writeFile(join(root, "answer"), JSON.stringify({ stops: [] }));
    await generate();
    const result = await settled();
    assert.equal(result.run, null, JSON.stringify(result));
    assert.deepEqual(result.guide.modelSelection, preferred);
    const file = runner === "codex" ? join(root, "guide-calls") : calls;
    const { args } = JSON.parse(await readFile(file, "utf8"));
    seen[label] = {
      preferred: result.guide.modelSelection,
      model: args[args.indexOf("--model") + 1],
    };
  }
  await patchSettings({
    reviewGuideModelSelection: { instanceId: "codex", model: "gpt-6-luna" },
    sourceControlWriterModelSelection: null,
  });
  await guideQuotaCases(root, auth, generate, settled, seen);
  const disabled = { enabled: false };
  await patchSettings({
    reviewGuideModelSelection: null,
    sourceControlWriterModelSelection: generatorModel,
    projectSettingsOverrides: {
      local: {
        providerInstances: { codex: disabled, claudeAgent: disabled, missingClaude: disabled },
      },
    },
  });
  await generate();
  const unavailable = (await settled()).run;
  assert.match(unavailable.detail, /None is ready/);
  seen["no project investigator"] = unavailable.detail;
  await patchSettings({
    sourceControlWriterModelSelection: sourceModel,
    projectSettingsOverrides: { local: null },
  });
  await writeFile(join(root, "repo", "guide-settings.json"), "broken");
  await writeFile(calls, "");
  await generate();
  const failure = (await settled()).run;
  assert.equal(failure._tag, "Failed");
  assert.equal(await readFile(calls, "utf8"), "");
  seen["Claude invalid launch settings"] = JSON.parse(
    JSON.stringify({ ...failure, failedAt: "<time>" }).replaceAll(root, "<root>"),
  );
}
