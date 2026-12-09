// Compare inherited MCP settings, secret lifecycle and per-thread tool switches.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, writeFile, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, withServer } from "./server-fixture.mjs";
const tmp = await mkdtemp(path.join(os.tmpdir(), "t3-tools-"));
async function run(bin, i) {
  const dir = path.join(tmp, String(i));
  await mkdir(dir);
  const codexDir = path.join(dir, ".codex");
  await mkdir(codexDir);
  await writeFile(
    path.join(codexDir, "config.toml"),
    '[mcp_servers.fixture]\ncommand="echo"\nargs=["hello"]\n[mcp_servers.fixture.env]\nKEY="fixture-local-value"\n',
  );
  await writeFile(
    path.join(dir, ".claude.json"),
    JSON.stringify({
      mcpServers: {
        fixture: {
          command: "echo",
          args: ["hello"],
          env: { KEY: "fixture-local-value" },
        },
      },
    }),
  );
  return await withServer(
    path.resolve(bin),
    dir,
    async (db, _get, peer) => {
      const rpc = await connect(peer);
      try {
        const call = async (method, input) => {
          const r = await rpc.call(method, input, 30000);
          assert.equal(r._tag, "Success", method + " " + JSON.stringify(r));
          return r.value;
        };
        const patch = async (p) =>
          await call("server.updateSettings", { patch: p });
        const config = {
          enabled: true,
          transport: {
            type: "stdio",
            command: "fixture-cmd",
            args: ["--read"],
            env: [
              {
                name: "TOKEN",
                value: "fixture-private-value",
                sensitive: true,
              },
            ],
          },
        };
        const show = async (input) =>
          (await call("tools.list", input)).mcpServers;
        await call("projects.mutate", {
          type: "project.create",
          commandId: "project",
          projectId: "p",
          title: "Tools",
          workspaceRoot: dir,
        });
        await call("orchestration.launchThread", {
          commandId: "create",
          projectId: "p",
          threadId: "t",
          title: "Example",
          modelSelection: { instanceId: "codex", model: "fixture" },
          workspaceStrategy: { type: "root" },
          interactionMode: "default",
          runtimeMode: "auto",
        });
        let settings = await patch({ mcpServers: { sample: config } });
        const masked = settings.mcpServers.sample.transport.env[0];
        assert.equal(masked.value, "");
        assert.equal(masked.valueRedacted, true);
        assert.ok(
          !(
            await readFile(path.join(dir, "userdata/settings.json"), "utf8")
          ).includes("fixture-private-value"),
        );
        const env = await show({});
        await patch({
          projectSettingsOverrides: {
            p: { mcpServers: { sample: { enabled: false } } },
          },
        });
        const project = await show({ projectId: "p" });
        await call("orchestration.dispatchCommand", {
          type: "thread.tool-overrides.set",
          commandId: "enable",
          threadId: "t",
          toolOverrides: { mcpServers: { sample: true } },
        });
        const local = await show({ threadId: "t" });
        const rows = JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='t'",
            )
            .get().payload_json,
        );
        assert.deepEqual(rows.toolOverrides, { mcpServers: { sample: true } });
        settings = await patch({
          mcpServers: {
            sample: null,
            renamed: {
              enabled: true,
              transport: {
                ...config.transport,
                env: [
                  {
                    ...masked,
                    storedAs: { server: "sample", variable: "TOKEN" },
                  },
                ],
              },
            },
          },
        });
        assert.equal(
          settings.mcpServers.renamed.transport.env[0].valueRedacted,
          true,
        );
        const secretDir = path.join(dir, "userdata", "secrets");
        const slot = (server) =>
          "mcp-env-" +
          Buffer.from(server).toString("base64url") +
          "-env-" +
          Buffer.from("TOKEN").toString("base64url") +
          ".bin";
        assert.equal(
          await readFile(path.join(secretDir, slot("renamed")), "utf8"),
          "fixture-private-value",
        );
        await assert.rejects(readFile(path.join(secretDir, slot("sample"))), {
          code: "ENOENT",
        });
        await patch({ mcpServers: { renamed: null } });
        await assert.rejects(readFile(path.join(secretDir, slot("renamed"))), {
          code: "ENOENT",
        });
        assert.deepEqual(await show({}), []);
        const discovery = await call("tools.agentMcpServers", {});
        assert.ok(!JSON.stringify(discovery).includes("fixture-local-value"));
        const found = discovery.servers.find((row) => row.name === "fixture");
        assert.ok(found);
        assert.equal(found.sources.length, 2);
        assert.deepEqual(found.valuesToEnter, ["KEY"]);
        return { env, project, local, found };
      } finally {
        rpc.close();
      }
    },
    {
      CODEX_HOME: codexDir,
      CLAUDE_CONFIG_DIR: dir,
      FX_HOME: path.join(dir, ".fx"),
      CURSOR_CONFIG_DIR: path.join(dir, ".cursor"),
    },
  );
}
try {
  const [ref, go] = process.argv.slice(2);
  assert.deepEqual(await run(go, 1), await run(ref, 0));
  console.log(
    "MCP inheritance, secret rename and thread override observations matched.",
  );
} finally {
  await rm(tmp, { recursive: true, force: true });
}
