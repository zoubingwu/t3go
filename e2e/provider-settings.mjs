// Compare instance settings across client capabilities and persisted secret formats.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, readdir, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";

const reference = { provider: "personal", reference: "fixture/item" };
const marker = "••••••";
async function exercise(binary, nextBinary, dir) {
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
  const observations = await withServer(binary, dir, async (db, http, auth) => {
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
    const a = await connect(auth), b = await connect(auth, ["settingsSecretReferences"]);
    try {
      const update = (patch, providerInstanceMutation, socket = a) =>
        socket.call("server.updateSettings", { patch, providerInstanceMutation });
      const mutate = (operation, instanceId, instance, socket) =>
        update({}, { operation, instanceId, instance }, socket);
      const dataFiles = async () => Object.fromEntries(await Promise.all(
        (await readdir(slots)).filter(key => key.startsWith("provider-")).sort()
          .map(async key => [key, await readFile(path.join(slots, key), "utf8")]),
      ));
      const instances = reply => {
        assert.equal(reply._tag, "Success", JSON.stringify(reply.cause));
        return reply.value.providerInstances;
      };
      const disk = async () => JSON.parse(await readFile(path.join(data, "settings.json"), "utf8"));
      const echo = seen["server.getSettings-false"];
      seen.echo = instances(await update({ providerInstances: echo }));
      seen.echoFiles = await dataFiles();
      seen.echoDisk = (await disk()).providerInstances;
      const spec = { driver: "opencode", environment: [{ name: "SENSITIVE", value: " fresh ", sensitive: true }],
        config: { enabled: true, serverPassword: "new-password" } };
      const streams = [a, b].map(ws => ws.stream("subscribeServerConfig", {}));
      for (const stream of streams) await until(() => stream.list.some(v => v.type === "snapshot"), "initial provider configuration");
      const duplicate = await Promise.all([a, b].map(ws => mutate("create", "new", spec, ws)));
      seen.concurrent = duplicate.map(r => r._tag).sort();
      assert.deepEqual(seen.concurrent, ["Failure", "Success"]);
      const problem = duplicate.find(r => r._tag === "Failure").cause[0].error;
      seen.duplicate = { ...problem, settingsPath: path.basename(problem.settingsPath) };
      const created = instances(duplicate.find(r => r._tag === "Success")).new;
      seen.created = created;
      for (const [index, stream] of streams.entries()) {
        const fields = await until(() =>
          stream.list.find(v => v.type === "settingsUpdated" && v.payload?.settings?.providerInstances?.new)
            ?.payload.settings.providerInstances, "published credential-safe provider change");
        seen["stream" + index] = fields;
        assert.deepEqual(fields.referenced.config.serverPassword, index === 1 ? reference : marker);
        stream.stop();
      }
      seen.saved = await dataFiles();
      assert.ok(Object.values(seen.saved).includes("new-password"));
      assert.ok(!JSON.stringify(await disk()).includes("new-password"));
      seen.echoReference = (await disk()).providerInstances.referenced;
      seen.renamed = instances(await update({ providerInstances: { future: echo.future } },
        { operation: "upsert", instanceId: "new", instance: { ...created, displayName: " Alias " } }));
      seen.replaced = await dataFiles();
      assert.deepEqual(Object.values(seen.replaced).sort(), [" fresh ", "new-password"]);
      const permissions = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
      try {
        db.prepare("UPDATE auth_sessions SET scopes='[]'").run();
        const limited = await connect(auth);
        try {
          seen.denied = (await mutate("remove", "new", undefined, limited)).cause;
        } finally {
          limited.close();
        }
      } finally {
        db.prepare("UPDATE auth_sessions SET scopes=?").run(permissions);
      }
      assert.ok(seen.denied, "instance changes require provider management permission");
      const badSlot = path.join(slots, "provider-env-" + part("new") + "-" + part("BAD") + ".bin");
      await mkdir(badSlot);
      try {
        const change = { driver: "opencode", config: { serverPassword: "rotate" },
          environment: [{ name: "BAD", value: "unwritable", sensitive: true }] };
        const reply = await mutate("upsert", "new", change);
        assert.equal(reply._tag, "Failure");
        const failure = reply.cause[0].error;
        seen.writeFailure = [failure._tag, failure.operation, failure.providerInstanceId ?? null, failure.environmentVariable ?? null];
      } finally {
        await rm(badSlot, { recursive: true });
      }
      assert.deepEqual(await dataFiles(), seen.replaced, "failed update must restore every secret slot");
      assert.deepEqual((await disk()).providerInstances.new, seen.renamed.new);
      seen.remove = instances(await mutate("remove", "new"));
      seen.removeAgain = instances(await mutate("remove", "new"));
      assert.deepEqual(await dataFiles(), {});
      seen.cleared = instances(await update({ providerInstances: {} }));
      assert.equal((await disk()).providerInstances, undefined);
      for (const [key, patch, mutation] of [
        ["bad-key", { providerInstances: { "bad id": { driver: "codex" } } }],
        ["bad-name", {}, { operation: "upsert", instanceId: "bad id", instance: { driver: "codex" } }],
        ["bad-env", {}, { operation: "upsert", instanceId: "new", instance: { driver: "codex", environment: [{ name: "0" }] } }],
        ["no-driver", { providerInstances: { new: { enabled: true } } }],
      ]) {
        const reply = await update(patch, mutation);
        seen[key] = reply.cause ?? reply.value.providerInstances;
      }
      seen.restart = instances(await mutate("create", "restart", spec));
      return seen;
    } finally {
      a.close();
      b.close();
    }
  });
  await withServer(nextBinary, dir, async (db, http, auth) => {
    const ws = await connect(auth);
    try {
      const reply = await ws.call("server.getSettings", {});
      assert.deepEqual(reply.value.providerInstances, observations.restart);
    } finally {
      ws.close();
    }
  });
  return observations;
}
const root = await mkdtemp(path.join(tmpdir(), "t3-instances-"));
try {
  const expected = await exercise(process.argv[2], process.argv[3], path.join(root, "official"));
  const got = await exercise(process.argv[3], process.argv[2], path.join(root, "go"));
  assert.deepEqual(got, expected);
  console.log(Object.keys(got).length + " matching provider settings, mutation and persistence observations");
} finally {
  await rm(root, { recursive: true, force: true });
}
