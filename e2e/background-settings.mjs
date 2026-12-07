import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";

const text = "Please show the next step.";
const dir = await mkdtemp(join(tmpdir(), "t3-suggestion-"));
try {
  const env = await peerProvider(dir);
  env.T3GO_FIXTURE_SUGGESTION = text;
  env.T3GO_FIXTURE_SAMPLE_TIMEOUT = join(dir, "sample-started");
  await writeFile(env.T3GO_FIXTURE_GATE, "");
  await withServer(process.argv[2], dir, async (db, _get, auth) => {
    const ws = await connect(auth);
    try {
      const call = async (method, payload) => {
        const r = await ws.call(method, payload);
        assert.equal(r._tag, "Success", JSON.stringify(r));
        return r.value;
      };
      await call("server.updateSettings", { patch: { promptSuggestionsEnabled: true, keepAwakeWhileAgentsWork: false } });
      await call("projects.mutate", { type: "project.create", projectId: "p", commandId: "project", title: "Fixture", workspaceRoot: dir });
      await call("orchestration.launchThread", {
        projectId: "p", threadId: "t", commandId: "launch", title: "Fixture", runtimeMode: "auto",
        interactionMode: "default", modelSelection: { instanceId: "codex", model: "fixture" },
        workspaceStrategy: { type: "root" }, initialMessage: { messageId: "first", text: "Hello", attachments: [] },
      });
      const stream = ws.stream("orchestration.subscribePromptSuggestion", { threadId: "t" });
      await until(() => existsSync(env.T3GO_FIXTURE_SAMPLE_TIMEOUT), "first prompt sample");
      await call("orchestration.dispatchCommand", {
        type: "message.dispatch", threadId: "t", commandId: "restart", messageId: "replacement",
        text: "Replace this attempt", attachments: [], createdBy: "user", creationSource: "web",
        dispatchMode: { type: "start_immediately" }, deliveryIntent: "restart",
      });
      const suggestion = await until(() => stream.list.find((item) => item?.text === text), "prompt suggestion");
      const run = db.prepare("SELECT run_id, status FROM orchestration_v2_projection_runs WHERE thread_id='t'");
      await until(() => run.get()?.status === "completed", "replacement completed");
      assert.equal(suggestion.runId, run.get().run_id);
      const frames = readFileSync(env.T3GO_FIXTURE_LOG, "utf8").trim().split("\n").map(JSON.parse);
      const calls = frames.map(([method]) => method);
      const firstSample = calls.indexOf("thread/sample");
      assert.ok(calls.slice(firstSample + 1, calls.lastIndexOf("turn/start")).includes("initialize"), JSON.stringify(calls));
      assert.equal(frames.filter(([method]) => method === "turn/start").length, 2);
    } finally {
      ws.close();
    }
  }, env);
} finally {
  await rm(dir, { recursive: true, force: true });
}
