import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, withServer } from "./server-fixture.mjs";

const gitlab = { domains: ["gitlab.example.invalid"], account: null };
for (const binary of process.argv.slice(2)) {
  const dir = await mkdtemp(join(tmpdir(), "t3-gitlab-settings-"));
  try {
    for (const restart of [false, true]) {
      await withServer(binary, dir, async (_, _get, auth) => {
        const ws = await connect(auth);
        try {
          if (!restart) {
            const patch = (hosts) =>
              ws.call("server.updateSettings", { patch: { sourceControlHosts: hosts } });
            assert.equal((await patch({ gitlab: { domains: gitlab.domains } }))._tag, "Success");
            const mixed = await patch({ gitlab: { account: null }, github: { tokens: {} } });
            assert.equal(mixed._tag, "Success", JSON.stringify(mixed));
            assert.deepEqual(mixed.value.sourceControlHosts.gitlab, gitlab);
          }
          const settings = await ws.call("server.getSettings", {});
          assert.equal(settings._tag, "Success");
          assert.deepEqual(settings.value.sourceControlHosts.gitlab, gitlab);
        } finally {
          ws.close();
        }
      });
    }
    console.log(binary + " preserves GitLab settings alongside GitHub");
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
