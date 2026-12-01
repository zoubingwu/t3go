// Observe the official settings page with a legacy file that actually qualifies for repair.
import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import { createRequire } from "node:module";
import os from "node:os";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { withServer } from "./server-fixture.mjs";

const [release, native, upstream] = process.argv
  .slice(2)
  .map((p) => path.resolve(p));
const { chromium } = createRequire(
  path.join(upstream, "node_modules/.pnpm/node_modules/package.json"),
)("playwright");
const browser = await chromium.launch({
  executablePath: process.env.CHROMIUM_EXECUTABLE,
});
const home = await mkdtemp(path.join(os.tmpdir(), "t3-storage-browser-"));
try {
  await withServer(release, home, () => {});
  const db = new DatabaseSync(path.join(home, "userdata/statev2.sqlite"));
  try {
    db.exec(
      "PRAGMA journal_mode=DELETE; PRAGMA auto_vacuum=NONE; VACUUM; PRAGMA secure_delete=OFF",
    );
    db.exec(
      "CREATE TABLE browser_fixture(x); BEGIN; INSERT INTO browser_fixture VALUES (zeroblob(537919488)), (zeroblob(537919488)); COMMIT; DROP TABLE browser_fixture",
    );
  } finally {
    db.close();
  }
  for (const binary of [release, native]) {
    await withServer(
      binary,
      home,
      async (_db, _http, { base, cookie }) => {
        const context = await browser.newContext({ locale: "en-US" });
        try {
          await context.route("**/*", (r) =>
            new URL(r.request().url()).origin === base
              ? r.continue()
              : r.abort(),
          );
          const split = cookie.indexOf("=");
          await context.addCookies([
            {
              name: cookie.slice(0, split),
              value: cookie.slice(split + 1),
              url: base,
              httpOnly: true,
            },
          ]);
          const page = await context.newPage();
          const tags = new Set();
          page.on("websocket", (ws) =>
            ws.on("framesent", ({ payload }) => {
              try {
                tags.add(JSON.parse(payload).tag);
              } catch {}
            }),
          );
          await page.goto(base + "/settings/storage", {
            waitUntil: "domcontentloaded",
          });
          const title = page.getByText("Reclaim freed database space", {
            exact: true,
          });
          await title.waitFor({ timeout: 25000 });
          assert(tags.has("server.getDatabaseStorage"));
          const command = await page
            .locator("code")
            .filter({ hasText: "--base-dir" })
            .textContent();
          assert(command.includes(" doctor ") && command.includes(home));
          assert(
            await page
              .getByRole("button", { name: "Copy command" })
              .isVisible(),
          );
          await page
            .getByRole("button", { name: "Dismiss", exact: true })
            .click();
          await title.waitFor({ state: "hidden" });
          await page.reload({ waitUntil: "domcontentloaded" });
          await page
            .getByText("Artifacts and logs", { exact: true })
            .first()
            .waitFor();
          assert.equal(await title.count(), 0);
        } finally {
          await context.close();
        }
      },
      { T3CODE_CLI_PATH: binary },
    );
  }
  console.log(
    "Both original web apps subscribed, displayed the local repair command and kept the notice dismissed after reload.",
  );
} finally {
  await browser.close();
  await rm(home, { recursive: true, force: true });
}
