// Compare the paired RPCs, raw upload stream and unsigned browser download on both servers.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { setTimeout as delay } from "node:timers/promises";
import {
  mkdtemp,
  mkdir,
  readFile,
  readdir,
  realpath,
  rm,
  stat,
  writeFile,
  utimes,
} from "node:fs/promises";
import { createHash, createHmac } from "node:crypto";
import os from "node:os";
import path from "node:path";
import { firstFrame, withServer } from "./server-fixture.mjs";
const [official, go] = process.argv.slice(2);
const home = await realpath(
  await mkdtemp(path.join(os.tmpdir(), "t3-attachments-")),
);
const dir = path.join(home, "userdata/attachments");
const time = new Date("2025-01-01T00:00:00Z");
const digest = (b) => createHash("sha256").update(b).digest("hex");
const ok = (r) => {
  assert.equal(r._tag, "Success", JSON.stringify(r));
  return r.value;
};
const mint = (c, p) => firstFrame(c, "attachments.createUploadUrl", p);
const signed = (c, id, extra = {}) =>
  firstFrame(c, "assets.createUrl", {
    resource: { _tag: "attachment", attachmentId: id, ...extra },
  });
const discard = (c, id) =>
  firstFrame(c, "attachments.delete", { attachmentId: id });
const claims = (url) =>
  JSON.parse(
    Buffer.from(
      url.split("/")[3] === "upload"
        ? url.split("/")[4].split(".")[0]
        : url.split("/")[3].split(".")[0],
      "base64url",
    ),
  );
