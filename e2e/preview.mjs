// Launch a real development server in the project terminal and open its preview.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { join, resolve } from "node:path";
import { tmpdir } from "node:os";
import { connect, until, withServer } from "./server-fixture.mjs";

const threadId = "preview-thread";
async function exercise(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-preview-"));
  try {
    const work = join(dir, "project");
    await mkdir(work);
    await writeFile(
      join(work, "dev.mjs"),
      `
import {createServer} from "node:http";
import {writeFileSync} from "node:fs";
const server=createServer((req,res)=>{res.setHeader("Content-Type","text/html");res.end("<title>Project preview</title>");});
server.listen(0,"127.0.0.1",()=>{writeFileSync("listener.json",JSON.stringify({pid:process.pid,port:server.address().port}));console.log("PREVIEW_READY")});
`,
    );
    await withServer(binary, dir, async (_, __, auth) => {
      const client = await connect(auth);
      async function call(tag, input) {
        const r = await client.call(tag, input, 25000);
        assert.equal(r._tag, "Success", JSON.stringify(r));
        return r.value;
      }
      const key = { threadId, terminalId: "dev" };
      try {
        await call("server.reportClientActivity", {
          clientId: "project-preview",
          clientKind: "web",
          visible: true,
          focused: true,
          recentlyInteracted: true,
          scopes: [{ type: "thread", threadId }],
          observedAt: new Date().toISOString(),
        });
        await call("terminal.open", {
          ...key,
          cwd: work,
          env: { T3CODE_TERMINAL_SHELL: "/bin/sh" },
        });
        const terminal = client.stream("terminal.attach", {
          ...key,
          cols: 80,
          rows: 24,
        });
        await until(
          () => terminal.list.some((v) => v.type === "snapshot"),
          "terminal attached",
        );
        const discover = client.stream("subscribeDiscoveredLocalServers", {});
        await until(() => discover.list.length, "initial local servers");
        await call("terminal.write", {
          ...key,
          data: '"' + process.execPath + '" dev.mjs\n',
        });
        await until(
          () =>
            terminal.list.some(
              (v) => v.type === "output" && v.data.includes("PREVIEW_READY"),
            ),
          "development server listening",
        );
        const { pid, port } = JSON.parse(
          await readFile(join(work, "listener.json"), "utf8"),
        );
        const found = await until(
          () =>
            discover.list
              .flatMap((v) => v.servers)
              .find((v) => v.port === port),
          "owned development server",
        );
        assert.equal(found.pid, pid);
        assert.deepEqual(found.terminal, key);
        assert.equal(found.url, "http://localhost:" + port);
        const resource = "http://127.0.0.1:" + port + "/app";
        const selected = client.stream("subscribeDiscoveredLocalServers", {
          configuredUrls: [resource],
        });
        await until(
          () =>
            selected.list.some(
              (v) =>
                v.configuredUrlProbing &&
                v.servers.some((s) => s.url === resource && s.pid === pid),
            ),
          "configured application URL",
        );
        const events = client.stream("subscribePreviewEvents", {});
        const before = await call("preview.list", { threadId });
        assert.deepEqual(before.sessions, []);
        const opened = await call("preview.open", {
          threadId,
          url: resource.replace("http://", ""),
          runtime: "desktop",
          reveal: true,
        });
        const tab = { threadId, tabId: opened.tabId };
        assert.deepEqual(opened.navStatus, {
          _tag: "Loading",
          url: resource,
          title: "",
        });
        assert.deepEqual(opened.viewport, { _tag: "fill" });
        const page = await fetch(opened.navStatus.url);
        assert.ok(page.ok);
        const title = /<title>(.*?)<\/title>/.exec(await page.text())[1];
        const navStatus = { _tag: "Success", url: resource, title };
        await call("preview.reportStatus", {
          ...tab,
          navStatus,
          canGoBack: false,
          canGoForward: false,
        });
        const viewport = { _tag: "freeform", width: 960, height: 640 };
        assert.deepEqual(
          (await call("preview.resize", { ...tab, viewport })).viewport,
          viewport,
        );
        const adjusted = await call("preview.adjust", {
          ...tab,
          colorScheme: "dark",
          zoomFactor: 1.25,
          hardReload: true,
        });
        assert.equal(adjusted.colorScheme, "dark");
        const listed = await call("preview.list", { threadId });
        assert.deepEqual(listed.sessions, [adjusted]);
        assert.deepEqual(adjusted.navStatus, navStatus);
        await call("preview.close", tab);
        const after = await call("preview.list", { threadId });
        assert.deepEqual(after.sessions, []);
        await until(
          () => events.list.some((e) => e.type === "closed"),
          "preview closed",
        );
        const observed = events.list.filter((e) => e.tabId === tab.tabId);
        assert.deepEqual(
          observed.map((e) => e.type),
          ["opened", "navigated", "resized", "resized", "closed"],
        );
        assert.deepEqual(
          observed.map((e) => e.revision),
          [1, 2, 3, 4, 5].map((i) => before.revision + i),
        );
        assert.ok(observed.every((e) => e.serverEpoch === after.serverEpoch));
        assert.deepEqual(observed[3].request, { hardReload: true });
      } finally {
        try {
          await call("terminal.close", key);
        } finally {
          client.close();
        }
      }
    });
    console.log(
      binary,
      "terminal server discovered, preview opened, navigated, adjusted and closed",
    );
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
assert.ok(process.argv.length > 2, "pass server executables");
for (const path of process.argv.slice(2)) await exercise(resolve(path));
