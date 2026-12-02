// Follow the preview tools with the credential delivered to a live provider turn.
import assert from "node:assert/strict";
import { once } from "node:events";
import { readFileSync } from "node:fs";
import { mkdir, mkdtemp, realpath, rm, symlink } from "node:fs/promises";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";

async function exercise(binary) {
  const dir = await realpath(await mkdtemp(join(tmpdir(), "t3-mcp-preview-")));
  const env = await peerProvider(dir);
  const site = createServer((req, res) => {
    res.setHeader("content-type", "text/html");
    const title = req.url === "/next" ? "Details" : "Project preview";
    res.end(
      `<title>${title}</title><h1>Welcome</h1><a href="/next">Continue</a><input type="password" value="fixture-secret"><span>fixture-secret</span>
      <label>Search <input id="query" oninput="document.querySelector('output').textContent=this.value"></label><output></output>
      <select id="color"><option>red</option><option>blue</option></select>`,
    );
  }).listen(0, "127.0.0.1");
  await once(site, "listening");
  try {
    if (process.env.T3GO_PREVIEW_BROWSER_CACHE) {
      await mkdir(join(dir, "tools"));
      await symlink(
        resolve(process.env.T3GO_PREVIEW_BROWSER_CACHE),
        join(dir, "tools", "chrome-headless-shell"),
        "dir",
      );
    }
    await withServer(
      binary,
      dir,
      async (db, _, auth) => {
        const c = await connect(auth);
        const rpc = async (tag, args) => {
          const r = await c.call(tag, args);
          assert.equal(r._tag, "Success", JSON.stringify(r));
          return r.value;
        };
        try {
          await rpc("server.updateSettings", {
            patch: { enableAgentBrowserAccess: true },
          });
          await rpc("projects.mutate", {
            type: "project.create",
            projectId: "p",
            commandId: "p",
            title: "Preview",
            workspaceRoot: dir,
          });
          await rpc("orchestration.launchThread", {
            threadId: "agent",
            commandId: "launch",
            projectId: "p",
            title: "Preview",
            modelSelection: { instanceId: "codex", model: "fixture" },
            runtimeMode: "full-access",
            interactionMode: "default",
            workspaceStrategy: { type: "root" },
            initialMessage: {
              messageId: "first",
              text: "Inspect project preview",
              attachments: [],
            },
          });
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE status='running'",
                )
                .get(),
            "live agent",
          );
          const config = readFileSync(env.T3GO_FIXTURE_LOG, "utf8")
            .trim()
            .split("\n")
            .map(JSON.parse)
            .find(([m]) => m === "thread/start")[1].config[
            "mcp_servers.t3-code"
          ];
          const token = config.http_headers.Authorization.slice(7);
          const call = (name, args = {}) =>
            outsideCall(auth.base, token, name, args);
          const list = await fetch(config.url, {
            method: "POST",
            headers: {
              ...config.http_headers,
              accept: "application/json, text/event-stream",
              "content-type": "application/json",
              "mcp-method": "tools/list",
              "mcp-protocol-version": "2026-07-28",
            },
            body: JSON.stringify({
              jsonrpc: "2.0",
              id: 1,
              method: "tools/list",
              params: {
                _meta: {
                  "io.modelcontextprotocol/protocolVersion": "2026-07-28",
                  "io.modelcontextprotocol/clientCapabilities": {},
                },
              },
            }),
          }).then((r) => r.json());
          const names = list.result.tools.map((t) => t.name);
          for (const name of [
            "preview_open",
            "preview_status",
            "preview_snapshot",
            "preview_navigate",
            "t3_preview_list",
            "t3_preview_close",
          ])
            assert.ok(names.includes(name), name);
          const ok = async (name, args) => {
            const result = await call(name, args);
            assert.equal(
              result.isError,
              false,
              JSON.stringify(result.content[0]),
            );
            return result.structuredContent;
          };
          const empty = await ok("preview_status");
          assert.equal(empty.available, false);
          assert.deepEqual(
            empty.profiles.map((p) => p.id),
            ["default", "incognito"],
          );
          const port = site.address().port,
            address = `http://localhost:${port}/`;
          const opened = await ok("preview_open", {
            open: false,
            target: { kind: "environment-port", port },
          });
          const tabId = opened.tabId;
          assert.equal(opened.url, address);
          assert.equal(opened.title, "Project preview");
          assert.deepEqual(opened.control, {
            owner: "agent",
            ownedByCaller: true,
            generation: 0,
          });
          assert.deepEqual(opened.viewport, { width: 1280, height: 800 });
          assert.equal(opened.visible, false);
          const page = await call("preview_snapshot");
          assert.equal(page.isError, false, JSON.stringify(page.content[0]));
          const snapshot = page.structuredContent;
          assert.equal(snapshot.url, address);
          assert.match(snapshot.visibleText, /Welcome\s+Continue/);
          assert.doesNotMatch(JSON.stringify(page), /fixture-secret/);
          assert.match(
            snapshot.accessibilityTree,
            /link "Continue" \[ref=t3-[^\]]+\]/,
          );
          assert.deepEqual(snapshot.screenshot, {
            mimeType: "image/png",
            width: 1280,
            height: 800,
          });
          assert.deepEqual(JSON.parse(page.content[1].text), snapshot);
          assert.ok(
            snapshot.networkEntries.some(
              (r) =>
                r.url === address && r.method === "GET" && r.status === 200,
            ),
          );
          assert.ok(
            snapshot.actionTimeline.some(
              (a) => a.action === "navigate" && a.status === "succeeded",
            ),
          );
          const images = await call("preview_snapshot", {
            tabId,
            includeImage: true,
            save: true,
          });
          assert.equal(
            images.isError,
            false,
            JSON.stringify(images.content[0]),
          );
          const image = Buffer.from(
            images.content.find((x) => x.type === "image").data,
            "base64",
          );
          const full = readFileSync(images.structuredContent.screenshotPath);
          assert.deepEqual(
            [image.readUInt32BE(16), image.readUInt32BE(20)],
            [1280, 800],
          );
          assert.deepEqual(
            [full.readUInt32BE(16), full.readUInt32BE(20)],
            [2560, 1600],
          );
          const reference = /link "Continue" \[ref=([^\]]+)/.exec(
            images.structuredContent.accessibilityTree,
          )[1];
          const action = (action, args) =>
            ok("preview_act", { tabId, action, ...args });
          await action("type", {
            locator: "#query",
            text: "Find this project",
            clear: true,
          });
          await ok("preview_wait_for", { tabId, text: "Find this project" });
          const chosen = await action("select", {
            locator: "#color",
            values: ["blue"],
          });
          assert.deepEqual(chosen.selected, ["blue"]);
          await action("click", { locator: "aria-ref=" + reference });
          await ok("preview_wait_for", {
            tabId,
            urlIncludes: "/next",
            locator: "h1",
          });
          const afterClick = await ok("preview_snapshot", { tabId });
          assert.equal(afterClick.title, "Details");
          assert.ok(
            afterClick.actionTimeline.some(
              (a) => a.action === "click" && a.status === "succeeded",
            ),
          );
          const next = await ok("preview_navigate", {
            tabId,
            url: address + "next",
          });
          assert.equal(next.title, "Details");
          assert.equal(next.tabId, tabId);
          const reopened = await ok("preview_open", {
            open: false,
            url: address,
          });
          assert.equal(reopened.tabId, tabId);
          const listing = await ok("t3_preview_list");
          assert.equal(listing.nextCursor, null);
          assert.equal(listing.sessions.length, 1);
          assert.equal(listing.sessions[0].navStatus.title, "Project preview");
          const client = await rpc("preview.list", { threadId: "agent" });
          assert.equal(client.sessions[0].tabId, tabId);
          assert.deepEqual(await ok("t3_preview_close", { tabId }), {});
          assert.deepEqual((await ok("t3_preview_list")).sessions, []);
          assert.equal((await ok("preview_status")).available, false);
          console.log(
            binary,
            "passed agent-owned browser preview, snapshot, PNG, form input, click, wait, navigate, reuse and close",
          );
        } finally {
          c.close();
        }
      },
      env,
    );
  } finally {
    site.close();
    await rm(dir, { recursive: true, force: true });
  }
}
for (const binary of process.argv.slice(2)) await exercise(resolve(binary));
