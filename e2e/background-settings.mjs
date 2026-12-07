import assert from "node:assert/strict";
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
  await writeFile(env.T3GO_FIXTURE_GATE, "");
  await withServer(process.argv[2], dir, async (_, _get, auth) => {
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
      const suggestion = await until(() => stream.list.find((item) => item?.text === text), "prompt suggestion");
      assert.ok(suggestion.runId);
    } finally {
      ws.close();
    }
  }, env);
} finally {
  await rm(dir, { recursive: true, force: true });
}
