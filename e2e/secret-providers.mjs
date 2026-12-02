// Compare secret checks and consumers with an isolated 1Password CLI and model API.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { once } from "node:events";
import { createServer } from "node:http";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";

const root = await mkdtemp(join(tmpdir(), "t3-secrets-"));
const apiCalls = [];
const api = createServer((req, res) => {
  apiCalls.push(req.headers.authorization ?? null);
  res
    .writeHead(200, { "content-type": "application/json" })
    .end(JSON.stringify({ data: [{ id: "fixture" }] }));
});
api.listen(0, "127.0.0.1");
await once(api, "listening");
const baseUrl = "http://127.0.0.1:" + api.address().port;
const ref = { provider: "vault", reference: "op://test vault/item/password" };
const cfg = { kind: "openaiCompatible", baseUrl, apiKey: ref };
const entry = { kind: "one_password", label: "Fixture vault", config: { account: "team.example" } };
async function run(binary, dir) {
  const bin = join(dir, "bin"),
    data = join(dir, "userdata"),
    answer = join(dir, "value"),
    log = join(dir, "calls");
  await Promise.all([mkdir(bin, { recursive: true }), mkdir(data, { recursive: true })]);
  await writeFile(
    join(bin, "op"),
    `#!/bin/sh
printf '%s|%s|%s|%s|%s\\n' "$@" >> "$HOME/calls"
case "$5" in
  */block) while [ ! -f "$HOME/proceed" ]; do /bin/sleep 0.1; done ;;
esac
[ -f "$HOME/value" ] || exit 9
/bin/cat "$HOME/value"
`,
    { mode: 0o755 },
  );
  await writeFile(log, "");
  await writeFile(
    join(data, "settings.json"),
    JSON.stringify({
      enableProviderUpdateChecks: false,
      secretProviders: {
        vault: entry,
        unsupported: {
          kind: "future_kind",
          label: "Future vault",
          config: { internal: "private-value" },
        },
      },
      textGenerators: { fixture: cfg },
    }),
  );
  return withServer(
    binary,
    dir,
    async (db, _, auth) => {
      const client = await connect(auth, ["settingsSecretReferences"]),
        out = {};
      const lines = async () => (await readFile(log, "utf8")).split("\n").filter(Boolean);
      const check = (source, ws = client) => ws.call("server.checkSecretSource", { source });
      const list = (source = ref) =>
        client.call("server.listTextGeneratorModels", {
          id: "fixture",
          config: { ...cfg, apiKey: source },
        });
      const record = async (name, fn) => {
        const count = (await lines()).length,
          req = apiCalls.length;
        const response = await fn();
        return (out[name] = [response, (await lines()).slice(count), apiCalls.slice(req)]);
      };
      try {
        await writeFile(answer, "fake-v1");
        await record("first read", () => list());
        assert.deepEqual(out["first read"][1], [
          "--cache=false|read|--account=team.example|--no-newline|" + ref.reference,
        ]);
        assert.deepEqual(out["first read"][2], ["Bearer fake-v1"]);
        await writeFile(answer, "fake-v2");
        await record("cached read", () => list());
        await record("fresh check", () => check(ref));
        await record("rotated reference", () => list());
        await rm(answer);
        await record("unreadable check", () => check(ref));
        await record("last good", () => list());
        await writeFile(answer,"fake-reloaded");
        const refresh=async(input)=>{const reply=await client.call("server.refreshProviders",input,20000);assert.equal(reply._tag,"Success");};
        await refresh({reloadSecrets:true,modelCatalogOnly:true});
        await record("catalog preserves secret",()=>list());
        await refresh({reloadSecrets:true,instanceId:"codex"});
        await record("instance preserves model API secret",()=>list());
        await refresh({reloadSecrets:true});
        await record("global reload",()=>list());
        assert.deepEqual(out["global reload"][2],["Bearer fake-reloaded"]);
        await rm(answer);
        const other = { ...ref, reference: ref.reference + "-2" };
        await record("failed first read", () => list(other));
        await writeFile(answer, "fake-v3");
        await record("cached failure", () => list(other));
        await record("retry check", () => check(other));
        await record("after retry", () => list(other));
        for (const [name, source] of [
          ["missing provider", { ...ref, provider: "gone" }],
          ["unsupported kind", { ...ref, provider: "unsupported" }],
          ["malformed URI", { ...ref, reference: "op://one/two" }],
          ["invalid wire", { provider: " - ", reference: "" }],
        ]) {
          await record(name, () => check(source));
        }
        await writeFile(answer, "  \n");
        await record("blank output", () => check(other));
        await writeFile(answer, "fake-v4");
        const block = { ...ref, reference: "op://test/item/block" };
        const before = (await lines()).length;
        const inflight = [list(block), list(block)];
        await until(
          () => readFileSync(log, "utf8").trimEnd().split("\n").length > before,
          "blocked op",
        );
        await record("cache hit during unlock", () => list(ref));
        await writeFile(join(dir, "proceed"), "");
        out["concurrent miss"] = [await Promise.all(inflight), (await lines()).length - before];
        await rm(join(dir, "proceed"));
        const count = (await lines()).length;
        const checking = client.stream("server.checkSecretSource", { source: block });
        await until(
          () => readFileSync(log, "utf8").trimEnd().split("\n").length > count,
          "fresh check running",
        );
        checking.stop();
        const interrupted = await until(checking.exit, "check interrupted");
        out.interrupt = interrupted.cause.map((item) => item._tag);
        assert.deepEqual(out.interrupt, ["Interrupt"]);
        await writeFile(join(dir, "proceed"), "");
        await record("read after interrupt", () => check(block));
        const perms = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
        try {
          for (const permissions of [[], ["settings:write"], ["providers:manage"]]) {
            db.prepare("UPDATE auth_sessions SET scopes=?").run(JSON.stringify(permissions));
            const limited = await connect(auth);
            try {
              await record("check scopes " + permissions.join(","), () => check(ref, limited));
            } finally {
              limited.close();
            }
          }
        } finally {
          db.prepare("UPDATE auth_sessions SET scopes=?").run(perms);
        }
        const read = async () => (await client.call("server.getSettings", {})).value;
        const edit = async (name, changes) => {
          const r = await client.call("server.updateSettings", {
            patch: { secretProviders: changes },
          });
          if (r._tag === "Success")
            return (out[name] = [r.value.secretProviders, r.value.textGenerators.fixture.apiKey]);
          for (const cause of r.cause) {
            if (cause.error?.settingsPath) cause.error.settingsPath = "settings.json";
            if (cause.error?.cause?.stack) delete cause.error.cause.stack;
          }
          return (out[name] = r);
        };
        out["visible providers"] = (await read()).secretProviders;
        assert.ok(!JSON.stringify(out["visible providers"]).includes("private-value"));
        const config = (await client.call("server.getConfig", {})).value;
        out["capability"] = [
          config.environment.capabilities.secretSourceCheck,
          config.featureFlags.secretProviders,
          config.secretProviderSettings,
          config.secretReferences,
        ];
        await edit("second provider", { another: { ...entry, label: " Other " } });
        await edit("update account", { vault: { ...entry, config: { account: "team2.example" } } });
        await record("account cache miss", () => list());
        await edit("unknown kind", { changed: { ...entry, kind: "other" } });
        await edit("invalid account", { vault: { ...entry, config: { account: "--bad" } } });
        await edit("malformed label", { vault: { ...entry, label: "x".repeat(65) } });
        await edit("invalid id", { " ? ": entry });
        await edit("bad settings", []);
        await edit("remove provider", { vault: null });
        const cleared = await read();
        out["removed references"] = [
          cleared.secretProviders,
          cleared.textGenerators.fixture.apiKey,
        ];
        assert.equal(cleared.textGenerators.fixture.apiKey, "");
        await record("saved models after delete", () =>
          client.call("server.listTextGeneratorModels", { id: "fixture", refresh: true }),
        );
        return out;
      } finally {
        client.close();
      }
    },
    { PATH: bin, T3CODE_FEATURE_FLAGS: "secret_providers" },
  );
}
try {
  const official = await run(process.argv[2], join(root, "official"));
  const go = await run(process.argv[3], join(root, "go"));
  for (const name of Object.keys(official)) assert.deepEqual(go[name], official[name], name);
  console.log(
    Object.keys(official).length +
      " matching secret provider RPC, process and credential observations",
  );
} finally {
  api.close();
  await rm(root, { recursive: true, force: true });
}
