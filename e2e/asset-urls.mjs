// Compare the public RPC and unsigned HTTP client reading signed asset URLs.
import assert from "node:assert/strict";
import { createHmac, randomBytes } from "node:crypto";
import {
  mkdtemp,
  mkdir,
  readFile,
  stat,
  realpath,
  rm,
  symlink,
  utimes,
  truncate,
  writeFile,
} from "node:fs/promises";
import path from "node:path";
import os from "node:os";
import { withServer, firstFrame } from "./server-fixture.mjs";
import { thread, item } from "./thread-fixture.mjs";
const [official, go] = process.argv.slice(2);
const home = await realpath(
  await mkdtemp(path.join(os.tmpdir(), "t3-favicon-")),
);
const key = path.join(home, "userdata/secrets/asset-access-signing-key.bin");
const knownKey = randomBytes(32),
  mtime = new Date("2025-01-01T00:00:00.000Z");
const ok = (r) => {
  assert.equal(r._tag, "Success", JSON.stringify(r));
  return r.value;
};
const clean = async () => {
  await rm(home, { recursive: true, force: true });
  await mkdir(home);
};
const write = async (p, data) => {
  await mkdir(path.dirname(p), { recursive: true });
  await writeFile(p, data);
  await utimes(p, mtime, mtime);
};
const icon = (c, cwd, extra = {}) =>
  firstFrame(c, "assets.createUrl", {
    resource: { _tag: "project-favicon", cwd, ...extra },
  });
