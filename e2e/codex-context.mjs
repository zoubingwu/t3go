// Exercise persisted MCP app notes and T3 instructions over Codex's normal provider protocol.
import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { mkdtemp, rename, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { resolve, join } from "node:path";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { connect, until, withServer } from "./server-fixture.mjs";

async function exercise(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3go-codex-context-"));
  try {
    const env = await peerProvider(dir);
    const frames = () => existsSync(env.T3GO_FIXTURE_LOG)
      ? readFileSync(env.T3GO_FIXTURE_LOG, "utf8").trim().split("\n").map(JSON.parse)
      : [];
    await withServer(binary, dir, async (db, _get, auth) => {
      const client = await connect(auth);
      const call = async (tag, args) => {
        const result = await client.call(tag, args);
        assert.equal(result._tag, "Success", JSON.stringify(result));
        return result.value;
      };
      const threadId = "codex-context";
      try {
        await call("projects.mutate", {
          type: "project.create", commandId: "project", projectId: "p",
          title: "Codex context", workspaceRoot: dir,
        });
        await call("orchestration.launchThread", {
          commandId: "launch", threadId, projectId: "p", title: "Codex context",
          interactionMode: "default", runtimeMode: "approval-required",
          modelSelection: { instanceId: "codex", model: "fixture" },
          workspaceStrategy: { type: "root" },
          initialMessage: { messageId: "first", text: "Start", attachments: [] },
        });
        const nativeTurn = await until(() => db.prepare(`
          SELECT native.payload_json FROM orchestration_v2_projection_provider_turns native
          WHERE native.thread_id=? AND native.status='running'
        `).get(threadId), "running Codex turn");
        const nativeTurnId = JSON.parse(nativeTurn.payload_json).nativeTurnRef.nativeId;
        const runId = db.prepare(`
          SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id=? AND status='running'
        `).get(threadId).run_id;
        const itemId = db.prepare(`
          SELECT turn_item_id FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='user_message'
        `).get(threadId).turn_item_id;
        const key = "mcp_app_" + itemId.replace(/[^\w.-]/g, "_");
        const setNote = (text) => db.prepare(`
          INSERT INTO mcp_app_model_context(thread_id,item_id,server,tool,text,updated_at)
          VALUES (?,?,'fixture','fixture',?,?)
          ON CONFLICT(thread_id,item_id) DO UPDATE SET text=excluded.text, updated_at=excluded.updated_at
        `).run(threadId, itemId, text, new Date().toISOString());
        const dispatch = (id, text, dispatchMode) => call("orchestration.dispatchCommand", {
          type: "message.dispatch", threadId, commandId: id, messageId: id,
          text, attachments: [], createdBy: "user", creationSource: "web", dispatchMode,
        });
        const steer = async (id, expected) => {
          await dispatch(id, id, { type: "steer_active", targetRunId: runId });
          await until(() => db.prepare(`
            SELECT 1 FROM orchestration_v2_effect_outbox
            WHERE command_id=? AND effect_type='provider-turn.steer' AND status='succeeded'
          `).get(id), "acknowledged steering");
          const sent = frames().find(([method, params]) =>
            method === "turn/steer" && params.input.some(({ text }) => text === id),
          )[1];
          assert.equal(sent.expectedTurnId, nativeTurnId);
          assert.equal(sent.additionalContext, undefined);
          assert.deepEqual(sent.input.map(({ text }) => text),
            expected ? [`<external_${key}>${expected}</external_${key}>`, id] : [id]);
        };
        setNote("First app note");
        await steer("new-note", "First app note");
        await steer("same-note");
        setNote("Changed app note");
        await steer("changed-note", "Changed app note");

        const notifications = env.T3GO_FIXTURE_GATE + "-notifications";
        await writeFile(notifications + ".tmp", JSON.stringify([{
          method: "item/completed", params: {
            completedAtMs: Date.now(), item: { id: "compact", type: "contextCompaction" },
          },
        }]));
        await rename(notifications + ".tmp", notifications);
        await until(() => !existsSync(notifications), "compaction notification sent");
        assert.ok(!frames().some(([method]) => method === "thread/inject_items"));
        await writeFile(env.T3GO_FIXTURE_GATE, "");
        const [, restored] = await until(() => frames().find(([method]) => method === "thread/inject_items"), "context restoration");
        assert.equal(restored.threadId, frames().find(([method]) => method === "turn/start")[1].threadId);
        const developer = restored.items.filter((item) => item.role === "developer");
        assert.ok(developer.some((item) => item.content[0].text.startsWith("<t3_code_runtime>")));
        assert.equal(restored.items.at(-1).role, "user");
        assert.deepEqual(restored.items.filter((item) => item.role === "user"), [{
          type: "message", role: "user",
          content: [{ type: "input_text", text: `<external_${key}>Changed app note</external_${key}>` }],
        }]);
        await until(() => db.prepare(`
          SELECT 1 FROM orchestration_v2_projection_runs WHERE run_id=? AND status='completed'
        `).get(runId), "first turn completed");
        await dispatch("second", "Continue", { type: "start_immediately" });
        const [, resumed] = await until(() => frames().filter(([method]) => method === "turn/start")[1], "resumed turn");
        assert.deepEqual(resumed.additionalContext[key], { kind: "untrusted", value: "Changed app note" });
      } finally {
        client.close();
      }
    }, env);
    console.log("Codex context delivery, steer deduplication and compaction restoration passed:", binary);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

for (const binary of process.argv.slice(2)) await exercise(resolve(binary));
