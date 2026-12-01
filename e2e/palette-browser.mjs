// Open a message hit in the released web client on each server.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, rm } from "node:fs/promises";
import { createRequire } from "node:module";
import os from "node:os";
import path from "node:path";
import { firstFrame, until, withServer } from "./server-fixture.mjs";
import { at, thread, item } from "./thread-fixture.mjs";

const [official, native, checkout] = process.argv.slice(2);
const { chromium } = createRequire(
  path.join(checkout, "node_modules/.pnpm/node_modules/package.json"),
)("playwright");
const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_EXECUTABLE });
const root = await mkdtemp(path.join(os.tmpdir(), "t3-palette-browser-"));
const text = "Quasar diagnostics from the old release. Quasar is ready.";
try {
  for (const [i, binary] of [official, native].entries()) {
    const dir = path.join(root, String(i));
    await mkdir(dir);
    await withServer(binary, dir, async (db, _, client) => {
      const result = await firstFrame(client, "projects.mutate", {
        type: "project.create",
        commandId: "p",
        projectId: "p",
        title: "Comparison",
        workspaceRoot: dir,
      });
      assert.equal(result._tag, "Success");
      thread(db, "anchor");
      thread(db, "target");
      const message = {
        id: "result",
        threadId: "target",
        role: "user",
        text,
        runId: null,
        nodeId: null,
        createdBy: "user",
        creationSource: "web",
        streaming: false,
        attachments: [],
        createdAt: at,
        updatedAt: at,
      };
      db.prepare(
        "INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,streaming,created_at,updated_at,payload_json) VALUES('result','target','user',0,?,?,?)",
      ).run(at, at, JSON.stringify(message));
      item(db, "target", "entry", 1, "user_message", {
        messageId: "result",
        inputIntent: "turn_start",
        text,
        attachments: [],
        createdBy: "user",
        creationSource: "web",
      });
      const context = await browser.newContext({ locale: "en-US" });
      try {
        await context.route("**/*", (route) =>
          new URL(route.request().url()).origin === client.base ? route.continue() : route.abort(),
        );
        const sep = client.cookie.indexOf("=");
        await context.addCookies([
          {
            name: client.cookie.slice(0, sep),
            value: client.cookie.slice(sep + 1),
            url: client.base,
            httpOnly: true,
          },
        ]);
        const page = await context.newPage();
        const searches = [];
        const threadFind = [];
        page.on("websocket", (ws) =>
          ws.on("framesent", ({ payload }) => {
            const f = JSON.parse(payload);
            if (f.tag === "orchestration.searchThreadStream") threadFind.push(f.payload);
            if (f.tag === "orchestration.searchThreads") searches.push(f.payload.query);
          }),
        );
        await page.goto(client.base, { waitUntil: "domcontentloaded" });
        await page.getByText("记录 anchor", { exact: true }).first().click({ timeout: 12000 });
        await page.keyboard.press("ControlOrMeta+k");
        const input = page.getByPlaceholder("Search commands, projects, and threads...");
        await input.fill("quasar", { timeout: 6000 });
        await page.getByText("In messages", { exact: true }).waitFor({ timeout: 10000 });
        const hit = page.getByRole("option").filter({ hasText: "记录 target" });
        await hit.click({ timeout: 5000 });
        await until(() => page.url().includes("target"), "navigation from the message match");
        await page.getByText(text, { exact: true }).first().waitFor({ timeout: 8000 });
        assert(searches.includes("quasar"));
        await page.keyboard.press("ControlOrMeta+f");
        const find = page.getByPlaceholder("Find in thread");
        await find.fill("Quasar");
        const count = page
          .locator("[data-thread-find-bar] [aria-hidden=true]")
          .filter({ hasText: "/" });
        await count.filter({ hasText: /^1\/2$/ }).waitFor();
        await find.press("Enter");
        await count.filter({ hasText: /^2\/2$/ }).waitFor();
        await page.getByRole("button", { name: "Next match" }).click();
        await count.filter({ hasText: /^1\/2$/ }).waitFor();
        await find.press("Shift+Enter");
        await count.filter({ hasText: /^2\/2$/ }).waitFor();
        assert(threadFind.some((p) => p.threadId === "target" && p.query === "Quasar"));
      } finally {
        await context.close();
      }
    });
  }
  console.log(
    "Both embedded clients opened the matching thread and cycled two occurrences with keyboard and mouse",
  );
} finally {
  await browser.close();
  await rm(root, { recursive: true, force: true });
}