const get = async (c, url, options = {}) => {
  const r = await fetch(c.base + url, {
    ...options,
    headers: { "accept-encoding": "identity", ...options.headers },
  });
  const fields = [
    "content-type",
    "cache-control",
    "x-content-type-options",
    "content-security-policy",
    "content-range",
    "accept-ranges",
    "etag",
    "last-modified",
    "access-control-allow-origin",
  ];
  return [
    r.status,
    Object.fromEntries(fields.map((k) => [k, r.headers.get(k)])),
    Buffer.from(await r.arrayBuffer()).toString("base64"),
  ];
};
async function exercise(binary, reference) {
  let saved;
  const seen = [];
  const check = (label, v) => {
    if (reference) assert.deepEqual([label, v], reference[seen.length], label);
    seen.push([label, v]);
  };
  const setup = async (c, id, files, options = {}) => {
    const cwd = path.join(home, id);
    await mkdir(cwd);
    for (const [name, bytes] of Object.entries(files))
      await write(path.join(cwd, name), bytes);
    ok(
      await firstFrame(c, "projects.mutate", {
        type: "project.create",
        projectId: id,
        commandId: "new-" + id,
        workspaceRoot: cwd,
        title: id,
      }),
    );
    if (options.faviconPath)
      ok(
        await firstFrame(c, "projects.mutate", {
          type: "project.update",
          projectId: id,
          commandId: "icon-" + id,
          ...options,
        }),
      );
    return cwd;
  };
  async function observe(c, cwd, label, resource) {
    const r = resource
      ? await firstFrame(c, "assets.createUrl", { resource })
      : await icon(c, cwd);
    if (r._tag === "Failure") {
      check(label, r);
      return null;
    }
    const v = r.value,
      parts = v.relativeUrl.split("/");
    assert.equal(parts[1], "api");
    assert.equal(parts[2], "assets");
    if (!resource) assert.equal(v.expiresAt % 1800000, 0);
    else assert(Math.abs(v.expiresAt - Date.now() - 3600000) < 10000);
    const [encoded, signature] = parts[3].split(".");
    assert.equal(
      signature,
      createHmac("sha256", knownKey).update(encoded).digest("base64url"),
    );
    assert(v.expiresAt > Date.now());
    const claims = JSON.parse(
      Buffer.from(parts[3].split(".")[0], "base64url").toString(),
    );
    check(label + " claims", { ...claims, expiresAt: "bucket" });
    check(label + " fields", {
      ...v,
      expiresAt: "bucket",
      relativeUrl: parts.at(-1),
    });
    check(label + " response", await get(c, v.relativeUrl));
    return v.relativeUrl;
  }
  await withServer(binary, home, async (db, request, c) => {
    await write(key, knownKey);
    check("unregistered", await icon(c, path.join(home, "absent")));
    const named = ok(
      await firstFrame(c, "projects.createNew", { name: "Icon Project" }),
    );
    const cwd = named.workspaceRoot,
      iconPath = path.join(cwd, "assets/icon.svg");
    await utimes(iconPath, mtime, mtime);
    saved = await observe(c, cwd, "named project");
    const list = await (await request("/api/projects")).json();
    check(
      "listed project icon",
      list.projects.find((p) => p.workspaceRoot === cwd).faviconPath,
    );
    const expired = saved.split("/");
    const old = JSON.parse(Buffer.from(expired[3].split(".")[0], "base64url"));
    old.expiresAt = Date.now() - 1000;
    const encoded = Buffer.from(JSON.stringify(old)).toString("base64url");
    expired[3] =
      encoded +
      "." +
      createHmac("sha256", knownKey).update(encoded).digest("base64url");
    check("expired", await get(c, expired.join("/")));
    const granted = db
      .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
      .get().scopes;
    db.prepare("UPDATE auth_sessions SET scopes=?").run(
      '["orchestration:read"]',
    );
    check(
      "orchestration read",
      ok(await icon(c, cwd, { path: "favicon.png" })).relativeUrl === saved,
    );
    db.prepare("UPDATE auth_sessions SET scopes=?").run('["filesystem:read"]');
    check("denied", await icon(c, cwd));
    check("payload before permissions", await icon(c, "  "));
    db.prepare("UPDATE auth_sessions SET scopes=?").run(granted);
    for (const [label, opts] of Object.entries({
      head: { method: "HEAD" },
      range: { headers: { range: "bytes=2-10" } },
      tail: { headers: { range: "bytes=-8" } },
      open: { headers: { range: "bytes=20-" } },
      invalid: { headers: { range: "bytes=10-3" } },
      multiple: { headers: { range: "bytes=0-1,4-5" } },
      large: { headers: { range: "bytes=999999999999999999999-" } },
      reversedLarge: {
        headers: { range: "bytes=999999999999999999999-888888888888888888888" },
      },
      ifrange: { headers: { range: "bytes=5-6", "if-range": "unknown" } },
      origin: { headers: { origin: "https://unrelated.invalid" } },
    }))
      check(label, await get(c, saved, opts));
    check("invalid token", await get(c, "/api/assets/invalid/icon"));
    check(
      "renamed suffix",
      await get(c, saved.slice(0, saved.lastIndexOf("/") + 1) + "label.svg"),
    );
    check(
      "mint repeat",
      (await Promise.all(Array.from({ length: 6 }, () => icon(c, cwd)))).every(
        (r) => ok(r).relativeUrl === saved,
      ),
    );
    const ext = path.join(home, "external icon & ä.png");
    await write(ext, "external");
    const extRoot = await setup(
      c,
      "external",
      { "favicon.svg": "fallback" },
      { faviconPath: ext },
    );
    await observe(c, extRoot, "external override");
    const conf = await setup(c, "configured", {
      "t3.json": JSON.stringify({ iconPath: "custom/icon.webp" }),
      "custom/icon.webp": "cfg",
      "favicon.svg": "fallback",
    });
    await observe(c, conf, "project file");
    for (const [id, files] of Object.entries({
      priority: {
        "favicon.ico": "first",
        "src/favicon.svg": "second",
        "assets/icon.svg": "third",
      },
      html: {
        "index.html":
          '<link rel="preload"><LINK rel="shortcut icon" href="/my%20file.png?x=1#y">',
        "public/my file.png": "html",
        "web/favicon.png": "flutter",
      },
      tsx: {
        "src/routes/__root.tsx":
          "const link = { rel: 'ICON', href: '/pic.avif?x' };",
        "pic.avif": "tsx",
      },
      fallback: { "web/favicon.png": "flutter" },
      empty: {},
      "bad-type": {
        "index.html": '<link href="note.txt" rel="icon">',
        "note.txt": "text",
      },
    })) {
      const p = await setup(c, id, files);
      await observe(c, p, id);
      if (id === "empty") {
        await write(path.join(p, "favicon.png"), "after");
        await observe(c, p, "negative cache");
      }
    }
    const p = await setup(c, "replaced", {
      "favicon.svg": "before",
      "favicon.png": "next",
    });
    const initial = await observe(c, p, "first choice");
    await rm(path.join(p, "favicon.svg"));
    check("old URL file removed", await get(c, initial));
    await observe(c, p, "file removed");
    await write(path.join(p, "favicon.png"), "changed");
    await observe(c, p, "content revision");
    const ln = await setup(c, "linked", { "in/icon.png": "blue" });
    await symlink("in/icon.png", path.join(ln, "favicon.png"));
    ok(
      await firstFrame(c, "projects.mutate", {
        type: "project.update",
        projectId: "linked",
        commandId: "read-link",
        faviconPath: "favicon.png",
      }),
    );
    await observe(c, ln, "linked icon");
    const png = (w, h) => {
      const b = Buffer.alloc(24);
      b.set([0x89, 0x50, 0x4e, 0x47, 13, 10, 26, 10]);
      b.write("IHDR", 12);
      b.writeUInt32BE(w, 16);
      b.writeUInt32BE(h, 20);
      return b;
    };
    const chunk = (tag, data) => {
      const h = Buffer.alloc(8);
      h.write(tag);
      h.writeUInt32BE(8 + data.length, 4);
      return Buffer.concat([h, data]);
    };
    const icns = chunk(
      "icns",
      Buffer.concat([256, 32, 128].map((w) => chunk("ic08", png(w, w)))),
    );
    for (const [name, data] of [
      ["apple", icns],
      ["broken-apple", Buffer.from("invalid")],
    ]) {
      const root = await setup(c, name, { "AppIcon.icns": data });
      const url = await observe(c, root, name);
      if (name === "apple") {
        assert.equal((await get(c, url))[2], png(128, 128).toString("base64"));
        check(
          "ICNS range",
          await get(c, url, { headers: { range: "bytes=4-6" } }),
        );
      }
    }
    thread(db, "images");
    const block = (mimeType, data) => ({
      type: "image",
      mimeType,
      data: data.toString("base64"),
    });
    const b = Buffer.alloc(30);
    b.write("RIFF");
    b.write("WEBPVP8X", 8);
    b.writeUIntLE(311, 24, 3);
    b.writeUIntLE(76, 27, 3);
    const outputs = [
      { type: "text", text: "caption" },
      block("image/svg+xml", Buffer.from("<svg/>")),
      { type: "image", mimeType: "image/gif" },
      block("IMAGE/PNG", png(300, 75)),
      {
        type: "image",
        source: {
          type: "base64",
          media_type: "image/gif",
          data: "R0lGODlhIAAQAA==",
        },
      },
      block("image/webp", b),
      block("image/jpeg", Buffer.from("ffd8ffc00011080028002003010100", "hex")),
      block("image/png", Buffer.from("no dimensions")),
      block("image/png", Buffer.alloc(0)),
      block("image/gif", Buffer.from("eighth")),
      block("image/gif", Buffer.from("ninth")),
    ];
    item(db, "images", "paint", 1, "dynamic_tool", {
      toolName: "render",
      input: {},
      output: { content: outputs },
    });
    const resource = (index, itemId = "paint", threadId = "images") => ({
      _tag: "tool-output-image",
      threadId,
      itemId,
      index,
    });
    for (const i of [0, 1, 2, 3, 4, 5, 6, 7, 8]) {
      const url = await observe(c, null, "tool image " + i, resource(i));
      if (i === 1) {
        assert.equal((await get(c, url))[2], png(300, 75).toString("base64"));
        check("tool image HEAD", await get(c, url, { method: "HEAD" }));
        check(
          "tool image range",
          await get(c, url, { headers: { range: "bytes=1-3" } }),
        );
      }
    }
    for (const [label, r] of [
      ["missing record", resource(1, "missing")],
      ["different thread", resource(1, "paint", "elsewhere")],
      ["negative index", resource(-1)],
      ["fractional index", resource(0.25)],
      ["unsafe integer", resource(2 ** 53)],
    ]) {
      await observe(c, null, label, r);
    }
    item(db, "images", "single", 2, "dynamic_tool", {
      toolName: "render",
      input: null,
      output: block("image/png", png(100, 200)),
    });
    const single = await observe(
      c,
      null,
      "single image",
      resource(0, "single"),
    );
    assert(single);
    db.prepare(
      "UPDATE orchestration_v2_projection_turn_items SET payload_json=json_remove(payload_json,'$.toolName') WHERE turn_item_id='single'",
    ).run();
    await observe(c, null, "invalid stored image", resource(0, "single"));
    check("unreadable stored image", await get(c, single));
    db.prepare(
      "DELETE FROM orchestration_v2_projection_turn_items WHERE turn_item_id='single'",
    ).run();
    check("deleted tool output", await get(c, single));
    const theme = { _tag: "environment-theme-background", themeId: "custom-1" };
    for (const id of [
      "system",
      "light",
      "dark",
      "Upper",
      "test_name",
      "a".repeat(49),
    ]) {
      await observe(c, null, "invalid theme " + id, { ...theme, themeId: id });
    }
    const themeUrl = await observe(c, null, "theme before background", theme);
    const themeDir = path.join(home, "userdata/themes");
    const themeFile = (ext) => path.join(themeDir, theme.themeId + ext);
    await write(themeFile(".jpg"), "jpeg");
    await write(themeFile(".png"), "png");
    await write(themeFile(".webp"), "webp");
    check("theme priority", await get(c, themeUrl));
    assert.equal(
      (await get(c, themeUrl))[2],
      Buffer.from("webp").toString("base64"),
    );
    check(
      "theme range",
      await get(c, themeUrl, { headers: { range: "bytes=1-2" } }),
    );
    check("theme HEAD", await get(c, themeUrl, { method: "HEAD" }));
    await rm(themeFile(".webp"));
    await symlink("custom-1.jpg", themeFile(".webp"));
    check("theme skip link", await get(c, themeUrl));
    await rm(themeFile(".webp"));
    await write(themeFile(".webp"), "");
    await truncate(themeFile(".webp"), 16 * 1024 * 1024 + 1);
    check("theme skip oversized", await get(c, themeUrl));
    const dead = await setup(c, "removed", {});
    await rm(dead, { recursive: true });
    check("missing root", await icon(c, dead));
  });
  if (reference) assert.equal(reference.length, seen.length);
  return { seen, saved };
}
try {
  const a = await exercise(official);
  await withServer(go, home, async (db, _, c) =>
    assert.equal((await get(c, a.saved))[0], 200),
  );
  await clean();
  const b = await exercise(go, a.seen);
  await withServer(official, home, async (db, _, c) =>
    assert.equal((await get(c, b.saved))[0], 200),
  );
  for (const binary of [official, go]) {
    for (const empty of [false, true]) {
      await clean();
      let issued;
      await withServer(binary, home, async (db, _, c) => {
        if (empty) await write(key, Buffer.alloc(0));
        const project = ok(
          await firstFrame(c, "projects.createNew", { name: "Fresh key" }),
        );
        const urls = await Promise.all(
          Array.from({ length: 6 }, () => icon(c, project.workspaceRoot)),
        );
        issued = ok(urls[0]).relativeUrl;
        assert(urls.every((r) => ok(r).relativeUrl === issued));
        assert.equal((await readFile(key)).length, 32);
        assert.equal((await stat(key)).mode & 0o077, 0);
      });
      await withServer(
        binary === official ? go : official,
        home,
        async (db, _, c) => assert.equal((await get(c, issued))[0], 200),
      );
    }
  }
  console.log(
    a.seen.length +
      " matching signed asset observations and bidirectional URL replay with existing, fresh and recovered keys",
  );
} finally {
  await rm(home, { recursive: true, force: true });
}
