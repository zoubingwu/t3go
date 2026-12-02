// Exercise the web client's media socket against a real server-rendered Chromium tab.
import assert from "node:assert/strict";
import { createServer } from "node:http";
import { once } from "node:events";
import { mkdir, mkdtemp, rm, symlink } from "node:fs/promises";
import { join, resolve } from "node:path";
import { tmpdir } from "node:os";
import { connect, until, withServer } from "./server-fixture.mjs";

async function viewer(auth, tab, interactive = true) {
  const grant = await fetch(auth.base + "/api/auth/websocket-ticket/media", {
    method: "POST",
    headers: { cookie: auth.cookie },
  });
  assert.ok(grant.ok);
  const u = new URL(
    "/api/preview-stream/ws",
    auth.base.replace("http:", "ws:"),
  );
  u.search = new URLSearchParams({
    ...tab,
    wsTicket: (await grant.json()).ticket,
    interactive: String(interactive),
  });
  const ws = new WebSocket(u);
  ws.binaryType = "arraybuffer";
  const states = [],
    frames = [];
  ws.onmessage = ({ data }) => {
    if (typeof data === "string") {
      states.push(JSON.parse(data));
      return;
    }
    const bytes = new Uint8Array(data);
    frames.push([bytes.length, bytes[0], bytes[1], bytes.at(-2), bytes.at(-1)]);
    ws.send(JSON.stringify({ type: "ack" }));
  };
  const closed = once(ws, "close").then(([e]) => e.code);
  await once(ws, "open", { signal: AbortSignal.timeout(65000) });
  return {
    ws,
    states,
    frames,
    closed,
    send: (x) => ws.send(JSON.stringify(x)),
  };
}

async function exercise(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-preview-stream-"));
  const site = createServer((req, res) => {
    res.setHeader("content-type", "text/html");
    const second = req.url.startsWith("/next");
    res.end(
      "<title>" +
        (second ? "Second page" : "First page") +
        "</title><style>body{background:" +
        (second ? "navy" : "coral") +
        '}a{position:absolute;inset:0}</style><a href="/next">Next</a>',
    );
  });
  try {
    // Both servers accept the same verified release directory. Keep browser profiles isolated.
    if (process.env.T3GO_PREVIEW_BROWSER_CACHE) {
      await mkdir(join(dir, "tools"));
      await symlink(
        resolve(process.env.T3GO_PREVIEW_BROWSER_CACHE),
        join(dir, "tools", "chrome-headless-shell"),
        "dir",
      );
    }
    site.listen(0, "127.0.0.1");
    await once(site, "listening");
    const url = "http://127.0.0.1:" + site.address().port + "/";
    await withServer(binary, dir, async (_, __, auth) => {
      const c = await connect(auth);
      const threadId = "preview-thread";
      const call = async (tag, input) => {
        const v = await c.call(tag, input);
        assert.equal(v._tag, "Success", JSON.stringify(v));
        return v.value;
      };
      const feed = c.stream("subscribePreviewEvents", {});
      let primary, watcher;
      try {
        const opened = await call("preview.open", {
          threadId,
          url,
          runtime: "server",
        });
        const tab = { threadId, tabId: opened.tabId };
        primary = await viewer(auth, tab);
        await until(
          () =>
            primary.states.some(
              (v) =>
                v.type === "control" && v.controller === "you" && v.canOperate,
            ),
          "controller",
        );
        await until(
          () =>
            primary.frames.some(
              ([n, a, b, y, z]) =>
                n > 400 && a === 255 && b === 216 && y === 255 && z === 217,
            ),
          "first JPEG",
        );
        await until(
          () =>
            feed.list.some(
              (v) => v.snapshot?.navStatus?.title === "First page",
            ),
          "first page title",
        );
        primary.send({ type: "resize", width: 960, height: 600 });
        await call("preview.adjust", { ...tab, zoomFactor: 1.25 });
        await until(
          () =>
            primary.states.some(
              (v) =>
                v.type === "viewport" && v.width === 768 && v.height === 480,
            ),
          "zoomed page viewport",
        );
        watcher = await viewer(auth, tab, false);
        await until(
          () =>
            watcher.states.some(
              (v) =>
                v.type === "control" &&
                v.controller === "another-viewer" &&
                v.canOperate === false,
            ),
          "read-only viewer",
        );
        for (const action of ["down", "up"])
          primary.send({
            type: "mouse",
            action,
            button: "left",
            buttons: action === "down" ? 1 : 0,
            x: 50,
            y: 50,
            clickCount: 1,
          });
        await until(
          () =>
            feed.list.some(
              (v) =>
                v.snapshot?.navStatus?.title === "Second page" &&
                v.snapshot.canGoBack,
            ),
          "navigation by clicking the rendered page",
        );
        primary.send({ type: "history", delta: -1 });
        await until(
          () =>
            feed.list.some(
              (v) =>
                v.snapshot?.navStatus?.title === "First page" &&
                v.snapshot.canGoForward,
            ),
          "back navigation",
        );
        const current = await call("preview.list", { threadId });
        assert.equal(current.sessions[0].headless, true);
        await call("preview.close", tab);
        assert.deepEqual(
          await Promise.race([
            Promise.all([primary.closed, watcher.closed]),
            new Promise((_, reject) => {
              const t = setTimeout(
                () => reject(Error("viewers did not close")),
                8000,
              );
              t.unref();
            }),
          ]),
          [4404, 4404],
        );
        const remaining = await call("preview.list", { threadId });
        assert.deepEqual(remaining.sessions, []);
        const gone = await viewer(auth, tab, false);
        assert.equal(await gone.closed, 4404);
        console.log(
          binary,
          "Chromium streamed JPEGs, clicked link, navigated back and closed both viewers",
        );
      } catch (error) {
        error.message +=
          " " +
          JSON.stringify({
            states: primary?.states.slice(-3),
            frames: primary?.frames.slice(-2),
            navigation: feed.list
              .filter((v) => v.snapshot)
              .slice(-2)
              .map((v) => v.snapshot.navStatus),
          });
        throw error;
      } finally {
        primary?.ws.close();
        watcher?.ws.close();
        c.close();
      }
    });
  } finally {
    site.closeAllConnections();
    await new Promise((done) => site.close(done));
    await rm(dir, { recursive: true, force: true });
  }
}
assert.ok(process.argv.length > 2, "pass server executables");
for (const bin of process.argv.slice(2)) await exercise(resolve(bin));
