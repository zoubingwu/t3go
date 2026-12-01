// Pass both server binaries and the ws package directory from the pinned upstream build.
import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import { once } from "node:events";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { createRequire } from "node:module";
import os from "node:os";
import path from "node:path";
import { withServer } from "./server-fixture.mjs";

const [official, native, wsModule] = process.argv
  .slice(2)
  .map((p) => path.resolve(p));
const WS = createRequire(import.meta.url)(wsModule);
const wait = (ws, name) =>
  once(ws, name, { signal: AbortSignal.timeout(5000) });
const contents = randomBytes(6000).toString("base64") + "<>&";

async function exercise(binary) {
  const root = await mkdtemp(path.join(os.tmpdir(), "t3-ws-"));
  const records = [];
  try {
    await withServer(binary, root, async (db, get, { base, cookie }) => {
      const ticket = await fetch(base + "/api/auth/websocket-ticket/rpc", {
        method: "POST",
        headers: { cookie },
      });
      assert.equal(ticket.status, 200);
      const url = new URL("/ws", base.replace("http:", "ws:"));
      url.searchParams.set("orchestrationProtocol", "2");
      url.searchParams.set("wsTicket", (await ticket.json()).ticket);
      async function verify(subject, options, framed = false) {
        db.prepare("UPDATE auth_sessions SET subject = ?").run(subject);
        if (framed) url.searchParams.set("frameParts", "1");
        else url.searchParams.delete("frameParts");
        const file = path.join(root, "large.txt");
        await writeFile(file, contents);
        const ws = new WS(url, { perMessageDeflate: options });
        const enabled = options !== false && subject !== "desktop-bootstrap";
        const takeover = enabled && !options.serverNoContextTakeover;
        try {
          const upgrade = wait(ws, "upgrade");
          await wait(ws, "open");
          const [response] = await upgrade;
          const extension = response.headers["sec-websocket-extensions"] || "";
          const parameters = extension
            .split(";")
            .map((x) => x.trim())
            .sort();
          assert.equal(ws.extensions === "permessage-deflate", enabled);
          records.push(parameters);

          // Observe compressed payload sizes while letting the upstream client decode them.
          const deflate = ws._extensions["permessage-deflate"];
          let compressedBytes = 0;
          if (deflate) {
            const decompress = deflate.decompress.bind(deflate);
            deflate.decompress = (buffer, fin, cb) => {
              compressedBytes += buffer.length;
              return decompress(buffer, fin, cb);
            };
          }
          async function exchange(request) {
            const message = wait(ws, "message");
            compressedBytes = 0;
            ws.send(JSON.stringify(request));
            const [raw, binary] = await message;
            assert.equal(binary, false);
            assert.equal(raw.at(-1), 125);
            records.push([raw.length, compressedBytes > 0]);
            return [JSON.parse(raw), compressedBytes];
          }
          const [pong, small] = await exchange({ _tag: "Ping" });
          assert.deepEqual(pong, { _tag: "Pong" });
          assert.equal(small > 0, takeover);
          const read = {
            _tag: "Request",
            id: 1,
            tag: "projects.readFile",
            payload: { cwd: root, relativePath: "large.txt" },
            headers: [],
          };
          const [first, before] = await exchange(read);
          assert.equal(first.exit.value.contents, contents);
          const [second, after] = await exchange({ ...read, id: 2 });
          assert.deepEqual(second.exit, first.exit);
          assert.equal(before > 0, enabled);
          if (takeover)
            assert(after < before / 2, "reused compression dictionary");
          else if (enabled) assert(after > before / 2);
          if (options.serverNoContextTakeover) {
            const sample = structuredClone(first);
            sample.exit.value.contents = "";
            sample.exit.value.byteLength = 900;
            const overhead = Buffer.byteLength(JSON.stringify(sample));
            for (const length of [1023, 1024, 1025]) {
              const text = "a".repeat(length - overhead);
              await writeFile(file, text);
              const [reply, bytes] = await exchange({ ...read, id: 3 });
              assert.equal(reply.exit.value.contents, text);
              assert.equal(records.at(-1)[0], length);
              assert.equal(bytes > 0, length >= 1024);
            }
          }
          const control = wait(ws, "pong");
          ws.ping("control");
          assert.equal((await control)[0].toString(), "control");
        } finally {
          ws.terminate();
        }
      }
      for (const options of [
        false,
        true,
        { clientNoContextTakeover: true },
        { serverNoContextTakeover: true },
        { serverNoContextTakeover: true, clientNoContextTakeover: true },
      ]) {
        await verify("one-time-token", options);
      }
      await verify("cloud-connect", true);
      await verify("desktop-bootstrap", true);
      await verify("desktop-bootstrap", true, true);
    });
  } finally {
    await rm(root, { recursive: true, force: true });
  }
  return records;
}
const expected = await exercise(official);
assert.deepEqual(await exercise(native), expected);
console.log(
  "8 WebSocket compression configurations matched negotiation, message frames and repeated RPCs",
);
