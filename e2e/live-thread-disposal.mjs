// Drive two live turns through one Codex instance; only the disposed thread loses its credential.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { mkdtemp, mkdir, writeFile, rm } from "node:fs/promises";
import { join } from "node:path";
import { tmpdir } from "node:os";
import { withServer, connect, until } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { forkThread } from "./thread-fixture.mjs";

async function toolListStatus(config) {
  const version = "2026-07-28";
  const r = await fetch(config.url, {
    method: "POST",
    headers: {
      ...config.http_headers,
      accept: "application/json, text/event-stream",
      "content-type": "application/json",
      "mcp-method": "tools/list",
      "mcp-protocol-version": version,
    },
    body: JSON.stringify({
      jsonrpc: "2.0",
      id: 1,
      method: "tools/list",
      params: {
        _meta: {
          "io.modelcontextprotocol/protocolVersion": version,
          "io.modelcontextprotocol/clientCapabilities": {},
        },
      },
    }),
  });
  if (r.status === 200) assert.ok((await r.json()).result.tools.length);
  else await r.arrayBuffer();
  return r.status;
}

async function exercise(binary, operation, retain = false) {
  const home = await mkdtemp(join(tmpdir(), "t3-dispose-live-"));
  try {
    const env = await peerProvider(home);
    env.T3GO_FIXTURE_NEXT_GATE = join(home, "sibling-gate");
    env.T3GO_FIXTURE_NEXT_TEXT = "second prompt";
    env.T3GO_FIXTURE_REPORT = "late report";
    const frames = () =>
      readFileSync(env.T3GO_FIXTURE_LOG, "utf8").trim().split("\n").map(JSON.parse);
    return await withServer(
      binary,
      home,
      async (db, get, auth) => {
        const c = await connect(auth);
        try {
          const call = async (method, args) => {
            const reply = await c.call(method, args);
            assert.equal(reply._tag, "Success", JSON.stringify(reply));
            return reply.value;
          };
          const work = db.prepare(
            "SELECT run_id,status FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal",
          );
          const configs = {};
          for (const [id, text] of [
            ["victim", "late report"],
            ["survivor", "second prompt"],
          ]) {
            const workspaceRoot = join(home, id);
            await mkdir(workspaceRoot);
            await call("projects.mutate", {
              type: "project.create",
              commandId: "project-" + id,
              projectId: "p-" + id,
              title: id,
              workspaceRoot,
            });
            await call("orchestration.launchThread", {
              threadId: id,
              commandId: "start-" + id,
              projectId: "p-" + id,
              title: id,
              modelSelection: { instanceId: "codex", model: "fixture" },
              runtimeMode: "auto",
              interactionMode: "default",
              workspaceStrategy: { type: "root" },
              initialMessage: { messageId: "msg-" + id, text, attachments: [] },
            });
            await until(
              () =>
                db
                  .prepare(
                    "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND status='running'",
                  )
                  .get(id),
              "provider started " + id,
            );
            configs[id] = frames()
              .filter(([m]) => m === "thread/start")
              .at(-1)[1].config["mcp_servers.t3-code"];
          }
          const access = () => Promise.all(Object.values(configs).map(toolListStatus));
          assert.deepEqual(await access(), [200, 200]);
          if (retain) forkThread(db, "victim", "ordinary-fork", false, work.get("victim").run_id);
          const nativeThread = frames().find(([m]) => m === "turn/start")[1].threadId;
          const nativeTurn = db
            .prepare(
              "SELECT json_extract(payload_json,'$.nativeTurnRef.nativeId') AS id FROM orchestration_v2_projection_provider_turns WHERE thread_id='victim'",
            )
            .get().id;
          const before = frames().length,
            archive = operation === "thread.archive";
          if (operation === "project.delete")
            await call("projects.mutate", {
              type: operation,
              commandId: "dispose",
              projectId: "p-victim",
              force: true,
            });
          else
            await call("orchestration.dispatchCommand", {
              type: operation,
              commandId: "dispose",
              threadId: "victim",
            });
          const effect = db.prepare(
            "SELECT status FROM orchestration_v2_effect_outbox WHERE thread_id='victim' AND effect_type=?",
          );
          await until(
            () =>
              effect.get(archive ? "provider-session.detach" : "thread-content.purge")?.status ===
              "succeeded",
            "disposal effects",
          );
          const controls = frames()
            .slice(before)
            .filter(([m]) => ["turn/interrupt", "thread/unsubscribe"].includes(m));
          assert.deepEqual(controls, [
            ["turn/interrupt", { threadId: nativeThread, turnId: nativeTurn }],
            ["thread/unsubscribe", { threadId: nativeThread }],
          ]);
          assert.deepEqual(await access(), [401, 200]);
          const statuses = () => work.all("victim").map((r) => r.status);
          assert.deepEqual(statuses(), archive ? ["running"] : retain ? ["cancelled"] : []);
          assert.equal(work.get("survivor").status, "running");
          await writeFile(env.T3GO_FIXTURE_GATE, "complete");
          await until(
            () =>
              db
                .prepare(
                  "SELECT status FROM orchestration_v2_projection_provider_turns WHERE thread_id='victim'",
                )
                .get()?.status === "interrupted",
            "provider acknowledgement",
          );
          await writeFile(env.T3GO_FIXTURE_NEXT_GATE, "complete");
          await until(() => work.get("survivor").status === "completed", "other turn completed");
          const response = await get("/api/orchestration/threads/victim");
          assert.deepEqual(statuses(), archive ? ["interrupted"] : retain ? ["cancelled"] : []);
          if (!archive) {
            for (const r of [
              response,
              await get("/api/orchestration/threads/victim/bounded"),
              await get("/api/orchestration/threads/victim/transcript"),
            ]) {
              assert.equal(r.status, 404);
              assert.equal((await r.json()).reason, "thread_not_found");
            }
            if (retain) {
              const fork = await get("/api/orchestration/threads/ordinary-fork");
              assert.equal(fork.status, 200);
              const { projection } = await fork.json();
              const inherited = projection.visibleTurnItems
                .filter((row) => row.item?.type === "assistant_message")
                .map((row) => row.item.text);
              assert.deepEqual(inherited, ["Review complete."]);
              return inherited;
            }
            return statuses();
          }
          assert.equal(response.status, 200);
          const { projection: p } = await response.json();
          const results = {
            archived: p.thread.archivedAt != null,
            deleted: p.thread.deletedAt != null,
            runs: p.runs.map((r) => r.status),
            attempts: p.attempts.map((a) => a.status),
            turns: p.providerTurns.map((t) => t.status),
            replies: p.messages
              .filter((m) => m.role === "assistant")
              .map((m) => ({ text: m.text, streaming: m.streaming })),
          };
          assert.deepEqual(results.replies, [{ text: "Review complete.", streaming: false }]);
          return results;
        } finally {
          c.close();
        }
      },
      env,
    );
  } finally {
    await rm(home, { recursive: true, force: true, maxRetries: 5 });
  }
}
const [official, native] = process.argv.slice(2);
for (const [operation, retain] of [
  ["thread.archive", false],
  ["thread.delete", false],
  ["thread.delete", true],
  ["project.delete", false],
]) {
  const expected = await exercise(official, operation, retain),
    actual = await exercise(native, operation, retain);
  assert.deepEqual(actual, expected, operation);
}
console.log(
  "Live archive, delete, fork retention and forced project deletion matched, including credential revocation and sibling completion.",
);
