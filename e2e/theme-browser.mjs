// Exercise the unmodified web app against each backend in a fresh browser profile.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { createRequire } from "node:module";
import os from "node:os";
import path from "node:path";
import { withServer } from "./server-fixture.mjs";

const [release, native, upstream] = process.argv
  .slice(2)
  .map((p) => path.resolve(p));
assert(
  release && native && upstream,
  "expected release binary, Go binary, and upstream checkout",
);
const { chromium } = createRequire(
  path.join(upstream, "node_modules/.pnpm/node_modules/package.json"),
)("playwright");
const browser = await chromium.launch({
  executablePath: process.env.CHROMIUM_EXECUTABLE,
});
const home = await mkdtemp(path.join(os.tmpdir(), "t3-theme-browser-"));
const palette = (accent) =>
  JSON.stringify({
    name: "Paper",
    appearance: "dark",
    canvas: "#172030",
    accent,
  });
const rendered = [];
try {
  for (const [binary, cli] of [
    [release, native],
    [native, release],
  ]) {
    await withServer(binary, home, async (_db, _http, { base, cookie }) => {
      const context = await browser.newContext();
      try {
        await context.route("**/*", (route) =>
          new URL(route.request().url()).origin === base
            ? route.continue()
            : route.abort(),
        );
        const sep = cookie.indexOf("=");
        await context.addCookies([
          {
            name: cookie.slice(0, sep),
            value: cookie.slice(sep + 1),
            url: base,
            httpOnly: true,
          },
        ]);
        const page = await context.newPage();
        const calls = new Set();
        page.on("websocket", (ws) =>
          ws.on("framesent", ({ payload }) => {
            try {
              const msg = JSON.parse(payload);
              if (msg.tag) calls.add(msg.tag);
            } catch {}
          }),
        );
        const command = (...args) =>
          execFileSync(cli, ["theme", ...args, "--base-dir", home], {
            cwd: home,
            env: {
              ...process.env,
              HOME: home,
              T3CODE_HOME: home,
              DO_NOT_TRACK: "1",
              T3CODE_TELEMETRY_ENABLED: "false",
            },
          });
        const waitTheme = (id) =>
          page.waitForFunction(
            (expected) => document.documentElement.dataset.themeId === expected,
            id,
            { timeout: 15000 },
          );
        await page.goto(base, { waitUntil: "domcontentloaded" });
        try {
          command("set", "ocean");
          await waitTheme("ocean");
          const src = path.join(home, "paper.json");
          await writeFile(src, palette("#dd4477"));
          command("set", src);
          await waitTheme("paper");
          const primary = () =>
            getComputedStyle(document.documentElement)
              .getPropertyValue("--primary")
              .trim();
          const before = await page.evaluate(primary);
          assert(before);
          await writeFile(
            path.join(home, "userdata/themes/paper.json"),
            palette("#00ffee"),
          );
          await page.waitForFunction(
            (old) =>
              getComputedStyle(document.documentElement)
                .getPropertyValue("--primary")
                .trim() !== old,
            before,
            { timeout: 10000 },
          );
          const after = await page.evaluate(primary);
          assert(after);
          rendered.push([before, after]);
          command("clear");
          await page.reload({ waitUntil: "domcontentloaded" });
          await waitTheme("paper");
          await page.waitForFunction(
            (color) =>
              getComputedStyle(document.documentElement)
                .getPropertyValue("--primary")
                .trim() === color,
            after,
            { timeout: 10000 },
          );
          assert(calls.has("subscribeServerConfig"));
        } catch (error) {
          throw Error(
            path.basename(binary) +
              " " +
              new URL(page.url()).pathname +
              " " +
              [...calls].join(",") +
              " " +
              (await page.locator("body").innerText()).slice(0, 400),
            { cause: error },
          );
        }
      } finally {
        await context.close();
      }
    });
    await rm(path.join(home, "userdata"), { recursive: true, force: true });
  }
  assert.deepEqual(rendered[0], rendered[1]);
  console.log(
    "Both embedded web apps adopted builtin and published themes, rendered live edits, and retained the selection after clear and reload.",
  );
} finally {
  await browser.close();
  await rm(home, { recursive: true, force: true });
}
