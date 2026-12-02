// Compare the settings model picker against local OpenAI-compatible and Anthropic fixtures.
import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer } from "node:http";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";

const root = await mkdtemp(join(tmpdir(), "t3-generator-"));
let state;
const mock = createServer(async (req, res) => {
  const url = new URL(req.url, "http://localhost"),
    chunks = [];
  for await (const chunk of req) chunks.push(chunk);
  const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString()) : null;
  state.requests.push([
    req.method,
    req.url,
    req.headers.authorization ?? null,
    req.headers["x-api-key"] ?? null,
    req.headers["anthropic-version"] ?? null,
    body,
  ]);
  const end = (v, status = 200) => {
    res.writeHead(status, { "content-type": "application/json" });
    res.end(JSON.stringify(v));
  };
  if (state.hold === req.method) {
    res.on("close", () => {
      state.closed = true;
    });
    return;
  }
  if (state.pages) {
    end({
      data: [{ id: "page-" + state.requests.length }],
      has_more: true,
      last_id: "Page " + state.requests.length + "+~*",
    });
    return;
  }
  if (state.redirect) {
    res.writeHead(302, { location: "/target" }).end();
    return;
  }
  if (state.status) {
    end({ error: { message: " API detail " } }, state.status);
    return;
  }
  if (state.bad) {
    end({ data: [{ id: 7 }] });
    return;
  }
  if (url.pathname.endsWith("/messages")) {
    end({
      stop_reason: state.limit ? "max_tokens" : "end_turn",
      content: [{ type: "text", text: " OK " }],
    });
    return;
  }
  if (url.pathname.endsWith("/chat/completions")) {
    end({
      choices: [{ finish_reason: state.limit ? "length" : "stop", message: { content: " OK " } }],
    });
    return;
  }
  if (state.empty) {
    end({ data: [] });
    return;
  }
  if (url.searchParams.has("limit")) {
    if (url.searchParams.has("after_id"))
      end({
        data: [
          { id: "a", display_name: "New" },
          { id: "z", display_name: "Z" },
        ],
        has_more: true,
        last_id: "page1",
      });
    else end({ data: [{ id: "a", display_name: "Old" }], has_more: true, last_id: "page1" });
    return;
  }
  end({
    data: [
      { id: " z ", name: " Zed " },
      { id: "flash-mini" },
      { id: "ab" },
      { id: "ab", name: " C " },
      { id: " " },
    ],
  });
});
mock.listen(0, "127.0.0.1");
await once(mock, "listening");
const baseUrl = "http://127.0.0.1:" + mock.address().port + "/api";
async function run(binary, restartBinary, dir) {
  const config = {
    kind: "openaiCompatible",
    label: "Test API",
    baseUrl,
    apiKey: "sample",
    enabled: true,
  };
  await mkdir(join(dir, "userdata"), { recursive: true });
  await writeFile(
    join(dir, "userdata/settings.json"),
    JSON.stringify({ enableProviderUpdateChecks: false, textGenerators: { fixture: config } }),
  );
  state = { requests: [] };
  const observations = await withServer(
    binary,
    dir,
    async (db, __, auth) => {
      const client = await connect(auth),
        out = {};
      async function call(name, fields = {}, who = client) {
        state.requests = [];
        const r = await who.call("server.listTextGeneratorModels", { id: "fixture", ...fields });
        out[name] = [r, [...state.requests]];
        return r;
      }
      try {
        const initialFile = JSON.parse(await readFile(join(dir, "userdata/settings.json"), "utf8"));
        out["initial disk redacted"] = initialFile.textGenerators.fixture.apiKey === "••••••";
        assert.equal((await call("saved"))._tag, "Success");
        await call("cached");
        assert.equal(state.requests.length, 0);
        await call("refresh", { refresh: true });
        assert.equal(state.requests.length, 1);
        await call("redacted", { config: { ...config, apiKey: "••••••" } });
        assert.equal(state.requests[0][2], "Bearer sample");
        await call("rebound", {
          config: { ...config, baseUrl: baseUrl + "/other", apiKey: "••••••" },
        });
        assert.equal(state.requests[0][2], null);
        await call("explicit model", { test: true, model: "my-model" });
        await call("cheap model", { test: true });
        assert.equal(state.requests[1][5].model, "flash-mini");
        await call("anthropic", { test: true, config: { ...config, kind: "anthropic" } });
        assert.equal(state.requests.length, 3);
        state.limit = true;
        await call("length", { test: true });
        state.limit = false;
        state.empty = true;
        await call("empty test", { test: true });
        state.empty = false;
        state.redirect = true;
        await call("redirect", { refresh: true });
        state.redirect = false;
        state.bad = true;
        await call("bad json", { refresh: true });
        state.bad = false;
        for (const status of [401, 403, 404, 429, 500]) {
          state.status = status;
          await call("status " + status, { refresh: true });
          state.status = 0;
        }
        await call("unknown", { id: "unknown" });
        await call("invalid URL", {
          config: { ...config, baseUrl: "https://bad.example/path?q=test" },
        });
        await call("missing kind", { config: { baseUrl } });
        await call("default fields", { config: { baseUrl, kind: "openaiCompatible" } });
        await call("missing reference", {
          config: { ...config, apiKey: { provider: "missing", reference: "slot" } },
        });
        const saved = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
        try {
          for (const [name, permissions] of [
            ["no scope", []],
            ["no provider management", ["settings:write"]],
          ]) {
            db.prepare("UPDATE auth_sessions SET scopes=?").run(JSON.stringify(permissions));
            const limited = await connect(auth);
            try {
              await call(
                name,
                { config: { ...config, apiKey: { provider: "missing", reference: "slot" } } },
                limited,
              );
            } finally {
              limited.close();
            }
          }
        } finally {
          db.prepare("UPDATE auth_sessions SET scopes=?").run(saved);
        }
        const refs = await connect(auth, ["settingsSecretReferences"]);
        const marker = "••••••";
        const reference = { provider: "missing", reference: "fixture/item" };
        const write = async (name, changes, who = client) => {
          const reply = await who.call("server.updateSettings", {
            patch: { textGenerators: changes },
          });
          assert.equal(reply._tag, "Success", JSON.stringify(reply.cause));
          return (out[name] = reply.value.textGenerators);
        };
        const settings = async (name, who = client) => {
          const reply = await who.call("server.getSettings", {});
          return (out[name] = reply.value.textGenerators);
        };
        try {
          assert.equal((await settings("initial settings")).fixture.apiKey, marker);
          await write("add second", { second: { ...config, apiKey: "rotated-synthetic" } });
          const slot = join(
            dir,
            "userdata/secrets/text-generator-" +
              Buffer.from("second").toString("base64url") +
              "-YXBpS2V5.bin",
          );
          assert.equal(await readFile(slot, "utf8"), "rotated-synthetic");
          assert.ok(
            !(await readFile(join(dir, "userdata/settings.json"), "utf8")).includes(
              "rotated-synthetic",
            ),
          );
          await write("echo key", {
            second: { ...config, baseUrl: baseUrl + "/", apiKey: marker },
          });
          await call("echoed credential", { id: "second", refresh: true });
          assert.equal(state.requests[0][2], "Bearer rotated-synthetic");
          await write("changed destination", {
            second: { ...config, baseUrl: baseUrl + "/alt", apiKey: marker },
          });
          await call("cleared credential", { id: "second", refresh: true });
          assert.equal(state.requests[0][2], null);
          await write("reference", { second: { ...config, apiKey: reference } }, refs);
          await settings("hidden reference");
          await write("legacy echo", { second: { ...config, apiKey: marker } });
          assert.deepEqual(
            (await settings("echo preserved reference", refs)).second.apiKey,
            reference,
          );
          await write(
            "rebound reference",
            { second: { ...config, baseUrl: baseUrl + "/alt", apiKey: reference } },
            refs,
          );
          await write("fresh credential", { second: { ...config, apiKey: "replacement" } });
          await write("delete", { second: null });
          await assert.rejects(readFile(slot), { code: "ENOENT" });
          const result = await Promise.all(
            [
              ["one", client],
              ["two", refs],
            ].map(([id, who]) =>
              who.call("server.updateSettings", {
                patch: { textGenerators: { [id]: { kind: "anthropic", baseUrl } } },
              }),
            ),
          );
          assert.ok(result.every((reply) => reply._tag === "Success"));
          assert.deepEqual(Object.keys(await settings("concurrent merge")).sort(), [
            "fixture",
            "one",
            "two",
          ]);
          for (const [name, val] of [
            ["invalid patch URL", { second: { ...config, baseUrl: "ftp://example.com" } }],
            ["invalid config", { second: { baseUrl } }],
            ["invalid patch", []],
          ]) {
            out[name] = await client.call("server.updateSettings", {
              patch: { textGenerators: val },
            });
          }
        } finally {
          refs.close();
        }
        state.pages = true;
        await call("ten pages and escaped cursor", { config: { ...config, kind: "anthropic" } });
        assert.equal(state.requests.length, 10);
        state.pages = false;
        for (const method of ["GET", "POST"]) {
          state.hold = method;
          state.closed = false;
          state.requests = [];
          const stream = client.stream("server.listTextGeneratorModels", {
            id: "fixture",
            refresh: true,
            test: method === "POST",
          });
          await until(() => state.requests.some(([m]) => m === method), "blocked model API");
          stream.stop();
          const exit = await until(stream.exit, "model request interrupt");
          out["interrupt " + method] = [exit.cause.map((c) => c._tag), [...state.requests]];
          await until(() => state.closed, "upstream request closed");
        }
        state.hold = "GET";
        state.closed = false;
        out["list timeout"] = await client.call(
          "server.listTextGeneratorModels",
          { id: "fixture", refresh: true },
          35000,
        );
        await until(() => state.closed, "expired upstream request closed");
        state.hold = "";
        return out;
      } finally {
        client.close();
      }
    },
    { PATH: join(dir, "bin") },
  );
  await withServer(
    restartBinary,
    dir,
    async (_, __, auth) => {
      const ws = await connect(auth);
      try {
        observations["restart settings"] = (
          await ws.call("server.getSettings", {})
        ).value.textGenerators;
        state.requests = [];
        const models = await ws.call("server.listTextGeneratorModels", { id: "fixture" });
        assert.equal(state.requests[0][2], "Bearer sample");
        observations["restart saved model API"] = [models, [...state.requests]];
      } finally {
        ws.close();
      }
    },
    { PATH: join(dir, "bin") },
  );
  return observations;
}
try {
  const expected = await run(process.argv[2], process.argv[3], join(root, "official"));
  const actual = await run(process.argv[3], process.argv[2], join(root, "go"));
  for (const key of Object.keys(expected)) assert.deepEqual(actual[key], expected[key], key);
  console.log(
    Object.keys(expected).length + " matching text generator model listings, requests and errors",
  );
} finally {
  mock.close();
  await rm(root, { force: true, recursive: true });
}
