// Stop after the fixture accepts turn/start but before it acknowledges the native turn ID.
import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";
const dir = await mkdtemp(path.join(os.tmpdir(), "t3-codex-stop-")),
  gate = path.join(dir, "ack"),
  env = await peerProvider(dir);
try {
  await withServer(
    path.resolve(process.argv[2]),
    dir,
    async (db, _get, auth) => {
      const rpc = await connect(auth);
      try {
        const call = async (tag, args) => {
          const r = await rpc.call(tag, args);
          assert.equal(r._tag, "Success", JSON.stringify(r));
          return r.value;
        };
        await call("projects.mutate", {
          type: "project.create",
          commandId: "create",
          projectId: "p",
          title: "Project",
          workspaceRoot: dir,
        });
        const launched = call("orchestration.launchThread", {
          commandId: "launch",
          threadId: "source",
          projectId: "p",
          title: "Startup",
          runtimeMode: "auto",
          interactionMode: "default",
          modelSelection: { instanceId: "codex", model: "fixture" },
          workspaceStrategy: { type: "root" },
          initialMessage: { messageId: "m", text: "start", attachments: [] },
        });
        await until(() => existsSync(gate + ".accepted"), "Codex acceptance");
        const accepted = JSON.parse(readFileSync(gate + ".accepted"));
        const run = db
          .prepare(
            "SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id='source'",
          )
          .get().run_id;
        await call("orchestration.dispatchCommand", {
          type: "run.interrupt",
          threadId: "source",
          runId: run,
          commandId: "stop",
        });
        await writeFile(gate, "release");
        await launched;
        const calls = () =>
          readFileSync(env.T3GO_FIXTURE_LOG, "utf8")
            .trim()
            .split("\n")
            .map(JSON.parse)
            .filter((r) => r[0] === "turn/interrupt");
        await until(() => calls().length, "native interrupt");
        assert.deepEqual(
          calls().map((r) => r[1]),
          [accepted],
        );
        await until(
          () =>
            db
              .prepare(
                "SELECT status FROM orchestration_v2_projection_runs WHERE run_id=?",
              )
              .get(run).status === "interrupted",
          "settled stop",
        );
      } finally {
        rpc.close();
      }
    },
    { ...env, T3GO_FIXTURE_START_ACK_GATE: gate },
  );
  console.log(
    "Stop reached the accepted native Codex turn exactly once and the run settled interrupted.",
  );
} finally {
  await rm(dir, { recursive: true, force: true });
}
