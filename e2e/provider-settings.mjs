// Compare instance settings across client capabilities and persisted secret formats.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { connect, withServer } from "./server-fixture.mjs";

const reference = { provider: "personal", reference: "fixture/item" };
const marker = "••••••";
async function exercise(binary, dir) {
  const data = path.join(dir, "userdata");
  const slots = path.join(data, "secrets");
  await mkdir(slots, { recursive: true });
  const part = (s) => Buffer.from(s).toString("base64url");
  await writeFile(path.join(slots, "provider-config-" + ["saved", "opencode", "serverPassword"].map(part).join("-") + ".bin"), "saved-password");
  await writeFile(path.join(data, "settings.json"), JSON.stringify({
    providerInstances: {
      alpha: { driver: "opencode", displayName: " Alpha ", config: { enabled: false, serverPassword: "inline-password", retained: true },
        environment: [
          { name: "PLAIN", value: "x" }, { name: "MASK", sensitive: true, value: "inline-variable" },
          { name: "REFERENCE", secret: reference }, { name: "MISSING", sensitive: true, valueRedacted: true },
        ] },
      future: { driver: "unregistered", config: ["opaque"] },
      saved: { driver: "opencode", config: { serverPassword: marker } },
      missing: { driver: "opencode", config: { serverPassword: marker } },
      referenced: { driver: "opencode", config: { serverPassword: reference } },
      hosts: { driver: "antigravity", config: { apiKey: { a: "literal-key", b: reference } } },
    },
  }));
  return withServer(binary, dir, async (_, http, auth) => {
    const seen = {};
    for (const references of [false, true]) {
      const ws = await connect(auth, references ? ["settingsSecretReferences"] : []);
      try {
        for (const method of ["server.getSettings", "server.getConfig"]) {
          const response = await ws.call(method, {});
          assert.equal(response._tag, "Success");
          const instances = (response.value.settings ?? response.value).providerInstances;
          assert.equal(instances.missing.config.serverPassword, "");
          assert.equal(instances.saved.config.serverPassword, marker);
          assert.deepEqual(instances.referenced.config.serverPassword, references ? reference : marker);
          assert.equal(instances.alpha.environment[1].value, "");
          assert.equal(instances.alpha.environment[1].valueRedacted, true);
          for (const secret of ["saved-password", "inline-password", "inline-variable", "literal-key"])
            assert.ok(!JSON.stringify(instances).includes(secret));
          seen[method + "-" + references] = instances;
        }
      } finally {
        ws.close();
      }
    }
    return seen;
  });
}
const root = await mkdtemp(path.join(tmpdir(), "t3-instances-"));
try {
  const expected = await exercise(process.argv[2], path.join(root, "official"));
  const got = await exercise(process.argv[3], path.join(root, "go"));
  assert.deepEqual(got, expected);
  console.log(Object.keys(got).length + " matching instance settings snapshots");
} finally {
  await rm(root, { recursive: true, force: true });
}
