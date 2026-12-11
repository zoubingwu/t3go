// Exercise the embedded production client with Chrome, an isolated server and a Codex protocol fixture.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtemp, mkdir, readFile, rename, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { chromium } from "playwright-core";
import { item } from "../e2e/thread-fixture.mjs";
import { withServer } from "../e2e/server-fixture.mjs";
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
    async (db, _http, { base, cookie }) => {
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
        page.on("websocket", (ws) =>
          ws.on("framereceived", ({ payload }) => {
            const f = JSON.parse(payload);
            if (f.exit?._tag === "Failure") failures.push(JSON.stringify(f.exit));
          }),
        );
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
        await page.waitForFunction(() => !location.hash);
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
        await page.getByRole("button", { name: "Start without a project" }).waitFor();
        if (screenshots) await page.screenshot({ path: join(screenshots, "home.png") });
        await page
          .getByRole("main")
          .getByRole("button", { name: "Add project", exact: true })
          .click();
        await page.getByLabel("Workspace path").fill(join(dir, "Workspace"));
        await page.getByRole("dialog").getByRole("button", { name: "Add Enter" }).click();
        await page.getByLabel("Draft project").waitFor();
        await page.getByRole("button", { name: "Close sidebar" }).click();
        await button("Open menu").click();
        await page.getByRole("searchbox", { name: "Search threads" }).waitFor();
        if (screenshots) await page.screenshot({ path: join(screenshots, "draft.png") });
        await button("New thread").click();
        await page.getByLabel("Thread permissions").selectOption("approval-required");
        await page.getByLabel("Message", { exact: true }).fill("Review the release checklist");
        await button("Send message").click();
        await button("Stop generation").waitFor();
        const reply =
          "The release checklist is ready.\n\n- Run the compatibility suite.\n- Verify the platform archives.\n- Publish the checksums alongside the release.";
        await emit({
          method: "item/agentMessage/delta",
          params: { itemId: "reply", delta: reply },
        });
        await page.getByText("Run the compatibility suite.", { exact: true }).waitFor();
        await emit(
          {
            method: "item/completed",
            params: { item: { type: "agentMessage", id: "reply", text: reply } },
          },
          {
            id: "approval",
            method: "item/commandExecution/requestApproval",
            params: { command: "make build", reason: "Build the local release binary." },
          },
        );
        await button("Approve").waitFor();
        if (screenshots) await page.screenshot({ path: join(screenshots, "chat.png") });
        const second = await newPage();
        await second
          .getByRole("button", { name: "Review the release checklist", exact: true })
          .click();
        await second.getByRole("button", { name: "Approve", exact: true }).click();
        await button("Approve").waitFor({ state: "detached" });
        const reconnected = page.waitForEvent("websocket");
        await page.evaluate(() => window.disconnectFixture());
        await reconnected;
        await button("Stop generation").waitFor();
        await second.close();
        await page.reload();
        await page.getByText("Run the compatibility suite.", { exact: true }).waitFor();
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
        await button("main").click();
        await button("Send answer").click();
        await button("Send answer").waitFor({ state: "detached" });
        assert.match(await readFile(env.T3GO_FIXTURE_GATE + "-question-answer", "utf8"), /main/);
        await button("Settings").click();
        if (screenshots) await page.screenshot({ path: join(screenshots, "settings-light.png") });
        await page.getByLabel("Environment name").fill("Local development");
        await page.getByLabel("Environment name").press("Enter");
        await button("Appearance").click();
        await page.getByRole("combobox", { name: "Appearance" }).selectOption("Dark");
        await button("Close").click();
        await page.reload();
        await button("Settings").click();
        assert.equal(await page.getByLabel("Environment name").inputValue(), "Local development");
        assert.ok(await page.locator("html.dark").count());
        await button("Appearance").click();
        assert.equal(await page.getByRole("combobox", { name: "Appearance" }).inputValue(), "Dark");
        await button("General").click();
        if (screenshots) await page.screenshot({ path: join(screenshots, "settings.png") });
        await button("Close").click();
        await button("Stop generation").click();
        await writeFile(env.T3GO_FIXTURE_GATE, "");
        await button("Stop generation").waitFor({ state: "detached" });
        await page.getByLabel("Message", { exact: true }).fill("Continue");
        await button("Send message").click();
        await page.locator(".user-text").filter({ hasText: "Continue" }).waitFor();
        const threadId = await page.evaluate(() => JSON.parse(localStorage.getItem("t3go.thread")));
        for (let n = 0; n < 160; n++) {
          item(db, threadId, "history-" + n, 1000 + n, "assistant_message", {
            messageId: "historical-" + n,
            text: "History entry " + n,
            streaming: false,
          });
        }
        item(db, threadId, "recent-command", 1161, "command_execution", {
          input: "pwd",
          output: "/workspace/demo",
        });
        await page.reload();
        await page.getByText("History entry 159", { exact: true }).waitFor();
        await page.getByRole("button", { name: /command execution/ }).click();
        await page.getByText("/workspace/demo", { exact: false }).waitFor();
        for (
          let n = 0;
          n < 6 && !(await page.getByText("History entry 0", { exact: true }).count());
          n++
        )
          await button("Load earlier messages").click();
        await page.getByText("History entry 0", { exact: true }).waitFor();
        const viewer = await newPage(["orchestration:read"]);
        await viewer
          .getByRole("button", { name: "Review the release checklist", exact: true })
          .click();
        await viewer.getByText("History entry 159", { exact: true }).waitFor();
        await viewer.getByLabel("Message", { exact: true }).fill("Read-only draft");
        assert.equal(
          await viewer.getByRole("button", { name: "Send message", exact: true }).isEnabled(),
          false,
        );
        await viewer.getByRole("button", { name: "Settings", exact: true }).click();
        assert.equal(await viewer.getByLabel("Environment name").isEnabled(), false);
        await viewer.close();
        await page
          .getByRole("searchbox", { name: "Search threads" })
          .fill("no matching fixture title");
        await page.getByText("No matching threads", { exact: true }).waitFor();
        await page.getByRole("searchbox", { name: "Search threads" }).fill("");
        assert.deepEqual(failures, []);
        await page.setViewportSize({ width: 390, height: 844 });
        await button("Open menu").click();
        await button("Settings").waitFor();
        assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
        await button("New thread").click();
        await button("or start without a project").click();
        await page.getByRole("heading", { name: "What should we work on?" }).waitFor();
        assert.ok(await page.getByLabel("Message", { exact: true }).isVisible());
        console.log(
          "Browser pairing, launch, streaming, cross-client approval, refresh, question, settings, interrupt, continuation and mobile navigation passed.",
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
