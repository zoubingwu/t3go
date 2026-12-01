// Compare project writes, their on-disk effects and the state visible after restart.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, readFile, realpath, rm, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { withServer, firstFrame } from "./server-fixture.mjs";

async function exercise(binary) {
  const home = await realpath(await mkdtemp("/tmp/t3go-mcp-projects-"));
  const root = join(home, "workspace");
  const observations = [];
  let projectId, managedId;
  try {
    await withServer(binary, home, async (_db, _get, auth) => {
      const token = await mcpClient(auth, "full-access");
      const reader = await mcpClient(auth, "read-only");
      async function call(op, args, credential = token, headers) {
        const result = await outsideCall(auth.base, credential, "t3_project_" + op, args, headers);
        const text = result.content[0].text;
        if (!result.isError) assert.deepEqual(JSON.parse(text), result.structuredContent);
        observations.push([op, result.isError, text.replaceAll(home, "<home>")
          .replace(/[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}/g, "<id>")
          .replace(/\d{4}-\d\d-\d\dT[\d:.]+Z/g, "<time>")]);
        return result.structuredContent;
      }
      for (const [op, args] of [["create", { title: "denied" }], ["update", { projectId: "missing" }], ["delete", { projectId: "missing" }]]) {
        await call(op, args, reader);
        await call(op, args, token, { "T3-Mode-Limit": "auto/default" });
      }
      await call("create", { title: "x", defaultModelSelection: null });
      await call("create", { title: "x", workspaceRoot: root, defaultModelSelection: { provider: "codex", model: "foo" } });
      const managed = await call("create", { title: "Managed", scripts: null });
      managedId = managed.id;
      assert.equal(managed.workspaceRoot, join(home, "projects", "managed"));
      const create = { title: " Workspace ", workspaceRoot: root, createWorkspaceRootIfMissing: true };
      const project = await call("create", create);
      projectId = project.id;
      assert.match(projectId, /^mcp:/);
      await writeFile(join(root, "original"), "preserved");
      await call("create", create);
      const changes = { projectId, title: "Renamed", pinned: true, archived: true, autoPull: true,
        projectIcon: { kind: "emoji", emoji: "🥬" }, defaultThreadEnvMode: "worktree",
        defaultModelSelection: { provider: "codex", model: "test", options: { z: true, a: " value " } } };
      await call("update", changes);
      await call("update", { projectId, title: null, projectIcon: null, defaultModelSelection: null });
      await call("update", { projectId, trackedFolders: [{ path: ".", name: "Invalid" }] });
      const tracked = join(home, "tracked");
      await mkdir(tracked);
      await call("update", { projectId, trackedFolders: [{ path: tracked, name: "Tracked" }] });
      const scratch = await firstFrame(auth, "projects.ensureScratch", {});
      assert.equal(scratch._tag, "Success");
      await call("delete", { projectId: scratch.value.projectId, force: true });
      await call("delete", { projectId, force: true });
      assert.equal(await readFile(join(root, "original"), "utf8"), "preserved");
      await call("update", { projectId, title: "Gone" });
    });
    await withServer(binary, home, async (_db, _get, auth) => {
      const token = await mcpClient(auth, "full-access");
      for (const [id, deleted] of [[projectId, true], [managedId, false]]) {
        const result = await outsideCall(auth.base, token, "t3_project_read", { projectId: id });
        assert.equal(result.isError, deleted);
      }
    });
    return observations;
  } finally {
    await rm(home, { recursive: true, force: true, maxRetries: 5 });
  }
}
const [reference, candidate] = process.argv.slice(2);
const expected = await exercise(reference);
assert.deepEqual(await exercise(candidate), expected);
console.log(expected.length + " MCP project mutations matched, including workspace retention and restart reads.");
