// Compare complete text messages as delivered to a browser WebSocket.
import assert from "node:assert/strict";
import { once, on } from "node:events";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { withServer } from "./server-fixture.mjs";

const limit = 48 * 1024;
const marker = "\x1e";
const pong = '{"_tag":"Pong"}';

function reply(id, name, contents) {
  return JSON.stringify({
    _tag: "Exit",
    requestId: id,
    exit: {
      _tag: "Success",
      value: {
        relativePath: name,
        contents,
        byteLength: Buffer.byteLength(contents),
        truncated: false,
      },
    },
  });
}

function wireParts(text, framed) {
  if (!framed) return [text];
  const result = [];
  let part = "",
    size = 1;
  for (const character of text) {
    const bytes = Buffer.byteLength(character);
    if (size + bytes > limit) {
      result.push(marker + part);
      part = "";
      size = 1;
    }
    size += bytes;
    part += character;
  }
  result.push(part);
  return result;
}

function ascii(length) {
  let n = length;
  for (;;) {
    const text = "a".repeat(n);
    const delta = length - Buffer.byteLength(reply(1, "a.txt", text));
    if (!delta) return text;
    n += delta;
  }
}

async function exercise(binary) {
  const root = await mkdtemp(path.join(os.tmpdir(), "t3-parts-"));
  let count = 0;
  try {
    await withServer(binary, root, async (_, __, { base, cookie }) => {
      async function open(query) {
        const r = await fetch(base + "/api/auth/websocket-ticket/rpc", {
          method: "POST",
          headers: { cookie },
        });
        assert.equal(r.status, 200);
        const ws = new WebSocket(
          base.replace("http:", "ws:") +
            "/ws?orchestrationProtocol=2&wsTicket=" +
            (await r.json()).ticket +
            query,
        );
        const messages = on(ws, "message", {
          signal: AbortSignal.timeout(60000),
          close: ["close"],
        });
        await once(ws, "open", { signal: AbortSignal.timeout(5000) });
        return {
          async next() {
            const event = await messages.next();
            assert.equal(event.done, false);
            const data = event.value[0].data;
            assert.equal(typeof data, "string");
            return data;
          },
          send(value) {
            ws.send(JSON.stringify(value));
          },
          read(id, name) {
            ws.send(
              JSON.stringify({
                _tag: "Request",
                id,
                tag: "projects.readFile",
                payload: { cwd: root, relativePath: name },
                headers: [],
              }),
            );
          },
          close() {
            messages.return();
            ws.close();
          },
        };
      }
      async function check(socket, expected) {
        for (const [i, value] of expected.entries()) {
          const actual = await socket.next();
          assert(
            actual === value,
            "text differs in part " +
              i +
              " (expected " +
              Buffer.byteLength(value) +
              " bytes, got " +
              Buffer.byteLength(actual) +
              ")",
          );
        }
        count++;
      }
      async function idle(query) {
        const socket = await open(query);
        const start = performance.now();
        try {
          await delay(5500);
          socket.send({ _tag: "Ping" });
          await check(socket, [pong]);
          for (const seconds of [20, 40]) {
            await check(socket, [pong]);
            assert(
              Math.abs((performance.now() - start) / 1000 - seconds) < 4,
              "heartbeat timing at " + seconds + "s",
            );
          }
        } finally {
          socket.close();
        }
      }
      async function transfers() {
        const unicode = '😀\u754cé\u2028\u2029\\u2028\\\\\u2029\x1e"\n<>&'.repeat(
          3000,
        );
        // Place a four-byte scalar with only two bytes left in the first part.
        const offset =
          reply(1, "a.txt", "").indexOf('"contents":"') + '"contents":"'.length;
        const inputs = [
          ascii(limit - 1),
          ascii(limit),
          ascii(limit + 1),
          ascii(2 * (limit - 1)),
          ascii(2 * (limit - 1) + 1),
          "a".repeat(limit - 3 - offset) + unicode,
        ];
        for (const query of [
          "",
          "&frameParts",
          "&frameParts=",
          "&frameParts=0",
          "&frameParts=1",
        ]) {
          const socket = await open(query);
          try {
            for (const contents of inputs) {
              await writeFile(path.join(root, "a.txt"), contents);
              socket.read(1, "a.txt");
              await check(
                socket,
                wireParts(reply(1, "a.txt", contents), !!query),
              );
            }
          } finally {
            socket.close();
          }
        }
        const a = inputs.at(-1),
          b = "z".repeat(limit * 5);
        await writeFile(path.join(root, "b.txt"), b);
        const socket = await open("&frameParts=1");
        try {
          const batch = new Map([
            [1, wireParts(reply(1, "a.txt", a), true)],
            [2, wireParts(reply(2, "b.txt", b), true)],
          ]);
          socket.read(1, "a.txt");
          socket.read(2, "b.txt");
          while (batch.size) {
            const first = await socket.next();
            const found = [...batch].find(([, parts]) => parts[0] === first);
            assert(found, "start of one complete reply");
            await check(socket, found[1].slice(1));
            batch.delete(found[0]);
          }
          socket.read(3, "b.txt");
          assert((await socket.next()).startsWith(marker));
        } finally {
          socket.close();
        }
        const retry = await open("&frameParts=1");
        try {
          retry.read(3, "b.txt");
          await check(retry, wireParts(reply(3, "b.txt", b), true));
        } finally {
          retry.close();
        }
      }
      await Promise.all([idle(""), idle("&frameParts=1"), transfers()]);
    });
    return count;
  } finally {
    await rm(root, { recursive: true, force: true });
  }
}
const results = await Promise.all(
  process.argv.slice(2).map((p) => exercise(path.resolve(p))),
);
assert.equal(results.length, 2);
assert.equal(results[0], results[1]);
console.log(
  results[0] +
    " WebSocket frame and heartbeat observations matched per backend",
);
