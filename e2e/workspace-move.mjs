// Move and repair workspaces through the same RPC as the official client.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, realpath, rename, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, withServer } from "./server-fixture.mjs";

const base = await realpath(
  await mkdtemp(path.join(os.tmpdir(), "t3-workspace-move-")),
);
async function exercise(binary, index) {
  const home = path.join(base, String(index));
  const roots = ["a", "b", "c"].map((p) => path.join(home, p));
  await Promise.all(roots.map((p) => mkdir(p, { recursive: true })));
  return await withServer(
    path.resolve(binary),
    home,
    async (db, _get, peer) => {
      const rpc = await connect(peer);
      const observations = [];
      const success = async (method, p) => {
        const out = await rpc.call(method, p);
        assert.equal(out._tag, "Success", JSON.stringify(out));
        return out.value;
      };
      const move = async (target, expected, id = "thread") => {
        const r = await rpc.call("threads.moveWorkspace", {
          threadId: id,
          target,
        });
        assert.equal(r._tag, expected, JSON.stringify(r));
        if (expected === "Failure")
          observations.push(
            r.cause[0].error.message.replaceAll(home, "<home>"),
          );
        return r.value;
      };
      try {
        for (const [i, projectId] of ["first", "second"].entries())
          await success("projects.mutate", {
            type: "project.create",
            commandId: projectId,
            projectId,
            title: projectId,
            workspaceRoot: roots[i],
          });
        await success("orchestration.launchThread", {
          commandId: "create",
          projectId: "first",
          threadId: "thread",
          title: "Example",
          modelSelection: { instanceId: "codex", model: "fixture" },
          workspaceStrategy: { type: "root" },
          interactionMode: "default",
          runtimeMode: "auto",
        });
        await move({ type: "project", projectId: "unknown" }, "Failure");
        await move({ type: "scratch" }, "Failure", "absent");
        await move({ type: "directory", path: "relative" }, "Failure");
        await move({ type: "project-directory", path: roots[2] }, "Failure");
        assert.deepEqual(
          await move({ type: "directory", path: roots[2] }, "Success"),
          { cwd: roots[2], projectId: "first" },
        );
        await move({ type: "project-directory", path: roots[0] }, "Failure");
        assert.deepEqual(
          await move({ type: "project", projectId: "second" }, "Success"),
          { cwd: roots[1], projectId: "second" },
        );
        const scratch = await move({ type: "scratch" }, "Success");
        assert.deepEqual(await move({ type: "scratch" }, "Success"), scratch);
        await move({ type: "project", projectId: "first" }, "Success");
        await rename(roots[0], path.join(home, "old"));
        assert.deepEqual(
          await move({ type: "project-directory", path: roots[2] }, "Success"),
          { cwd: roots[2], projectId: "first" },
        );
        const projection = JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='thread'",
            )
            .get().payload_json,
        );
        assert.equal(projection.projectId, "first");
        assert.equal(projection.worktreePath, null);
        assert.equal(
          db
            .prepare(
              "SELECT workspace_root FROM projection_projects WHERE project_id='first'",
            )
            .get().workspace_root,
          roots[2],
        );
        return observations;
      } finally {
        rpc.close();
      }
    },
  );
}
try {
  const [ref, go] = process.argv.slice(2);
  assert.deepEqual(await exercise(go, 1), await exercise(ref, 0));
  console.log(
    "Project, directory, scratch and project-directory moves matched the released server.",
  );
} finally {
  await rm(base, { recursive: true, force: true });
}
