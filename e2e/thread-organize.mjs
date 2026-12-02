// Organize a live conversation through the same MCP and sidebar APIs the clients use.
import assert from "node:assert/strict";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { outsideCall } from "./mcp-transport.mjs";
import { mcpClient, peerProvider } from "./peer-mcp-checks.mjs";
import { firstFrame, until, withServer } from "./server-fixture.mjs";

async function exercise(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-organize-"));
  const threadId = "main-conversation";
  try {
    const env = await peerProvider(dir);
    for (const restart of [false, true]) {
      await withServer(
        binary,
        dir,
        async (db, _, auth) => {
          const token = await mcpClient(auth, "full-access");
          const rpc = async (name, args) => {
            const frame = await firstFrame(auth, name, args);
            assert.equal(frame._tag, "Success", JSON.stringify(frame));
            return frame.value;
          };
          const organize = async (action, args = {}, bearer = token) => {
            const reply = await outsideCall(auth.base, bearer, "t3_thread_organize", {
              action,
              ...args,
            });
            assert.equal(reply?.isError, false, JSON.stringify(reply?.content));
            return reply.structuredContent;
          };
          const sidebar = async () =>
            (await firstFrame(auth, "orchestration.subscribeShell", {})).snapshot.threads;
          const row = async () => (await sidebar()).find((t) => t.id === threadId);
          const target = { threadId };
          if (restart) {
            assert.equal(await row(), undefined);
            await organize("unarchive", target);
            assert.equal((await row()).title, "Review");
            return;
          }
          await rpc("projects.mutate", {
            type: "project.create",
            projectId: "p",
            commandId: "p",
            title: "Project",
            workspaceRoot: dir,
          });
          for (const id of [threadId, "other"]) {
            await rpc("orchestration.launchThread", {
              threadId: id,
              projectId: "p",
              commandId: "new-" + id,
              title: id === threadId ? "Review" : "Other",
              runtimeMode: "auto",
              interactionMode: "default",
              modelSelection: { instanceId: "codex", model: "fixture" },
              workspaceStrategy: { type: "root" },
              ...(id === threadId
                ? {
                    initialMessage: {
                      messageId: "first",
                      text: "Review the project",
                      attachments: [],
                    },
                  }
                : {}),
            });
          }
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND status='running'",
                )
                .get(threadId),
            "live provider",
          );
          const frames = (await readFile(env.T3GO_FIXTURE_LOG, "utf8"))
            .trim()
            .split("\n")
            .map(JSON.parse);
          const own = frames
            .find(([m]) => m === "thread/start")[1]
            .config["mcp_servers.t3-code"].http_headers.Authorization.slice(7);
          assert.deepEqual(await organize("settle", {}, own), { settlesWhenTurnEnds: true });
          assert.notEqual((await row()).settledOverride, "settled");
          await writeFile(env.T3GO_FIXTURE_GATE, "");
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_projection_threads WHERE thread_id=? AND json_extract(payload_json,'$.settledOverride')='settled'",
                )
                .get(threadId),
            "settlement after reply",
          );
          assert.equal((await row()).settledOverride, "settled");
          await organize("unsettle", target);
          const readOnly = await mcpClient(auth, "read-only");
          assert.equal(
            (
              await outsideCall(auth.base, readOnly, "t3_thread_organize", {
                ...target,
                action: "pin",
              })
            ).isError,
            true,
          );
          for (const id of ["other", threadId])
            assert.ok((await organize("pin", { threadId: id })).sequence > 0);
          const threads = await sidebar();
          assert.equal(threads.find((t) => t.id === "other").pinOrderKey, "n");
          assert.equal(threads.find((t) => t.id === threadId).pinOrderKey, "h");
          await organize("unpin", target);
          const snoozedUntil = new Date(Date.now() + 3600000).toISOString();
          await organize("snooze", { ...target, snoozedUntil });
          assert.equal((await row()).snoozedUntil, snoozedUntil);
          await organize("unsnooze", target);
          assert.equal((await row()).snoozedUntil, null);
          await organize("mark_unread", target);
          const unread = await row();
          assert.equal(
            Date.parse(unread.lastVisitedAt),
            Date.parse(unread.latestRunCompletedAt) - 1,
          );
          await organize("settle", target);
          assert.equal((await row()).settledOverride, "settled");
          await organize("archive", target);
          assert.equal(await row(), undefined);
        },
        env,
      );
    }
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
assert.ok(process.argv.length >= 3, "pass a server binary");
for (const path of process.argv.slice(2)) {
  await exercise(resolve(path));
  console.log("Sidebar organization, settle after reply and restore after restart passed:", path);
}