async function post(c, url, b, stream = false, headers = {}) {
  const r = await fetch(c.base + url, {
    method: "POST",
    headers,
    body: stream
      ? new ReadableStream({
          start(s) {
            s.enqueue(Buffer.from(b));
            s.close();
          },
        })
      : b,
    duplex: "half",
  });
  return [
    r.status,
    r.headers.get("content-type"),
    r.headers.get("access-control-allow-origin"),
    await r.text(),
  ];
}
async function get(c, url, options = {}) {
  const r = await fetch(c.base + url, {
    ...options,
    headers: { "accept-encoding": "identity", ...options.headers },
  });
  const body = Buffer.from(await r.arrayBuffer());
  const headers = Object.fromEntries(
    [
      "content-type",
      "content-disposition",
      "content-security-policy",
      "cache-control",
      "accept-ranges",
      "content-range",
      "x-content-type-options",
    ].map((h) => [h, r.headers.get(h)]),
  );
  return [r.status, headers, body.length, digest(body)];
}
const img = Buffer.alloc(24);
img.set([137, 80, 78, 71, 13, 10, 26, 10]);
img.write("IHDR", 12);
img.writeUInt32BE(80, 16);
img.writeUInt32BE(30, 20);
const imgInput = {
  name: " clipboard.png ",
  mimeType: "image/png",
  sizeBytes: img.length,
};
async function exercise(binary, reference) {
  const seen = [],
    diffs = [];
  const check = (label, value) => {
    if (reference) {
      try {
        assert.deepEqual([label, value], reference[seen.length], label);
      } catch (e) {
        diffs.push(e.message);
      }
    }
    seen.push([label, value]);
  };
  let retained;
  await withServer(binary, home, async (db, _, c) => {
    const savedScopes = db
      .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
      .get().scopes;
    const setScopes = (v) =>
      db.prepare("UPDATE auth_sessions SET scopes=?").run(v);
    const upload = async (label, p) => {
      const result = ok(await mint(c, p)),
        cl = claims(result.relativeUrl);
      assert.equal(cl.expiresAt, result.expiresAt);
      assert.equal(cl.attachmentId, result.attachmentId);
      assert(Math.abs(result.expiresAt - Date.now() - 600000) < 15000);
      assert.match(
        result.attachmentId,
        /^pending-[0-9a-f-]{36}(?:-[a-z0-9]{1,10})?$/,
      );
      check(label + " upload claims", {
        ...cl,
        attachmentId: result.attachmentId.replace(
          /^pending-[0-9a-f-]{36}/,
          "pending-UUID",
        ),
        expiresAt: "10m",
      });
      return result;
    };
    const putSigned = async (label, id, extra) => {
      const result = ok(await signed(c, id, extra)),
        cl = claims(result.relativeUrl);
      assert.equal(result.expiresAt, cl.expiresAt);
      if (cl.mimeType === "text/html")
        assert.equal(result.expiresAt % 1800000, 0);
      else assert(Math.abs(result.expiresAt - Date.now() - 3600000) < 15000);
      const name = decodeURIComponent(
        result.relativeUrl.split("/").at(-1),
      ).replace(id, "ID");
      check(label + " download claims", {
        ...cl,
        attachmentId: "ID",
        expiresAt: "valid",
        name,
        dimensions: result.imageDimensions ?? null,
      });
      check(label + " GET", await get(c, result.relativeUrl));
      return result.relativeUrl;
    };
    const stale = "pending-00000000-0000-0000-0000-000000000001-docx.docx";
    for (const name of [
      stale,
      stale + ".txt",
      "interrupted.part",
      "keep.png",
    ]) {
      await writeFile(path.join(dir, name), "stale");
      await utimes(path.join(dir, name), time, time);
    }
    const keyPath = path.join(
      home,
      "userdata/secrets/asset-access-signing-key.bin",
    );
    await mkdir(keyPath);
    check("signing key read failure", await mint(c, imgInput));
    await rm(keyPath, { recursive: true });
    const up = await upload("default image", imgInput);
    check("sweep", await readdir(dir));
    const posted = await post(c, up.relativeUrl, img, false, {
      origin: "https://example.invalid",
    });
    assert.equal(posted[0], 204);
    check("signed upload", posted);
    check("duplicate", await post(c, up.relativeUrl, img));
    const changed = Buffer.from(img);
    changed[0] = 0;
    check("conflicting bytes", await post(c, up.relativeUrl, changed));
    check("declared size", await post(c, up.relativeUrl, Buffer.alloc(6)));
    check(
      "stream too short",
      await post(c, up.relativeUrl, Buffer.alloc(4), true),
    );
    check(
      "stream too long",
      await post(c, up.relativeUrl, Buffer.alloc(54), true),
    );
    check("stream complete", await post(c, up.relativeUrl, img, true));
    check(
      "missing token",
      await post(c, "/api/attachments/upload/invalid", img),
    );
    const file = path.join(dir, up.attachmentId + ".png");
    assert.deepEqual(await readFile(file), img);
    const url = await putSigned("image", up.attachmentId, {
      mimeType: "text/html",
      fileName: "image.png",
    });
    retained = { url, upload: up.relativeUrl, id: up.attachmentId };
    check("range", await get(c, url, { headers: { range: "bytes=1-3" } }));
    check("HEAD", await get(c, url, { method: "HEAD" }));
    setScopes('["orchestration:read"]');
    check("mint scope", await mint(c, imgInput));
    check("discard scope", await discard(c, "missing"));
    check("image read scope", (await signed(c, up.attachmentId))._tag);
    check(
      "persist scope",
      await firstFrame(c, "assets.persistChatAttachments", {
        threadId: "t",
        messageId: "m",
        attachments: [],
      }),
    );
    setScopes(savedScopes);
    const key = await readFile(
      path.join(home, "userdata/secrets/asset-access-signing-key.bin"),
    );
    const sign = (claim) => {
      const p = Buffer.from(JSON.stringify(claim)).toString("base64url");
      return p + "." + createHmac("sha256", key).update(p).digest("base64url");
    };
    const old = claims(up.relativeUrl);
    delete old.type;
    check(
      "legacy signed image",
      await post(c, "/api/attachments/upload/" + sign(old), img),
    );
    check(
      "expired upload",
      await post(
        c,
        "/api/attachments/upload/" +
          sign({ ...old, expiresAt: Date.now() - 10000 }),
        img,
      ),
    );
    const race = await upload("race", {
      type: "file",
      name: "busy.txt",
      mimeType: "text/plain",
      sizeBytes: 4,
    });
    const statuses = await Promise.all(
      ["left", "rite"].map((x) => post(c, race.relativeUrl, x)),
    );
    check("competing writes", statuses.map((x) => x[0]).sort());
    const retainedBytes = await readFile(
      path.join(dir, race.attachmentId + ".txt"),
      "utf8",
    );
    assert(["left", "rite"].includes(retainedBytes));
    assert.equal(statuses[retainedBytes === "left" ? 0 : 1][0], 204);
    check(
      "partials cleaned",
      (await readdir(dir)).filter((f) => f.endsWith(".part")),
    );
    const interrupted = await upload("interrupt", {
      type: "file",
      name: "interrupt.bin",
      mimeType: "application/octet-stream",
      sizeBytes: 2048,
    });
    let producer;
    const abort = new AbortController();
    const inflight = fetch(c.base + interrupted.relativeUrl, {
      method: "POST",
      duplex: "half",
      signal: abort.signal,
      body: new ReadableStream({
        start(s) {
          producer = s;
          s.enqueue(Buffer.alloc(128));
        },
      }),
    }).catch(() => null);
    const pending = async () =>
      (await readdir(dir)).filter((name) =>
        name.startsWith(interrupted.attachmentId),
      );
    for (
      let n = 0;
      n < 200 && !(await pending()).some((name) => name.endsWith(".part"));
      n++
    )
      await delay(10);
    assert((await pending()).some((name) => name.endsWith(".part")));
    abort.abort();
    producer.close();
    await inflight;
    for (let n = 0; n < 200 && (await pending()).length; n++) await delay(10);
    check("disconnect cleanup", await pending());
    check(
      "retry after disconnect",
      await post(c, interrupted.relativeUrl, Buffer.alloc(2048)),
    );
    const book = JSON.stringify({
      cells: [
        { cell_type: "markdown", source: ["Hi", " \u4e16\u754c"] },
        {
          cell_type: "code",
          source: "display(x)",
          outputs: [
            { output_type: "stream", text: ["12345\r", "🎉!\n"] },
            { data: { "text/plain": " ", "text/markdown": "**bold**" } },
            {
              output_type: "error",
              ename: "SyntaxError",
              evalue: "bad",
              traceback: ["\x1b[31mred\x1b[0m"],
            },
          ],
        },
      ],
    });
    for (const [label, body] of [
      ["notebook", book],
      ["bad notebook", "{"],
      ["empty notebook", '{"cells":[]}'],
      [
        "truncated notebook",
        JSON.stringify({ cells: [{ source: "🎉".repeat(510000) }] }),
      ],
    ]) {
      const q = await upload(label, {
        type: "file",
        name: "test.ipynb",
        mimeType: "application/json",
        sizeBytes: Buffer.byteLength(body),
      });
      check(label + " upload", await post(c, q.relativeUrl, body));
      const sidecar = path.join(dir, q.attachmentId + ".ipynb.txt");
      let txt = null;
      try {
        txt = await readFile(sidecar, "utf8");
      } catch (e) {
        if (e.code !== "ENOENT") throw e;
      }
      if (label === "notebook") {
        assert(txt?.includes("**bold**"));
        assert(txt.includes("SyntaxError: bad"));
      }
      check(
        label + " extracted",
        label === "truncated notebook" && txt !== null
          ? [txt.length, digest(txt)]
          : txt,
      );
      ok(await discard(c, q.attachmentId));
    }

    const cases = [
      [
        "formatted",
        String.raw`{\rtf1\ansi A\tab {\b bold}\par\emdash end {\*\skip omit}} `,
      ],
      [
        "hidden",
        String.raw`{\rtf1 {\header hide}A{\v hidden}B{\deleted gone}\cell C\row D}`,
      ],
      ["UTF-16", String.raw`{\rtf1\uc1\u-10179?\u-8631?\uc2\u20013ab!}`],
      [
        "code pages",
        String.raw`{\rtf1\ansi\ansicpg1251 \'cf\'f0\'e8\'e2\'e5\'f2 {\ansicpg1252\'e9}}`,
      ],
      [
        "font encoding",
        String.raw`{\rtf1{\fonttbl{\f0\fcharset0 default;}{\f1\fcharset128 japanese;}}\deff0\f1\'82\'a0\f0\'e9}`,
      ],
      ["binary", String.raw`{\rtf1 A{\pict\bin6 {}page}B}`],
      ["unknown codepage", String.raw`{\rtf1\ansicpg19999 abc}`],
      ["invalid", "plain text"],
      ["depth", "{\\rtf1 hello" + "{".repeat(130)],
    ];
    for (const [label, body] of cases) {
      const q = await upload("RTF " + label, {
        type: "file",
        name: "note.rtf",
        mimeType: "application/rtf",
        sizeBytes: Buffer.byteLength(body),
      });
      assert.equal((await post(c, q.relativeUrl, body))[0], 204);
      const file = path.join(dir, q.attachmentId + ".rtf");
      const worker = spawnSync(binary, ["__document-text", file, ".rtf"], {
        env: { ...process.env, HOME: home, T3CODE_HOME: home },
        encoding: "utf8",
      });
      check("RTF " + label + " worker", [worker.status, worker.stdout]);
      let extracted = null;
      try {
        extracted = await readFile(file + ".txt", "utf8");
      } catch (e) {
        if (e.code !== "ENOENT") throw e;
      }
      assert.equal(extracted, worker.status === 0 ? worker.stdout : null);
      if (label === "code pages") assert.equal(extracted, "Привет é");
      if (label === "font encoding") assert.equal(extracted, "あé");
    }
    for (const [label, ext, mime, body] of [
      [
        "html",
        "html",
        "text/html",
        "<!doctype html><html><body>Hello</body></html>",
      ],
      ["svg name", "other", "image/svg+xml; charset=UTF-8", "<svg/>"],
      ["pdf", "pdf", "application/pdf", "PDF"],
      ["video", "mp4", "video/mp4; extra=true", "film"],
      ["text", "txt", "text/plain", "a note"],
      ["reserved", "part", "application/octet-stream", "bin"],
      ["archive", "zip", "application/zip", "zip"],
      ["unknown", "x11", "image/svg+xmlx", "bin"],
    ]) {
      const name = label === "svg name" ? "sprite" : "data." + ext;
      const p = await upload(label, {
        type: "file",
        name,
        mimeType: mime,
        sizeBytes: Buffer.byteLength(body),
      });
      const responses = await Promise.all([
        post(c, p.relativeUrl, body),
        post(c, p.relativeUrl, body),
      ]);
      assert(responses.every((r) => r[0] === 204));
      const fallback = await putSigned(label + " default", p.attachmentId, {
        mimeType: mime,
        fileName: '\u4f60\u597d 📄".' + ext,
      });
      await putSigned(label + " inline", p.attachmentId, {
        mimeType: mime,
        disposition: "inline",
      });
      if (ext === "html")
        await putSigned("MCP app", p.attachmentId, {
          disposition: "inline",
          renderIntent: "mcp-app",
        });
      const dataPath = (await readdir(dir)).find((f) =>
        f.startsWith(p.attachmentId + "."),
      );
      await writeFile(path.join(dir, dataPath + ".txt"), "extracted");
      check(label + " delete", await discard(c, p.attachmentId));
      assert(
        !(await readdir(dir)).some((f) => f.startsWith(p.attachmentId + ".")),
      );
      check(label + " deleted URL", await get(c, fallback));
      check(label + " repeat delete", await discard(c, p.attachmentId));
    }
    for (const [label, p] of [
      ["zero", { ...imgInput, sizeBytes: 0 }],
      ["negative", { ...imgInput, sizeBytes: -1 }],
      ["fraction", { ...imgInput, sizeBytes: 1.3 }],
      ["missing name", { mimeType: "image/png", sizeBytes: 2 }],
      ["invalid MIME", { ...imgInput, type: "image", mimeType: "text/plain" }],
      ["unknown type", { ...imgInput, type: "other" }],
      ["oversized image", { ...imgInput, type: "image", sizeBytes: 10485761 }],
      ["oversized file", { ...imgInput, type: "file", sizeBytes: 52428801 }],
    ]) {
      check("input " + label, await mint(c, p));
    }
    const persist = (
      attachments,
      threadId = "Thread ##& Ä foo",
      messageId = "\u6d88\u606f & 📄",
    ) =>
      firstFrame(c, "assets.persistChatAttachments", {
        threadId,
        messageId,
        attachments,
      });
    const a = {
      type: "image",
      name: "image.png",
      mimeType: "image/png",
      dataUrl: "data:image/PNG;example;base64," + img.toString("base64"),
      sizeBytes: img.length,
    };
    const result = ok(await persist([a, a]));
    check("deterministic images", result);
    const saved = result.attachments[0];
    assert.equal(
      (await readFile(path.join(dir, saved.id + ".png"))).compare(img),
      0,
    );
    check(
      "stored image mode",
      (await stat(path.join(dir, saved.id + ".png"))).mode & 0o777,
    );
    check("repeat paste", ok(await persist([a, a])));
    check("discard claimed image", await discard(c, saved.id));
    await putSigned("saved image", saved.id, {});
    check(
      "shorter retry",
      ok(
        await persist([
          { ...a, dataUrl: "data:image/png;base64,YQ==", sizeBytes: 1 },
        ]),
      ),
    );
    check(
      "invalid data",
      await persist([{ ...a, dataUrl: "data:image/jpeg;base64,YQ==" }]),
    );
    check(
      "invalid b64",
      await persist([{ ...a, dataUrl: "data:image/png;base64,X==E" }]),
    );
    check("wrong size", await persist([{ ...a, sizeBytes: 8 }]));
    check("no segment", await persist([a], "🦆"));
    check("empty attachment list", await persist([]));
    check("nonexistent", await signed(c, "unknown-attachment"));
    const big = Buffer.alloc(7 << 20, 95);
    const bigSaved = ok(
      await persist([
        {
          ...a,
          dataUrl: "data:image/png;base64," + big.toString("base64"),
          sizeBytes: big.length,
        },
      ]),
    );
    check("large ws frame", bigSaved.attachments[0]);
    assert.equal(
      (await stat(path.join(dir, bigSaved.attachments[0].id + ".png"))).size,
      big.length,
    );
  });
  if (diffs.length) throw Error(diffs.slice(0, 14).join("\n"));
  if (reference) assert.equal(reference.length, seen.length);
  return { seen, retained };
}
async function replay(binary, r) {
  const stale = path.join(
    dir,
    "pending-00000000-0000-0000-0000-000000000044-png.png",
  );
  const fresh = path.join(dir, "fresh.part");
  await writeFile(stale, "old");
  await utimes(stale, time, time);
  await writeFile(fresh, "keep");

  await withServer(binary, home, async (db, _, c) => {
    assert(!(await readdir(dir)).includes(path.basename(stale)));
    assert.equal(await readFile(fresh, "utf8"), "keep");
    assert.equal((await get(c, r.url))[3], digest(img));
    assert.equal((await post(c, r.upload, img))[0], 204);
    ok(await discard(c, r.id));
    assert.equal((await get(c, r.url))[0], 404);
    assert.equal((await post(c, r.upload, img))[0], 204);
  });
}
try {
  const a = await exercise(official);
  await replay(go, a.retained);
  await rm(home, { recursive: true });
  await mkdir(home);
  const b = await exercise(go, a.seen);
  await replay(official, b.retained);
  console.log(
    a.seen.length +
      " matching attachment observations, with bidirectional restart replay",
  );
} finally {
  await rm(home, { recursive: true, force: true });
}
