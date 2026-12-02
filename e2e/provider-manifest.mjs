// Compare published and cached model catalogs without relying on GitHub's live contents.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { createServer as httpServer } from "node:http";
import { createServer as httpsServer } from "node:https";
import { connect as tunnel } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";

const root = await mkdtemp(join(tmpdir(), "t3-manifest-"));
const path = "/pingdotgg/t3code/main/apps/server/src/provider/model-manifest.json";
const host = "raw.githubusercontent.com";
const cache = (dir) => join(dir, "userdata", "model-manifest.json");
const fetched = Date.now(),
  day = 24 * 60 * 60 * 1000;
function manifest(label, offset = 0) {
  return {
    version: 1,
    updatedAt: new Date(fetched + offset).toISOString(),
    currentModels: {},
    compatibility: [],
    providers: {
      claudeAgent: {
        defaults: { chat: label },
        profiles: {},
        models: [
          {
            slug: label,
            name: label,
            status: "current",
            releasedAt: new Date(fetched - day).toISOString(),
          },
        ],
      },
    },
  };
}
async function startProxy() {
  const cert = join(root, "ca.pem"),
    key = join(root, "key.pem");
  execFileSync(
    "openssl",
    [
      "req",
      "-newkey",
      "rsa:2048",
      "-nodes",
      "-x509",
      "-subj",
      "/CN=" + host,
      "-addext",
      "subjectAltName=DNS:" + host,
      "-days",
      "2",
      "-keyout",
      key,
      "-out",
      cert,
    ],
    { stdio: "ignore" },
  );
  const state = { doc: null, hits: 0, status: 200 };
  const endpoint = httpsServer(
    { cert: await readFile(cert), key: await readFile(key) },
    (req, res) => {
      if (req.url !== path) {
        res.writeHead(404).end();
        return;
      }
      assert.equal(req.method, "GET");
      assert.equal(req.headers.authorization, undefined);
      assert.equal(req.headers.cookie, undefined);
      state.hits++;
      res
        .writeHead(state.status, { "content-type": "application/json" })
        .end(JSON.stringify(state.doc));
    },
  );
  const proxy = httpServer((req, res) => res.writeHead(404).end());
  const sockets = new Set();
  proxy.on("connection", (s) => {
    sockets.add(s);
    s.on("close", () => sockets.delete(s));
  });
  proxy.on("connect", (req, socket, head) => {
    socket.on("error", () => {});
    if (req.url !== host + ":443") {
      socket.end("HTTP/1.1 502 Bad Gateway\r\n\r\n");
      return;
    }
    const dest = tunnel(endpoint.address().port, "127.0.0.1", () => {
      socket.write("HTTP/1.1 200 Connection Established\r\n\r\n");
      if (head.length) dest.write(head);
      socket.pipe(dest).pipe(socket);
    });
    dest.on("error", () => socket.destroy());
    socket.on("close", () => dest.destroy());
  });
  for (const server of [endpoint, proxy]) {
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
  }
  const url = "http://127.0.0.1:" + proxy.address().port;
  return {
    state,
    env: {
      HTTPS_PROXY: url,
      HTTP_PROXY: url,
      https_proxy: url,
      http_proxy: url,
      NO_PROXY: "127.0.0.1,localhost",
      no_proxy: "127.0.0.1,localhost",
      NODE_USE_ENV_PROXY: "1",
      NODE_EXTRA_CA_CERTS: cert,
      SSL_CERT_FILE: cert,
    },
    close() {
      for (const s of sockets) s.destroy();
      proxy.close();
      endpoint.close();
    },
  };
}

