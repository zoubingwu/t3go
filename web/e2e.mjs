// Exercise the embedded production client with Chrome, an isolated server and a Codex protocol fixture.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { mkdtemp, mkdir, readFile, rename, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { chromium } from "playwright-core";
import { until, withServer } from "../e2e/server-fixture.mjs";
import { peerProvider } from "../e2e/peer-mcp-checks.mjs";

const binary = resolve(process.argv[2] ?? "./t3go"),
  screenshots = process.env.T3GO_SCREENSHOTS;
const dir = await mkdtemp(join(tmpdir(), "t3go-browser-"));
const browser = await chromium.launch({ channel: "chrome" });
try {
  execFileSync(binary, ["environment", "name", "--base-dir", dir, "Local workspace"]);
  const env = await peerProvider(dir);
  env.T3GO_FIXTURE_MODELS = JSON.stringify([
    { model: "fixture", displayName: "Fixture", isDefault: true },
  ]);
  await mkdir(join(dir, "Workspace"));
  if (screenshots) await mkdir(screenshots, { recursive: true });
  await withServer(
    binary,
    dir,
    async (_db, _http, { base, cookie }) => {
      const failures = [];
      async function newPage(scopes) {
        const grant = await fetch(base + "/api/auth/pairing-token", {
          method: "POST",
          headers: { cookie, "content-type": "application/json" },
          body: JSON.stringify({ scopes }),
        });
        assert.ok(grant.ok);
        const page = await browser.newPage({
          viewport: { width: 1220, height: 800 },
          colorScheme: "light",
        });
        page.setDefaultTimeout(12000);
        page.on("websocket", (ws) => {
          const methods = new Map();
          ws.on("framesent", ({ payload }) => {
            const frame = JSON.parse(payload);
            if (frame._tag === "Request")
              methods.set(
                frame.id,
                frame.tag === "orchestration.dispatchCommand" ? frame.payload.type : frame.tag,
              );
          });
          ws.on("framereceived", ({ payload }) => {
            const f = JSON.parse(payload);
            if (
              f.exit?._tag === "Failure" &&
              f.exit.cause.some((cause) => cause._tag !== "Interrupt")
            )
              failures.push([methods.get(f.requestId), f.exit]);
          });
        });
        page.on("pageerror", (err) => {
          failures.push(err.message);
        });
        await page.addInitScript(() => {
          const Native = window.WebSocket;
          window.WebSocket = class extends Native {
            constructor(...args) {
              super(...args);
              window.disconnectFixture = () => this.close();
            }
          };
        });
        await page.goto(base + "/pair#token=" + (await grant.json()).credential);
        await page.waitForURL((url) => url.pathname !== "/pair" && !url.hash);
        await page.getByRole("button", { name: "Settings", exact: true }).waitFor();
        return page;
      }
      async function emit(...notifications) {
        const gate = env.T3GO_FIXTURE_GATE;
        await writeFile(gate + ".tmp", JSON.stringify(notifications));
        await rename(gate + ".tmp", gate + "-notifications");
      }
      const page = await newPage(),
        button = (name) => page.getByRole("button", { name, exact: true });
      try {
        async function capture(name) {
          if (screenshots)
            await page.screenshot({
              path: join(screenshots, name + ".png"),
              animations: "disabled",
            });
        }
        await button("Start without a project").waitFor();
        await capture("home");
        await page.getByRole("main").getByRole("button", { name: "Add project" }).click();
        await page.getByText("Local folder", { exact: true }).click();
        await page.getByPlaceholder(/Enter path/).fill(join(dir, "Workspace"));
        await page.getByRole("button", { name: /^Add.*Enter/ }).click();
        await page.getByPlaceholder(/Enter path/).waitFor({ state: "hidden" });
        await page.getByRole("button", { name: "New thread in Workspace" }).waitFor();
        const editor = page.locator('[contenteditable="true"]').first();
        await editor.fill("Review the release checklist");
        await button("Permissions: Full access").click();
        await page.getByRole("menuitemradio", { name: "Supervised" }).click();
        await button("Submit message").click();
        await button("Stop generation").waitFor();
        const threadUrl = page.url();
        const report = join(dir, "Workspace", "release.csv");
        const csv = 'Project,Target\nt3go,"macOS, Linux"\n';
        await writeFile(report, csv);
        const reply = "The release checklist is ready.";
        const message = reply + "\n\n[release.csv](" + report + ")";
        await emit({
          method: "item/agentMessage/delta",
          params: { itemId: "reply", delta: message },
        });
        await page.getByText(reply, { exact: true }).waitFor();
        await emit(
          {
            method: "item/completed",
            params: { item: { type: "agentMessage", id: "reply", text: message } },
          },
          {
            id: "approval",
            method: "item/commandExecution/requestApproval",
            params: { command: "make build", reason: "Build the local release binary." },
          },
        );
        await button("Approve").waitFor();
        await capture("chat");
        await page.getByText("release.csv", { exact: true }).first().click();
        const preview = page.getByRole("dialog", { name: "release.csv" });
        await preview.getByRole("cell", { name: "macOS, Linux" }).waitFor();
        await preview.getByLabel("Show source").click();
        const lines = preview.locator("[data-line]");
        await lines.first().waitFor();
        assert.equal((await lines.allTextContents()).join("\n"), csv);
        await preview.getByLabel("Show hex").click();
        await preview.getByText(/00000000 +50 72 6f/).waitFor();
        await page.keyboard.press("Escape");
        await preview.waitFor({ state: "hidden" });
        await page.reload();
        await button("Approve").waitFor();
        const second = await newPage();
        await second.goto(threadUrl);
        await second.getByRole("button", { name: "Approve", exact: true }).click();
        await button("Approve").waitFor({ state: "detached" });
        await second.close();
        const reconnected = page.waitForEvent("websocket");
        await page.evaluate(() => window.disconnectFixture());
        await reconnected;
        await emit({
          id: "fixture-question",
          method: "item/tool/requestUserInput",
          params: {
            itemId: "choose-branch",
            questions: [
              {
                id: "branch",
                header: "Branch",
                question: "Which branch?",
                options: [{ label: "main", description: "Default branch" }],
              },
            ],
          },
        });
        await page.getByText("Which branch?", { exact: true }).first().waitFor();
        await page.getByText("main", { exact: true }).last().click();
        await page.waitForFunction(
          () =>
            !document.body.innerText.includes("Which branch?") ||
            !document.querySelector("[data-pending-user-input-toggle]"),
        );
        assert.match(await readFile(env.T3GO_FIXTURE_GATE + "-question-answer", "utf8"), /main/);
        await button("Stop generation").click();
        await until(
          () => readFileSync(env.T3GO_FIXTURE_LOG, "utf8").includes('["turn/interrupt",'),
          "provider interruption",
        );
        await writeFile(env.T3GO_FIXTURE_GATE, "");
        await button("Stop generation").waitFor({ state: "detached" });
        await editor.fill("Continue");
        await button("Submit message").click();
        await page.getByText("Continue", { exact: true }).first().waitFor();
        const viewer = await newPage(["orchestration:read"]);
        await viewer.goto(threadUrl);
        await viewer.getByText(reply, { exact: true }).waitFor();
        const viewerEditor = viewer.locator('[data-testid="composer-editor"]').first();
        if (await viewerEditor.isEditable()) await viewerEditor.fill("Read-only draft");
        const viewerSubmit = viewer.getByRole("button", { name: "Submit message", exact: true });
        assert.ok((await viewerSubmit.count()) === 0 || !(await viewerSubmit.isEnabled()));
        await viewer.close();
        await page.getByText("release.csv", { exact: true }).first().click();
        await preview.getByLabel("Show source").click();
        await lines.first().waitFor();
        await page.bringToFront();
        await lines.first().locator("span").first().dblclick({ position: { x: 4, y: 6 } });
        await page.getByLabel("Quote selection in composer").click();
        await preview.waitFor({ state: "hidden" });
        await page.getByText("release.csv L1", { exact: true }).first().waitFor();
        await button("Settings").click();
        await page.locator('[data-settings-section="/settings/appearance"]').click();
        const family = page.getByRole("textbox", { name: "Interface font family" });
        await family.fill("Arial");
        await family.press("Tab");
        await page.waitForFunction(() =>
          getComputedStyle(document.documentElement).getPropertyValue("--font-sans").includes("Arial"),
        );
        await button("Use dark mode").click();
        await page.reload();
        await page.locator("html.dark").waitFor();
        assert.equal(await button("Use dark mode").getAttribute("aria-pressed"), "true");
        await family.waitFor();
        assert.equal(await family.inputValue(), "Arial");
        await capture("settings");
        await family.scrollIntoViewIfNeeded();
        await capture("fonts");
        await button("Create theme").click();
        const createTheme = page.getByRole("dialog", { name: "Create theme" });
        await createTheme.getByRole("textbox", { name: "Theme name" }).fill("Workspace theme");
        await capture("theme-editor");
        await createTheme.getByRole("button", { name: "Create theme" }).click();
        await button("Duplicate Workspace theme").click();
        assert.equal(await createTheme.getByRole("textbox", { name: "Theme name" }).inputValue(), "Workspace theme copy");
        await createTheme.getByRole("button", { name: "Cancel" }).click();
        await button("Edit Workspace theme").click();
        const editTheme = page.getByRole("dialog", { name: "Edit theme" });
        await editTheme.getByRole("textbox", { name: "Theme name" }).fill("Evening workspace");
        await editTheme.getByRole("button", { name: "Save changes" }).click();
        await button("Edit Evening workspace").waitFor();
        await page.reload();
        await button("Edit Evening workspace").waitFor();
        assert.equal(await page.locator('[data-settings-section="/settings/general"]').count(), 1);
        await page.locator('[data-settings-section="/settings/providers"]').click();
        await page.getByText("Codex", { exact: true }).first().waitFor();
        await page.locator('[data-settings-section="/settings/projects"]').click();
        await page.waitForURL("**/settings/projects*");
        const sections = await page.locator("[data-settings-section]").evaluateAll((links) =>
          links.map((link) => link.dataset.settingsSection),
        );
        assert.ok(sections.includes("/settings/keybindings") && sections.includes("/settings/labs"));
        for (const section of sections) {
          await page.locator(`[data-settings-section="${section}"]`).click();
          await page.waitForURL((url) => url.pathname === section);
          await page.locator(`[data-settings-section="${section}"][aria-current="page"]`).waitFor();
          await page.locator('[data-workspace-area="settings"]').waitFor();
          if (section === "/settings/devices") {
            assert.equal(await page.getByRole("switch", { name: "Device hub", exact: true }).isEnabled(), false);
          }
        }
        await page.goto(base + "/settings/open-source-licenses");
        await page.getByRole("button", { name: /T3 Code.*MIT/ }).waitFor();
        await page.goto(base + "/settings/storage");
        await page.waitForURL("**/settings/maintenance");
        assert.equal(await page.locator('a[href^="/issues"], a[href^="/pull-requests"]').count(), 0);
        await page.setViewportSize({ width: 390, height: 844 });
        await page.goto(threadUrl);
        await button("Expand composer").click();
        await editor.waitFor();
        assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
        assert.deepEqual(failures, []);
        console.log(
          "Embedded client paired, streamed, approved across browsers, reconnected, answered, interrupted, continued and restored settings.",
        );
      } catch (error) {
        console.error((await page.locator("body").innerText()).slice(-2400));
        throw error;
      }
    },
    env,
  );
} finally {
  await browser.close();
  await rm(dir, { recursive: true, force: true });
}
