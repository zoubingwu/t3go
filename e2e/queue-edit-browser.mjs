// Exercise the embedded release client, its queued-message composer, and the saved result.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm } from "node:fs/promises";
import { createRequire } from "node:module";
import os from "node:os";
import path from "node:path";
import { firstFrame, withServer, until } from "./server-fixture.mjs";
import { thread, item } from "./thread-fixture.mjs";
import { addRun, message, seedActive } from "./queue-fixture.mjs";
const [ref, go, upstream] = process.argv.slice(2).map((p) => path.resolve(p));
const { chromium } = createRequire(
  path.join(upstream, "node_modules/.pnpm/node_modules/package.json"),
)("playwright");
const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_EXECUTABLE });
const root = await mkdtemp(path.join(os.tmpdir(), "t3-queue-web-"));
const tid = "edit-thread",
  rid = "edit-run",
  newText = "Revised queued message";
try {
  for (const [i, binary] of [ref, go].entries()) {
    const dir = path.join(root, String(i));
    await mkdir(dir);
    await withServer(binary, dir, async (db, http, client) => {
      const project = await firstFrame(client, "projects.mutate", {
        type: "project.create",
        commandId: "project",
        projectId: "p",
        title: "Queue test",
        workspaceRoot: dir,
      });
      assert.equal(project._tag, "Success");
      seedActive(db, "busy", "running");
      thread(db, tid);
      addRun(db, tid, rid, 1, "queued", { queueHeld: true });
      message(db, tid, rid);
      item(
        db,
        tid,
        "queued-msg-item",
        4,
        "user_message",
        {
          messageId: "msg" + rid,
          text: "prompt " + rid,
          createdBy: "user",
          creationSource: "web",
          inputIntent: "queued_turn",
          attachments: [],
          status: "pending",
          completedAt: null,
        },
        rid,
      );
      db.exec(
        "UPDATE orchestration_v2_projection_turn_items SET status='pending' WHERE turn_item_id='queued-msg-item'",
      );
      const ctx = await browser.newContext();
      await ctx.route("**/*", (r) =>
        new URL(r.request().url()).origin === client.base ? r.continue() : r.abort(),
      );
      const eq = client.cookie.indexOf("=");
      await ctx.addCookies([
        {
          name: client.cookie.slice(0, eq),
          value: client.cookie.slice(eq + 1),
          url: client.base,
          httpOnly: true,
        },
      ]);
      const p = await ctx.newPage();
      p.setDefaultTimeout(8000);
      const commands = [];
      p.on("websocket", (ws) =>
        ws.on("framesent", ({ payload }) => {
          const f = JSON.parse(payload);
          if (
            f.tag === "orchestration.dispatchCommand" &&
            ["queued-run.edit", "queued-run.cancel", "message.dispatch"].includes(f.payload.type)
          )
            commands.push(f.payload);
        }),
      );
      try {
        await p.goto(client.base, { waitUntil: "domcontentloaded" });
        await p
          .getByText("记录 " + tid, { exact: true })
          .first()
          .click();
        const edit = p.getByRole("button", { name: "Edit queued message", exact: true });
        await edit.click();
        const editor = p.locator('[contenteditable="true"]:visible').last();
        await editor.fill(newText);
        await editor.press("Enter");
        const cmd = await until(() => commands[0], "browser queue edit");
        assert.equal(cmd.runId, rid);
        assert.equal(cmd.threadId, tid);
        assert.match(cmd.text, /Revised queued message/);
        await until(
          () =>
            db
              .prepare("SELECT status FROM orchestration_command_receipts WHERE command_id=?")
              .get(cmd.commandId)?.status === "accepted",
          "accepted browser edit",
        );
        const read = (table, id) =>
          JSON.parse(
            db
              .prepare(
                "SELECT payload_json FROM orchestration_v2_projection_" +
                  table +
                  " WHERE " +
                  id +
                  "=?",
              )
              .get(table === "messages" ? "msg" + rid : "queued-msg-item").payload_json,
          );
        assert.equal(read("messages", "message_id").text, newText);
        assert.equal(read("turn_items", "turn_item_id").text, newText);
        await p.reload({ waitUntil: "domcontentloaded" });
        await edit.waitFor();
        await p.getByText(newText, { exact: true }).first().waitFor();
        const remove = p.getByRole("button", { name: "Remove queued message", exact: true });
        await remove.click();
        const cancel = await until(
          () => commands.find((c) => c.type === "queued-run.cancel"),
          "browser queue removal",
        );
        assert.equal(cancel.runId, rid);
        await until(
          () =>
            db
              .prepare("SELECT status FROM orchestration_v2_projection_runs WHERE run_id=?")
              .get(rid).status === "cancelled",
          "cancelled run",
        );
        await remove.waitFor({ state: "hidden" });
        await p.reload({ waitUntil: "domcontentloaded" });
        await p
          .getByText("记录 " + tid, { exact: true })
          .first()
          .waitFor();
        assert.equal(await remove.count(), 0);
        await p.goto(p.url().replace(/edit-thread(?=[/?#]|$)/, "busy"), {
          waitUntil: "domcontentloaded",
        });
        await editor.fill("Queue this while busy");
        const action = p
          .getByRole("button", { name: /^(Queue message|Steer message|Submit message)$/ })
          .last();
        await action.waitFor();
        const label = await action.getAttribute("aria-label");
        await action.click({ modifiers: label === "Steer message" ? ["ControlOrMeta"] : [] });
        const sent = await until(
          () => commands.find((c) => c.type === "message.dispatch"),
          "browser queued send",
        );
        assert.equal(sent.threadId, "busy");
        await until(
          () =>
            db
              .prepare(
                "SELECT status FROM orchestration_v2_projection_runs WHERE thread_id='busy' AND json_extract(payload_json,'$.userMessageId')=?",
              )
              .get(sent.messageId)?.status === "queued",
          "persisted browser send",
        );
        await edit.waitFor();
        await p.reload({ waitUntil: "domcontentloaded" });
        await p.getByText("Queue this while busy", { exact: true }).first().waitFor();
        await edit.waitFor();
      } catch (err) {
        console.error(i ? "Go" : "Release", (await p.locator("body").innerText()).slice(-1600));
        throw err;
      } finally {
        await ctx.close();
      }
    });
  }
  console.log(
    "Embedded client edited and removed a held message on both servers. Both clients also queued a message behind a running turn and displayed it after reload.",
  );
} finally {
  await browser.close();
  await rm(root, { recursive: true, force: true });
}