async function observe(binary, dir, proxy) {
  await mkdir(join(dir, "userdata"), { recursive: true });
  const env = await peerProvider(dir);
  env.PATH = join(dir, "bin");
  const state = proxy.state;
  const writeSettings = (enabled) =>
    writeFile(
      join(dir, "userdata", "settings.json"),
      JSON.stringify({ enableProviderUpdateChecks: enabled }),
    );
  async function serve(fn) {
    return withServer(
      binary,
      dir,
      async (_, __, auth) => {
        const c = await connect(auth);
        try {
          const refresh = async (args) => {
            const r = await c.call("server.refreshProviders", args, 15000);
            assert.equal(r._tag, "Success", JSON.stringify(r));
            return r.value.providers;
          };
          const catalog = async () => {
            const providers = await refresh({ instanceId: "claudeAgent" });
            return providers.find((p) => p.instanceId === "claudeAgent").models;
          };
          return await fn(refresh, catalog, c);
        } finally {
          c.close();
        }
      },
      { ...env, ...proxy.env },
    );
  }
  const out = {};
  await writeSettings(false);
  for (const [label, doc, want] of [
    ["valid", manifest("disk"), "disk"],
    ["olderBundle", { ...manifest("stale"), updatedAt: "2000-01-01" }, "claude-opus-5-5"],
    [
      "duplicate",
      (() => {
        const m = manifest("x");
        m.providers.claudeAgent.models.push(m.providers.claudeAgent.models[0]);
        return m;
      })(),
      "claude-opus-5-5",
    ],
    [
      "badDefault",
      (() => {
        const m = manifest("x");
        m.providers.claudeAgent.defaults.chat = "absent";
        return m;
      })(),
      "claude-opus-5-5",
    ],
    [
      "invalidClaudeVersion",
      (() => {
        const m = manifest("x");
        m.providers.claudeAgent.models[0].adapter = { claudeCode: { minVersion: "2.x" } };
        return m;
      })(),
      "claude-opus-5-5",
    ],
    [
      "invalidClaudeRange",
      (() => {
        const m = manifest("x");
        m.providers.claudeAgent.models[0].adapter = {
          claudeCode: { minVersion: "2.2", maxVersionExclusive: "2.1" },
        };
        return m;
      })(),
      "claude-opus-5-5",
    ],
    [
      "badPolicy",
      { ...manifest("x"), compatibility: [{ driver: "codex", t3CodeRange: ">=oops", ranges: [] }] },
      "claude-opus-5-5",
    ],
  ]) {
    await writeFile(cache(dir), JSON.stringify({ manifest: doc, fetchedAtMs: fetched }));
    const before = state.hits;
    await serve(async (refresh, catalog) => {
      const models = await catalog();
      assert.equal(models[0].slug, want, label);
      if (label === "valid") assert.equal(models[0].badge, "new");
      out[label] = models.map((m) => m.slug);
      await refresh({ refreshModels: true, instanceId: "claudeAgent" });
      assert.equal(state.hits, before, "disabled updates");
    });
  }
  await writeSettings(true);
  await writeFile(
    cache(dir),
    JSON.stringify({ manifest: manifest("disk"), fetchedAtMs: fetched - 10 * 60000 }),
  );
  state.doc = manifest("download", day);
  state.doc.compatibility.push({
    driver: "codex",
    t3CodeRange: ">=0.1.13",
    recommendedRange: ">=0.180.0",
    ranges: [
      { range: "<0.180.0", status: "graceful" },
      { range: ">=0.180.0", status: "supported" },
    ],
  });
  state.status = 200;
  await serve(async (refresh, catalog, c) => {
    const subscription = c.stream("subscribeServerConfig", { providerStatusDeltas: true });
    await until(() => subscription.list.some((e) => e.type === "snapshot"), "config subscription");
    const first = state.hits;
    const responses = await Promise.all([
      refresh({ modelCatalogOnly: true }),
      refresh({ modelCatalogOnly: true }),
    ]);
    assert.deepEqual(responses, [[], []]);
    assert.equal(state.hits - first, 1, "one model picker fetch");
    const disk = JSON.parse(await readFile(cache(dir), "utf8"));
    assert.equal(disk.manifest.providers.claudeAgent.models[0].slug, "download");
    assert.ok(disk.fetchedAtMs >= fetched);
    const change = await until(
      () =>
        subscription.list.find(
          (e) =>
            e.type === "providerStatusDeltas" &&
            e.payload.providers.some(
              (p) => p.instanceId === "claudeAgent" && p.models?.[0]?.slug === "download",
            ),
        ),
      "downloaded catalog published",
    );
    const delivered = change.payload.providers.find((p) => p.instanceId === "claudeAgent");
    out.published = delivered.models.map((m) => m.slug);
    subscription.stop();
    const active = (await refresh({ instanceId: "codex" })).find((p) => p.instanceId === "codex");
    out.policy = active.compatibilityAdvisory;
    assert.equal(out.policy.status, "graceful");
    assert.equal(out.policy.recommendedRange, ">=0.180.0");
    out.download = await catalog();
    assert.equal(out.download[0].slug, "download");
    const after = state.hits;
    await refresh({ modelCatalogOnly: true });
    assert.equal(state.hits, after, "fresh cache");
    for (const [label, doc, status] of [
      ["oldResponse", manifest("older"), 200],
      ["badResponse", {}, 200],
      ["offline", null, 503],
    ]) {
      state.doc = doc;
      state.status = status;
      const before = state.hits;
      await refresh({ instanceId: "claudeAgent", refreshModels: true });
      assert.equal(state.hits - before, 1, "forced fetch " + label);
      out[label] = (await catalog())[0].slug;
      assert.equal(out[label], "download");
    }
  });
  await writeSettings(false);
  out.restart = await serve(async (_, catalog) => (await catalog())[0].slug);
  assert.equal(out.restart, "download");
  await writeSettings(true);
  state.status = 503;
  await writeFile(
    cache(dir),
    JSON.stringify({ manifest: manifest("last-good"), fetchedAtMs: fetched + day }),
  );
  const calls = state.hits;
  await serve(async (refresh, catalog) => {
    await refresh({ modelCatalogOnly: true });
    await refresh({ modelCatalogOnly: true });
    assert.equal(state.hits - calls, 1, "clock rollback and failed fetch backoff");
    out.backoff = (await catalog())[0].slug;
    assert.equal(out.backoff, "last-good");
  });
  return out;
}
let proxy;
try {
  proxy = await startProxy();
  const expected = await observe(process.argv[2], join(root, "official"), proxy);
  const got = await observe(process.argv[3], join(root, "go"), proxy);
  assert.deepEqual(got, expected);
  console.log(Object.keys(got).length + " matching manifest cache, fetch and restart scenarios");
} finally {
  proxy?.close();
  await rm(root, { force: true, recursive: true });
}
