// Compare the agent-facing editable server settings and credential redaction.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { outsideCall } from "./mcp-transport.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { firstFrame, withServer } from "./server-fixture.mjs";
const root = await mkdtemp(path.join(os.tmpdir(), "t3-mcp-management-"));
async function run(binary, index) {
  const dir = path.join(root, String(index));
  await mkdir(dir);
  return withServer(path.resolve(binary), dir, async (db, _get, auth) => {
    db.prepare(
      "INSERT INTO projection_projects(project_id,title,workspace_root,scripts_json,created_at,updated_at) VALUES('p','Project',?,'[]',?,?)",
    ).run(dir, new Date().toISOString(), new Date().toISOString());
    const full = await mcpClient(auth, "full-access"),
      limited = await mcpClient(auth, "read-only");
    const results = [];
    const read = "t3_mcp_servers_read",
      update = "t3_mcp_server_update";
    async function call(tool, args, token = full) {
      const r = await outsideCall(auth.base, token, tool, args);
      assert.ok(r, tool);
      const v = JSON.parse(r.content[0].text);
      results.push(v);
      return v;
    }
    assert.deepEqual(await call(read, {}), { servers: {} });
    const sample = { command: "echo", args: ["hi"], env: { A: "plain" } };
    assert.deepEqual(
      (await call(update, { name: "sample", server: sample })).servers.sample,
      { enabled: true, ...sample },
    );
    assert.deepEqual(
      (
        await call(update, {
          projectId: "p",
          name: "sample",
          server: { enabled: false },
        })
      ).servers.sample,
      { enabled: false },
    );
    const saved = await firstFrame(auth, "server.updateSettings", {
      patch: {
        mcpServers: {
          private: {
            enabled: true,
            transport: {
              type: "http",
              url: "https://example.invalid",
              headers: [
                {
                  name: "Authorization",
                  value: "fixture-only",
                  sensitive: true,
                },
              ],
            },
          },
        },
      },
    });
    assert.equal(saved._tag, "Success", JSON.stringify(saved));
    assert.deepEqual(
      (await call(read, {})).servers.private.headers.Authorization,
      { stored: true },
    );
    assert.deepEqual(
      (
        await call(update, {
          name: "private",
          server: {
            url: "https://example.invalid",
            headers: { Authorization: { stored: true } },
          },
        })
      ).servers.private.headers.Authorization,
      { stored: true },
    );
    assert.equal(
      (
        await call(update, {
          name: "private",
          server: { command: "echo", env: { Authorization: { stored: true } } },
        })
      ).code,
      "invalid_request",
    );
    assert.equal(
      (
        await call(update, {
          name: "sample",
          server: { command: "echo", url: "https://example.invalid" },
        })
      ).code,
      "invalid_request",
    );
    assert.equal(
      (await call(read, { projectId: "missing" })).code,
      "invalid_request",
    );
    const denied = await call(
      update,
      { name: "sample", server: null },
      limited,
    );
    assert.ok(denied.code);
    assert.equal(
      (await call(update, { name: "sample", server: null })).servers.sample,
      undefined,
    );
    return results;
  });
}
try {
  const [official, native] = process.argv.slice(2);
  const a = await run(official, 0),
    b = await run(native, 1);
  assert.deepEqual(b, a);
  console.log(a.length + " matching MCP server settings observations.");
} finally {
  await rm(root, { recursive: true, force: true });
}
