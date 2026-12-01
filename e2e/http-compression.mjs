// Compare actual wire headers and decoded bytes for both released HTTP body forms.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, rm, writeFile, utimes } from "node:fs/promises";
import http from "node:http";
import { brotliDecompressSync, gunzipSync, inflateSync } from "node:zlib";
import { tmpdir } from "node:os";
import path from "node:path";
import { firstFrame, withServer } from "./server-fixture.mjs";

const [upstream, go] = process.argv.slice(2);
const root = await mkdtemp(path.join(tmpdir(), "t3go-httpbody-"));
const decoders = {
  br: brotliDecompressSync,
  gzip: gunzipSync,
  deflate: inflateSync,
};
function request(url, method, headers) {
  return new Promise((resolve, reject) => {
    const req = http.request(url, { method, headers }, resolve);
    req.on("error", reject);
    req.end();
  });
}
async function exercise(binary, home) {
  await mkdir(home, { recursive: true });
  return withServer(binary, home, async (db, _, session) => {
    const records = [];
    const read = async (route, enc, method = "GET", extra = {}) => {
      const res = await request(session.base + route, method, {
        cookie: session.cookie,
        "x-t3-orchestration-protocol": "2",
        ...(enc == null ? {} : { "accept-encoding": enc }),
        ...extra,
      });
      const h = res.headers,
        chunks = [];
      for await (const chunk of res) chunks.push(chunk);
      const wire = Buffer.concat(chunks),
        coding = h["content-encoding"];
      if (method === "HEAD") assert.equal(wire.length, 0);
      else if (h["content-length"] != null)
        assert.equal(wire.length, Number(h["content-length"]));
      const bytes = coding && method !== "HEAD" ? decoders[coding](wire) : wire;
      return { h, status: res.statusCode, bytes };
    };
    function record(label, { h, status }) {
      const etag = h.etag;
      records.push([
        label,
        status,
        h["content-encoding"] ?? null,
        h.vary ?? null,
        h["content-length"] != null,
        h["transfer-encoding"] ?? null,
        h["content-range"] ?? null,
        etag ? (etag.startsWith("W/") ? "weak" : "strong") : null,
        h["cache-control"] ?? null,
        h["content-type"] ?? null,
      ]);
    }
    const index = await read("/", "identity");
    for (const value of [
      null,
      "",
      "identity",
      "gzip",
      "deflate",
      "br",
      "*",
      "zstd",
      "deflate,gzip,br",
      "gzip;q=1,br;q=0.001",
      "br;q=0,*;q=1",
      "br;q=0,gzip;q=0,*",
      "*;q=0,gzip",
      "gzip;q=0, gzip;q=1",
      "gzip, gzip;q=0",
      "GZip  ; Q=1.000",
      "gzip;q=.5, br",
      "br;q=0.0001",
      "gzip;level=5",
      "br;q=2",
      "gzip;q=0,deflate;q=0",
      " , gzip, ",
    ]) {
      const got = await read("/", value);
      assert.deepEqual(got.bytes, index.bytes);
      record("negotiate " + value, got);
    }
    for (const route of [
      "/",
      "/pair",
      "/manifest.webmanifest",
      "/favicon-16x16.png",
      "/third-party-licenses.json",
    ]) {
      const reference = await read(route, "identity");
      for (const coding of ["br", "gzip", "deflate"]) {
        const get = await read(route, coding),
          head = await read(route, coding, "HEAD");
        assert.deepEqual(get.bytes, reference.bytes);
        assert.equal(head.h["content-encoding"], get.h["content-encoding"]);
        record(route + " GET " + coding, get);
        record(route + " HEAD " + coding, head);
      }
      if (reference.h.etag)
        for (const condition of [
          { "if-none-match": reference.h.etag },
          { "if-none-match": reference.h.etag.replace(/^W\//, "w/") },
          { "if-modified-since": reference.h["last-modified"] },
        ]) {
          record(
            "cache " + route + " " + Object.keys(condition),
            await read(route, "br", "GET", condition),
          );
        }
    }
    const manifest = JSON.parse(
      (await read("/.vite/manifest.json", "gzip")).bytes,
    );
    const entries = Object.values(manifest).flatMap((entry) => [
      entry.file,
      ...(entry.assets ?? []),
      ...(entry.css ?? []),
    ]);
    for (const ext of ["js", "css", "wasm", "woff2"]) {
      const asset = entries.find((p) => p?.endsWith("." + ext));
      assert(asset, ext + " exists in the pinned web bundle");
      const route = "/" + asset,
        plain = await read(route, "identity"),
        encoded = await read(route, "br");
      assert.deepEqual(encoded.bytes, plain.bytes);
      record("bundled " + ext, encoded);
      record(
        "conditional bundled " + ext,
        await read(route, "gzip", "HEAD", { "if-none-match": plain.h.etag }),
      );
      for (const [label, condition] of [
        [
          "empty",
          {
            "if-none-match": "",
            "if-modified-since": plain.h["last-modified"],
          },
        ],
        [
          "different",
          {
            "if-none-match": '"other"',
            "if-modified-since": plain.h["last-modified"],
          },
        ],
        ["list", { "if-none-match": '"other", ' + plain.h.etag }],
      ])
        record(
          "conditional priority " + ext + " " + label,
          await read(route, "gzip", "HEAD", condition),
        );
    }
    record("favicon MIME", await read("/favicon.ico", "br"));
    // Vary the title to create project snapshots at the exact negotiated byte boundary.
    const workspace = path.join(root, "repo");
    await mkdir(workspace, { recursive: true });
    await writeFile(path.join(workspace, "favicon.svg"), "<svg/>");
    db.prepare(
      "INSERT INTO projection_projects(project_id,title,workspace_root,favicon_path,created_at,updated_at,scripts_json) VALUES('wire','a',?,'favicon.svg','2025-01-01T00:00:00.000Z','2025-01-01T00:00:00.000Z','[]')",
    ).run(workspace);
    const emptyLength =
      (await read("/api/projects", "identity")).bytes.length - 1;
    for (const size of [1023, 1024, 1025, 16384]) {
      db.prepare(
        "UPDATE projection_projects SET title=? WHERE project_id='wire'",
      ).run("a".repeat(size - emptyLength));
      const json = await read("/api/projects", "identity");
      assert.equal(json.bytes.length, size);
      const normal = JSON.parse(json.bytes);
      for (const coding of ["br", "gzip", "deflate"]) {
        const get = await read("/api/projects", coding),
          head = await read("/api/projects", coding, "HEAD");
        assert.equal(get.bytes.length, size);
        assert.deepEqual(JSON.parse(get.bytes).projects, normal.projects);
        assert.equal(
          get.h["content-encoding"],
          size < 1024 ? undefined : coding,
        );
        for (const [method, r] of [
          ["GET", get],
          ["HEAD", head],
        ])
          record("json " + size + " " + coding + " " + method, r);
      }
    }
    const file = path.join(workspace, "favicon.svg");
    const getURL = async () => {
      const granted = await firstFrame(session, "assets.createUrl", {
        resource: { _tag: "project-favicon", cwd: workspace },
      });
      assert.equal(granted._tag, "Success");
      return granted.value.relativeUrl;
    };
    for (const size of [1023, 1024, 1025, 131072]) {
      const svg = Buffer.from("<svg>" + "a".repeat(size - 11) + "</svg>");
      await writeFile(file, svg);
      await utimes(file, 1740000000, 1740000000);
      const url = await getURL();
      for (const method of ["GET", "HEAD"]) {
        for (const range of [
          null,
          "bytes=1-10",
          "bytes=-300",
          "bytes=99999999-",
          "bytes=1-0",
        ]) {
          const got = await read(
            url,
            "gzip",
            method,
            range == null ? {} : { range },
          );
          if (method === "GET" && got.status === 200)
            assert.deepEqual(got.bytes, svg);
          if (method === "GET" && got.status === 206)
            assert.deepEqual(
              got.bytes,
              range === "bytes=-300" ? svg.subarray(-300) : svg.subarray(1, 11),
            );
          record("signed SVG " + size + " " + method + " " + range, got);
        }
      }
      const full = await read(url, "br", "GET", {
        range: "bytes=2-8",
        "if-range": '"unmatched"',
      });
      assert.deepEqual(full.bytes, svg);
      record("if-range " + size, full);
    }
    for (const method of ["GET", "HEAD"]) {
      record(
        "missing signed file " + method,
        await read("/api/assets/missing/file", "gzip", method),
      );
      record(
        "unauthorized " + method,
        await read("/mcp", "br", method, { cookie: "" }),
      );
      record(
        "no response body " + method,
        await read("/mcp", "br", method, { origin: "https://example.test" }),
      );
    }
    const parallel = await Promise.all(
      ["br", "gzip", "deflate", "identity"].map((enc) =>
        read("/third-party-licenses.json", enc),
      ),
    );
    for (const v of parallel) assert.deepEqual(v.bytes, parallel[0].bytes);
    // Abandon a compressed transfer, then reuse the service and authorize an upgraded socket.
    const aborted = await request(
      session.base + "/third-party-licenses.json",
      "GET",
      { "accept-encoding": "gzip" },
    );
    await new Promise((done, reject) => {
      aborted.once("error", reject);
      aborted.once("data", () => {
        aborted.destroy();
        done();
      });
    });
    const retried = await read("/third-party-licenses.json", "gzip");
    assert.deepEqual(retried.bytes, parallel[0].bytes);
    assert.match(await getURL(), /^\/api\/assets\//);
    records.push(["concurrent compression, cancel, retry and upgrade", true]);
    return records;
  });
}
try {
  const expected = await exercise(upstream, path.join(root, "official"));
  const got = await exercise(go, path.join(root, "go"));
  assert.equal(got.length, expected.length);
  for (let i = 0; i < got.length; i++)
    assert.deepEqual(got[i], expected[i], expected[i][0]);
  console.log(
    got.length +
      " matching HTTP compression observations, with decoded payloads verified.",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
