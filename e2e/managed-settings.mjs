// Run inside an isolated Linux container with the fixture policy mounted at /etc/t3code/policy.json.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, withServer } from "./server-fixture.mjs";

const [binary] = process.argv.slice(2);
const dir = await mkdtemp(join(tmpdir(), "t3-managed-settings-"));
const file = join(dir, "userdata", "settings.json");
const storedModel = { instanceId: "codex", model: "stored" };
const lock = { instanceId: "codex", model: "locked" };
try {
  await mkdir(join(dir, "userdata"));
  await writeFile(file, JSON.stringify({ defaultModelSelection: storedModel }));
  for (const restart of [false, true]) {
    await withServer(binary, dir, async (_, _get, auth) => {
      const socket = await connect(auth);
      try {
        const success = async (method, input) => {
          const result = await socket.call(method, input);
          assert.equal(result._tag, "Success", JSON.stringify(result));
          return result.value;
        };
        const config = await success("server.getConfig", {});
        assert.deepEqual(config.settings.defaultModelSelection, lock);
        assert.equal(config.settings.defaultRuntimeMode, restart ? "full-access" : "auto");
        assert.ok(config.managedPolicy.lockedSettings.includes("defaultModelSelection"));
        if (restart) return;
        const conflicting = { instanceId: "codex", model: "other" };
        for (const patch of [
          { defaultModelSelection: storedModel },
          { projectSettingsOverrides: { p: { defaultModelSelection: conflicting } } },
        ]) {
          const result = await socket.call("server.updateSettings", { patch });
          assert.equal(result._tag, "Failure");
          assert.equal(result.cause[0].error.operation, "write-managed-setting");
          assert.equal(result.cause[0].error.managedSetting, "defaultModelSelection");
        }
        const allowed = await success("server.updateSettings", {
          patch: {
            defaultModelSelection: lock,
            defaultRuntimeMode: "full-access",
            branchNamePrefix: "fixture",
          },
        });
        assert.deepEqual(allowed.defaultModelSelection, lock);
        assert.equal(allowed.defaultRuntimeMode, "full-access");
        const disk = JSON.parse(await readFile(file, "utf8"));
        assert.deepEqual(disk.defaultModelSelection, storedModel);
        assert.equal(disk.defaultRuntimeMode, "full-access");
      } finally {
        socket.close();
      }
    });
  }
} finally {
  await rm(dir, { recursive: true, force: true });
}
