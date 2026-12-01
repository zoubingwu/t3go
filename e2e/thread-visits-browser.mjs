// Follow the sidebar click through the unmodified browser bundle to the stored event.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm } from "node:fs/promises";
import { createRequire } from "node:module";
import os from "node:os";
import path from "node:path";
import { firstFrame, until, withServer } from "./server-fixture.mjs";
import { at, thread } from "./thread-fixture.mjs";

const [official, native, upstream] = process.argv
  .slice(2)
  .map((p) => path.resolve(p));
const { chromium } = createRequire(
  path.join(upstream, "node_modules/.pnpm/node_modules/package.json"),
)("playwright");
const browser = await chromium.launch({
  executablePath: process.env.CHROMIUM_EXECUTABLE,
});
const baseDir = await mkdtemp(path.join(os.tmpdir(), "t3-thread-browser-"));
try {
  for (const [i, binary] of [official, native].entries()) {
    const dir = path.join(baseDir, String(i));
    await mkdir(dir);
    let deadline;
    const checkTimer = (db) => {
      const timer = db
        .prepare(
          "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='timer'",
        )
        .get();
      assert.equal(JSON.parse(timer.payload_json).snoozedUntil, deadline);
      assert.equal(
        db
          .prepare(
            "SELECT count(*) n FROM orchestration_events WHERE stream_id='timer' AND event_type='thread.unsnoozed'",
          )
          .get().n,
        0,
      );
    };
    await withServer(binary, dir, async (db, _, client) => {
      assert.equal(
        (
          await firstFrame(client, "projects.mutate", {
            type: "project.create",
            commandId: "create",
            projectId: "p",
            title: "Read state project",
            workspaceRoot: dir,
          })
        )._tag,
        "Success",
      );
      thread(db, "timer");
      thread(db, "browser-thread");
      const context = await browser.newContext();
      try {
        await context.route("**/*", (route) =>
          new URL(route.request().url()).origin === client.base
            ? route.continue()
            : route.abort(),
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
        const commands = [];
        page.on("websocket", (ws) =>
          ws.on("framesent", ({ payload }) => {
            const f = JSON.parse(payload);
            if (
              f.tag === "orchestration.dispatchCommand" &&
              f.payload.type === "thread.visit"
            )
              commands.push(f.payload);
          }),
        );
        await page.goto(client.base, { waitUntil: "domcontentloaded" });
        const entry = page
          .getByText("记录 browser-thread", { exact: true })
          .first();
        try {
          await entry.click({ timeout: 12000 });
          const open = await until(
            () =>
              commands.find((x) => x.opened && x.threadId === "browser-thread"),
            "browser open command",
          );
          assert.equal(open.threadId, "browser-thread");
          assert.equal(open.visitedAt, at);
          const row = await until(
            () =>
              db
                .prepare(
                  "SELECT occurred_at,payload_json FROM orchestration_events WHERE command_id=? AND event_type='thread.visit-recorded'",
                )
                .get(open.commandId),
            "browser open event",
          );
          const payload = JSON.parse(row.payload_json);
          assert.deepEqual(payload, {
            lastVisitedAt: at,
            opens: {
              openedAt: Date.parse(row.occurred_at),
              score: 1,
              picks: [],
            },
          });
          const state = JSON.parse(
            db
              .prepare(
                "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='browser-thread'",
              )
              .get().payload_json,
          );
          assert.deepEqual(state.opens, payload.opens);
          assert.equal(state.lastVisitedAt, payload.lastVisitedAt);
          await entry.click({ button: "right" });
          await page
            .getByText("Pin thread", { exact: true })
            .click({ timeout: 5000 });
          const lastEvent = (kind) =>
            db
              .prepare(
                "SELECT payload_json FROM orchestration_events WHERE stream_id='browser-thread' AND event_type=? ORDER BY sequence DESC LIMIT 1",
              )
              .get(kind);
          const pinned = JSON.parse(
            (
              await until(
                () => lastEvent("thread.pinned"),
                "pin from context menu",
              )
            ).payload_json,
          );
          assert(Number.isFinite(Date.parse(pinned.pinnedAt)));
          await page
            .getByRole("button", { name: "Unpin thread", exact: true })
            .first()
            .click({ timeout: 5000 });
          const unpinned = JSON.parse(
            (
              await until(
                () => lastEvent("thread.unpinned"),
                "unpin from sidebar",
              )
            ).payload_json,
          );
          assert.equal(unpinned.pinnedAt, null);
          assert.equal(unpinned.pinOrderKey, null);
          await entry.hover();
          await page
            .getByRole("button", { name: "Snooze thread", exact: true })
            .first()
            .click({ timeout: 5000 });
          await page.getByRole("menuitem").first().click({ timeout: 5000 });
          const snoozed = JSON.parse(
            (await until(() => lastEvent("thread.snoozed"), "snooze preset"))
              .payload_json,
          );
          const minutes =
            (Date.parse(snoozed.snoozedUntil) - Date.parse(snoozed.snoozedAt)) /
            60000;
          assert(minutes > 59 && minutes <= 61);
          await page.getByText("Snoozed", { exact: true }).first().click();
          await entry.hover();
          await page
            .getByRole("button", { name: "Wake thread now", exact: true })
            .first()
            .click({ timeout: 5000 });
          const awake = JSON.parse(
            (
              await until(
                () => lastEvent("thread.unsnoozed"),
                "wake from sidebar",
              )
            ).payload_json,
          );
          assert.equal(awake.snoozedUntil, null);
          await entry.click({ button: "right" });
          await page
            .getByText("Settle thread", { exact: true })
            .click({ timeout: 5000 });
          const settled = JSON.parse(
            (
              await until(
                () => lastEvent("thread.settled"),
                "settle from sidebar",
              )
            ).payload_json,
          );
          assert.equal(settled.settledOverride, "settled");
          assert(Number.isFinite(Date.parse(settled.settledAt)));
          deadline = new Date(Date.now() + 5000).toISOString();
          const result = await firstFrame(
            client,
            "orchestration.dispatchCommand",
            {
              type: "thread.snooze",
              commandId: "set-deadline",
              threadId: "timer",
              snoozedUntil: deadline,
            },
          );
          assert.equal(result._tag, "Success", JSON.stringify(result));
          const timerRow = page
            .locator("[data-sidebar-row]")
            .filter({ has: page.getByText("记录 timer", { exact: true }) });
          const sleeping = timerRow.and(
            page.locator('[data-sidebar-parent="shelf:snoozed"]'),
          );
          const awakeTimer = timerRow.and(
            page.locator(':not([data-sidebar-parent="shelf:snoozed"])'),
          );
          await sleeping.first().waitFor({ timeout: 4000 });
          await sleeping.first().waitFor({ state: "hidden", timeout: 10000 });
          await awakeTimer.first().waitFor({ timeout: 9000 });
          assert(Date.now() >= Date.parse(deadline));
          checkTimer(db);
          await page.reload({ waitUntil: "domcontentloaded" });
          await awakeTimer.first().waitFor({ timeout: 10000 });
          checkTimer(db);
        } catch (error) {
          throw Error(
            path.basename(binary) +
              " " +
              new URL(page.url()).pathname +
              " " +
              (await page.locator("body").innerText()).slice(0, 750),
            { cause: error },
          );
        }
      } finally {
        await context.close();
      }
    });
    await withServer(binary, dir, async (db) => checkTimer(db));
  }
  console.log(
    "Both embedded web apps recorded a sidebar open, pinned and unpinned the thread, selected a snooze preset, woke it, and settled it. Timed snooze resurfaced in the browser and survived reload and server restart with its original deadline.",
  );
} finally {
  await browser.close();
  await rm(baseDir, { recursive: true, force: true });
}
