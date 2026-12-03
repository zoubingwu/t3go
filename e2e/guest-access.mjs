// Exercise the official connector handshake on loopback, with an isolated key and no cloud account.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, writeFile, readFile, rm } from "node:fs/promises";
import { existsSync, readdirSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createHmac } from "node:crypto";
import { withServer, connect, firstFrame, until } from "./server-fixture.mjs";
import { forkThread, runRow, item, thread, at } from "./thread-fixture.mjs";
import { set } from "./queue-fixture.mjs";

async function openStream(base, cookie, share) {
  const response = await fetch(base + "/api/guest/stream?share=" + share, {
    headers: { cookie },
    signal: AbortSignal.timeout(12000),
  });
  assert.equal(response.status, 200);
  const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
  let buffer = "";
  const next = async () => {
    while (true) {
      const boundary = buffer.indexOf("\n\n");
      if (boundary >= 0) {
        const frame = buffer.slice(0, boundary);
        buffer = buffer.slice(boundary + 2);
        if (frame.startsWith("data: ")) return JSON.parse(frame.slice(6));
        continue;
      }
      const { done, value } = await reader.read();
      if (done) return null;
      buffer += value;
    }
  };
  return { next, headers: response.headers, close: () => reader.cancel() };
}

async function checkDeliveredImage(base, dir, cookie, share, note, label) {
  const result = await fetch(
    base +
      "/api/guest/media?share=" +
      share +
      "&path=" +
      encodeURIComponent(join(dir, "shown.png")),
    { headers: { cookie } },
  );
  assert.equal(result.status, 200);
  note(label, Buffer.from(await result.arrayBuffer()).toString("hex"));
}

async function checkGuestStream(base, cookie, share, note) {
  const stream = await openStream(base, cookie, share);
  try {
    const view = await stream.next();
    assert.equal(view.type, "view");
    assert.equal(view.view.shareId, share);
    assert.equal(view.view.guestName, "\u6765\u8bbf");
    note("stream view", { ...view.view, shareId: "share", expiresAt: "expiry" });
    note(
      "stream headers",
      ["content-type", "cache-control", "x-accel-buffering"].map((k) => stream.headers.get(k)),
    );
    const { type, item } = await stream.next();
    assert.equal(type, "thread");
    assert.equal(item.kind, "snapshot");
    assert.ok(!JSON.stringify(item).includes("hidden-"));
    const rows = item.projection.visibleTurnItems;
    assert.ok(rows.some((row) => row.item.id === "parent-cut"));
    assert.ok(rows.every((row) => row.item.id !== "parent-later"));
    note("opening snapshot", [
      Object.keys(item).sort(),
      Object.keys(item.projection).sort(),
      rows,
      item.latestLocalTurnOrdinal,
    ]);
    const response = await fetch(base + "/api/guest/messages?share=" + share, {
      method: "POST",
      headers: { cookie },
      body: JSON.stringify({ shareId: share, text: "stream probe" }),
    });
    assert.equal(response.status, 204);
    let received = [];
    while (received.length < 8) {
      const frame = await stream.next();
      if (frame.type === "view") {
        assert.equal(frame.view.messages.at(-1).text, "stream probe");
        break;
      }
      received.push(frame.item.event.type);
    }
    assert.ok(received.includes("thread.guest-share-updated"));
    note("live proposal and refreshed view", received);
    return (await fetch(base + "/api/guest/session?share=" + share, { headers: { cookie } }))
      .status;
  } finally {
    await stream.close();
  }
}

async function checkProposals({ db, c, base, request, cookie, share, note, fail, dir }) {
  const route = "messages?share=" + share;
  const post = (body, headers = {}) =>
    request(base, route, { method: "POST", headers: { cookie, ...headers }, body });
  const send = (text, fields = {}) => post(JSON.stringify({ shareId: share, text, ...fields }));
  const form = (files, text = "") => {
    const body = new FormData();
    body.set("shareId", share);
    body.set("text", text);
    for (const [name, mime, data] of files)
      body.append("file", new Blob([data], { type: mime }), name);
    return body;
  };
  const output = await fetch(base + "/api/guest/command-output?item=cmd&share=" + share, {
    headers: { cookie },
  });
  assert.equal(output.status, 200);
  const data = await output.text();
  const finalFrame = JSON.parse(
    data
      .split("\n")
      .find((line) => line.startsWith("data: "))
      .slice(6),
  );
  note("command heartbeat", data.includes(": ping\n\n"));
  assert.equal(finalFrame.text, "end 1\nline\n");
  note("guest settled command output", finalFrame);
  for (const id of ["cmd", "cmd-tail", "cmd-running", "unknown", "reply"]) {
    const read = c.stream("orchestration.subscribeCommandOutput", {
      threadId: "shared",
      itemId: id,
    });
    if (id === "cmd-running") {
      await until(() => read.list.length > 0, "running command frame");
      assert.equal(read.list[0].running, true);
      read.stop();
      await until(() => read.exit(), "command interrupted");
      note("running command and interruption", [read.list, read.exit().cause[0]._tag]);
    } else {
      await until(() => read.exit(), "command stream completion");
      if (id === "cmd") assert.deepEqual(read.list, [finalFrame]);
      if (id === "cmd-tail") assert.equal(read.list[0].text, "t".repeat(65000) + "\n");
      note("owner command " + id, [
        read.list.map((f) => (id === "cmd-tail" ? { ...f, text: f.text.length } : f)),
        read.exit(),
      ]);
    }
  }
  fail(
    "guest requires a command item",
    await request(base, "command-output?item=reply&share=" + share, { headers: { cookie } }),
    403,
    "unavailable",
  );
  const get = (route) => request(base, route + "&share=" + share, { headers: { cookie } });
  for (const [route, param] of [
    ["item", "item"],
    ["history", "cursor"],
    ["render", "item"],
    ["attachment", "id"],
    ["media", "path"],
    ["command-output", "item"],
  ]) {
    fail(route + " missing parameter", await get(route + "?x="), 400, "invalid");
    fail(
      route + " requires guest",
      await request(base, route + "?" + param + "=missing"),
      403,
      "invalid",
    );
    fail(
      route + " unknown resource",
      await get(route + "?" + param + "=no-such-value"),
      403,
      "unavailable",
    );
  }
  fail("other thread item", await get("item?item=unshared-item"), 403, "unavailable");
  const inherited = await get("item?item=parent-cut");
  assert.equal(inherited.body.item.text, "cut");
  note("inherited item", inherited);
  fail("source item after fork", await get("item?item=parent-later"), 403, "unavailable");
  const earlier = await fetch(
    base +
      "/api/guest/attachment?id=parent-00000000-1111-4111-8111-000000000000-txt&share=" +
      share,
    { headers: { cookie } },
  );
  assert.equal(earlier.status, 200);
  assert.equal(await earlier.text(), "cut");
  fail(
    "source file after fork",
    await get("attachment?id=parent-00000000-1111-4111-8111-000000000001-txt"),
    403,
    "unavailable",
  );
  fail("other tool output", await get("render?item=render-1"), 403, "unavailable");
  const rendered = await fetch(base + "/api/guest/render?item=render-0&share=" + share, {
    headers: { cookie, range: "bytes=0-1" },
  });
  assert.equal(rendered.status, 200);
  assert.equal(await rendered.text(), "<b>fixture</b>");
  note(
    "HTML render",
    [
      "content-type",
      "content-security-policy",
      "x-content-type-options",
      "accept-ranges",
      "cache-control",
    ].map((k) => rendered.headers.get(k)),
  );
  const detail = await get("item?item=changed-file");
  assert.equal(detail.code, 200);
  assert.ok(!JSON.stringify(detail.body).includes("hidden-"));
  note("file detail", detail);
  const cursor = Buffer.from(
    JSON.stringify({ v: 1, st: "shared", si: "reply", p: 1, seq: 1, inclusive: true }),
  ).toString("base64url");
  const page = await get("history?cursor=" + cursor);
  assert.equal(page.code, 200);
  assert.ok(page.body.items.some((row) => row.item.id === "changed-file"));
  assert.ok(!JSON.stringify(page.body).includes("hidden-"));
  note("guest history", page);
  const media = (file) =>
    fetch(
      base + "/api/guest/media?share=" + share + "&path=" + encodeURIComponent(join(dir, file)),
      { headers: { cookie } },
    );
  for (const file of ["shown.png", "dark.gif", "light.gif", "reference.jpg"]) {
    const r = await media(file);
    assert.equal(r.status, 200, file);
    note("reply image " + file, [
      r.headers.get("content-type"),
      r.headers.get("content-security-policy"),
      Buffer.from(await r.arrayBuffer()).toString("hex"),
    ]);
  }
  for (const file of [
    "linked.png",
    "code.png",
    "comment.png",
    "bad.png",
    "standalone.svg",
    "unused.png",
  ]) {
    const r = await media(file);
    assert.equal(r.status, 403, file);
    note("hidden or unsupported image " + file, await r.json());
  }
  const rows = () => {
    const t = JSON.parse(
      db
        .prepare(
          "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='shared'",
        )
        .get().payload_json,
    );
    return t.guestShare.messages;
  };
  const dismiss = async (msg) => {
    const v = await c.call("orchestration.dispatchCommand", {
      type: "thread.guest-message.dismiss",
      commandId: "dismiss-" + msg.id,
      threadId: "shared",
      guestMessageId: msg.id,
    });
    assert.equal(v._tag, "Success");
  };
  fail(
    "submission before parsing",
    await request(base, route, { method: "POST", body: "not JSON" }),
    403,
    "invalid",
  );
  fail("empty proposal", await send("  "), 400, "empty");
  fail("another share in body", await send("hello", { shareId: "other" }), 400, "invalid");
  fail("long text", await send("X".repeat(4001)), 400, "invalid");
  fail("incomplete JSON", await post("{"), 400, "invalid");
  fail(
    "invalid multipart",
    await post("bad", { "Content-Type": "multipart/form-data; boundary=x" }),
    409,
    "rejected",
  );
  fail(
    "image content mismatch",
    await post(form([["x.png", "image/png", "not an image"]])),
    400,
    "unsupported_file",
  );
  fail("empty upload", await post(form([["x.txt", "text/plain", ""]])), 400, "unsupported_file");
  const dup = form([], "first");
  dup.append("text", "second");
  const dupe = await post(dup);
  note("duplicate text fields", dupe);
  if (dupe.code === 204) await dismiss(rows().at(-1));
  const extras = form([], "limit");
  for (let i = 0; i < 7; i++) extras.append("other" + i, "x");
  fail("multipart part limit", await post(extras), 400, "too_many_files");
  fail(
    "single upload over limit",
    await post(
      form([["large.bin", "application/octet-stream", new Uint8Array(10 * 1024 * 1024 + 1)]]),
    ),
    400,
    "too_large",
  );
  const repeated = Array.from({ length: 5 }, () => ["x.txt", "text/plain", "a"]);
  fail("five uploads", await post(form(repeated)), 400, "too_many_files");
  set(db, "threads", "thread_id", "shared", { settledOverride: "settled", settledAt: at });
  const first = await send("  \u4f60\u597d  ");
  assert.equal(first.code, 204);
  note("text proposal", first);
  const png = Buffer.from([0x89, 0x50, 0x4e, 0x47, 13, 10, 26, 10]);
  const files = [
    ["test.json", "application/json", "{}"],
    ["inline.png", "image/png", png],
  ];
  assert.equal((await post(form(files, "line 1\nline 2"))).code, 204);
  const attachmentDir = join(dir, "userdata", "attachments");
  const withFiles = rows().at(-1);
  for (const [i, f] of withFiles.attachments.entries()) {
    const res = await fetch(base + "/api/guest/attachment?share=" + share + "&id=" + f.id, {
      headers: { cookie },
    });
    assert.equal(res.status, 200);
    const bytes = Buffer.from(await res.arrayBuffer());
    assert.deepEqual(bytes, i ? png : Buffer.from("{}"));
    const headers = {};
    for (const k of [
      "cache-control",
      "content-type",
      "content-disposition",
      "x-content-type-options",
      "content-security-policy",
      "accept-ranges",
      "content-length",
    ]) {
      headers[k] = res.headers.get(k);
    }
    headers.etag = res.headers.get("etag")?.replace(/-[a-f0-9.]+"/i, '-<mtime>"');
    note("guest attachment " + i, headers);
  }
  const paths = withFiles.attachments.map((f, i) =>
    join(attachmentDir, f.id + (i ? ".png" : ".json")),
  );
  assert.deepEqual(await readFile(paths[0]), Buffer.from("{}"));
  assert.deepEqual(await readFile(paths[1]), png);
  note("proposal with files", {
    text: withFiles.text,
    status: withFiles.status,
    attachments: withFiles.attachments.map(({ id, ...f }) => f),
  });
  const snapshot = JSON.parse(
    db
      .prepare(
        "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='shared'",
      )
      .get().payload_json,
  ).guestShare;
  const almostFull = structuredClone(snapshot);
  almostFull.messages.at(-1).attachments[0].sizeBytes = 20 * 1024 * 1024 - 8;
  set(db, "threads", "thread_id", "shared", { guestShare: almostFull });
  fail("pending attachment bytes", await post(form(files)), 409, "files_busy");
  set(db, "threads", "thread_id", "shared", { guestShare: snapshot });
  const race = await Promise.all([send("third"), send("third")]);
  assert.ok(race.some((x) => x.code === 204));
  fail(
    "only three unanswered proposals",
    race.find((x) => x.code !== 204),
    409,
    "busy",
  );
  assert.equal(rows().filter((m) => m.status === "pending").length, 3);
  fail("full queue with uploads", await post(form(files)), 409, "busy");
  const count = () =>
    readdirSync(attachmentDir).filter((x) => x.startsWith("shared-") && !x.endsWith(".html"))
      .length;
  assert.equal(count(), 2);
  const shell = JSON.parse(
    db
      .prepare(
        "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='shared'",
      )
      .get().payload_json,
  );
  note("proposal reopens settled thread", [
    shell.settledOverride,
    shell.settledAt,
    !!shell.unsettledAt,
  ]);
  for (const msg of rows().filter((m) => m.status === "pending")) await dismiss(msg);
  await until(() => count() === 0, "dismissed files removed");
  fail(
    "dismissed proposal attachment",
    await get("attachment?id=" + withFiles.attachments[0].id),
    403,
    "unavailable",
  );
}

async function run(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-guest-access-")),
    results = [];
  const client = join(dir, "fixture.mjs"),
    secret = join(dir, "userdata", "secrets"),
    announced = join(dir, "announced"),
    ingress = join(dir, "hostname");
  const env = { T3CODE_CLOUDFLARED_PATH: client };
  const config = {
    providerKind: "cloudflare_tunnel",
    connectorToken: "fixture-connector",
    tunnelId: "fixture",
  };
  const fixture =
    "#!" +
    process.execPath +
    "\n" +
    `
import http from "node:http";
import {readFileSync,writeFileSync} from "node:fs";
if(process.argv[2]==="version"){console.log("cloudflared version 2026.10.4");process.exit(0)}
if(process.env.TUNNEL_TOKEN!=="fixture-connector"||process.argv.at(-1)!=="run")process.exit(2);
const httpd=http.createServer((req,res)=>{
res.setHeader("Content-Type","application/json");
res.end(JSON.stringify(req.url==="/ready"?{readyConnections:1}:{config:{ingress:[{hostname:readFileSync(${JSON.stringify(ingress)},"utf8"),service:"http://127.0.0.1"}]}}));
});
httpd.listen(0,"127.0.0.1",()=>{
console.log("INF Starting metrics server on 127.0.0.1:"+httpd.address().port+"/metrics");
writeFileSync(${JSON.stringify(announced)},"ready");
});
`;
  const note = (label, v) =>
    results.push([label, JSON.parse(JSON.stringify(v).replaceAll(dir, "<fixture>"))]);
  const host = "fixture.example",
    create = "guestShare.create";
  let port, link, cookie, share;
  const request = async (base, route, options = {}) => {
    const res = await fetch(base + "/api/guest/" + route, options),
      text = await res.text();
    assert.equal(res.headers.get("cache-control"), "no-store", route);
    return {
      code: res.status,
      body: text ? JSON.parse(text) : null,
      cookie: res.headers.get("set-cookie"),
    };
  };
  const redeem = (base, credential, name) =>
    request(base, "redeem", { method: "POST", body: JSON.stringify({ credential, name }) });
  const session = (base, share, cookie) =>
    request(base, "session?share=" + share, { headers: cookie ? { cookie } : {} });
  const fail = (label, r, status, reason) => {
    assert.equal(r.code, status, label);
    assert.equal(r.body.reason, reason, label);
    note(label, r);
  };
  try {
    await writeFile(client, fixture, { mode: 0o755 });
    await writeFile(ingress, host);
    await withServer(
      binary,
      dir,
      async (db, get, auth) => {
        port = +new URL(auth.base).port;
        const c = await connect(auth);
        try {
          const disabled = await c.call(create, { threadId: "x" });
          assert.equal(disabled.cause[0].error.reason, "disabled");
          note("disabled", disabled);
          note("missing threadId", await c.call(create, {}));
          const settings = await c.call("server.updateSettings", {
            patch: { guestSharingEnabled: true },
          });
          assert.equal(settings._tag, "Success");
          const missing = await c.call(create, { threadId: "x" });
          assert.equal(missing.cause[0].error.reason, "connect_unavailable");
          note("no connector", missing);
          const scopes = db.prepare("SELECT scopes FROM auth_sessions").get().scopes;
          for (const scope of ["orchestration:read", "access:write"]) {
            db.prepare("UPDATE auth_sessions SET scopes=?").run(JSON.stringify([scope]));
            note("only " + scope, await firstFrame(auth, create, { threadId: "x" }));
          }
          db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
          for (const name of ["bad\nname", "bad\u2066name", "😀".repeat(21), false])
            fail(
              "bad guest " + String(name),
              await redeem(auth.base, "unused", name),
              400,
              "invalid",
            );
          fail("invalid token", await redeem(auth.base, "unused", "ok"), 403, "invalid");
          fail("oversize JSON", await redeem(auth.base, "x".repeat(65536), "ok"), 400, "invalid");
          fail("no cookie", await session(auth.base, "missing"), 403, "invalid");
          thread(db, "parent");
          runRow(db, "parent", "cut", 1, "completed", at, at);
          runRow(db, "parent", "later", 2, "completed", at, at);
          const mediaDir = join(dir, "userdata", "attachments");
          await mkdir(mediaDir, { recursive: true });
          for (const [i, run] of ["cut", "later"].entries()) {
            const id = "parent-00000000-1111-4111-8111-00000000000" + i + "-txt";
            const attachment = {
              id,
              name: run + ".txt",
              mimeType: "text/plain",
              sizeBytes: run.length,
              type: "file",
            };
            await writeFile(join(mediaDir, id + ".txt"), run);
            item(
              db,
              "parent",
              "parent-" + run,
              i + 1,
              "user_message",
              {
                messageId: "m-" + run,
                text: run,
                attachments: [attachment],
                createdBy: "user",
                creationSource: "web",
                inputIntent: "turn_start",
              },
              run,
            );
          }
          forkThread(db, "parent", "shared", false, "cut");
          const htmlID = "shared-00000000-1111-4111-8111-000000000000-html";
          await writeFile(join(mediaDir, htmlID + ".html"), "<b>fixture</b>");
          for (const [i, name] of ["html_render", "other_tool"].entries())
            item(db, "shared", "render-" + i, 3 + i, "dynamic_tool", {
              toolName: name,
              input: {},
              output: { htmlRender: { attachmentId: htmlID, title: "fixture", height: 180 } },
            });

          thread(db, "archived");
          item(db, "shared", "changed-file", 1, "file_change", {
            fileName: "local.txt",
            diffStr: "hidden-diff",
            oldStr: "hidden-old",
            newStr: "hidden-new",
          });
          const png = Buffer.from("89504e470d0a1a0a", "hex");
          for (const file of [
            "shown.png",
            "linked.png",
            "code.png",
            "comment.png",
            "unused.png",
            "standalone.svg",
          ])
            await writeFile(join(dir, file), png);
          for (const file of ["dark.gif", "light.gif"]) await writeFile(join(dir, file), "GIF89a");
          await writeFile(join(dir, "reference.jpg"), Buffer.from([255, 216, 255]));
          await writeFile(join(dir, "bad.png"), "plain text");
          const reply = [
            "![shown](file://" + join(dir, "shown.png") + ")",
            '<picture><source media="(prefers-color-scheme: dark)" srcset="' +
              join(dir, "dark.gif") +
              '"><img src="' +
              join(dir, "light.gif") +
              '"></picture>',
            "![ref][r]",
            "[r]: " + join(dir, "reference.jpg"),
            "[link](" + join(dir, "linked.png") + ")",
            "\`![code](" + join(dir, "code.png") + ")\`",
            "<!-- ![hidden](" + join(dir, "comment.png") + ") -->",
            "![bad](" + join(dir, "bad.png") + ") ![svg](" + join(dir, "standalone.svg") + ")",
          ].join("\n\n");
          item(db, "shared", "reply", 2, "assistant_message", {
            messageId: "answer",
            text: reply,
            streaming: false,
          });
          item(db, "shared", "cmd", 61, "command_execution", {
            input: "build",
            output: "job 1\rend\r\nlinx\be\n",
          });
          item(db, "shared", "cmd-tail", 62, "command_execution", {
            input: "build",
            output: "x".repeat(70000) + "\n" + "t".repeat(65000) + "\n",
          });
          item(db, "shared", "cmd-running", 63, "command_execution", {
            input: "build",
            status: "running",
            completedAt: null,
            output: "busy",
          });
          item(db, "archived", "unshared-item", 1, "assistant_message", {
            messageId: "private",
            text: "unshared",
            streaming: false,
          });

          set(db, "threads", "thread_id", "archived", { archivedAt: at });
        } finally {
          c.close();
        }
      },
      env,
    );
    await mkdir(secret, { recursive: true });
    const put = (name, value) => writeFile(join(secret, name + ".bin"), JSON.stringify(value));
    const marker = (p) =>
      put("cloud-endpoint-confirmed-origin", {
        config,
        origin: { localHttpHost: "127.0.0.1", localHttpPort: p },
      });
    await put("cloud-endpoint-runtime-config", config);
    await marker(port === 65535 ? port - 1 : port + 1);
    await withServer(
      binary,
      dir,
      async (db, get, auth) => {
        note("different confirmed port", await firstFrame(auth, create, { threadId: "shared" }));
        assert.equal(existsSync(announced), false);
      },
      env,
      port,
    );
    await marker(port);
    await withServer(
      binary,
      dir,
      async (db, get, auth) => {
        await until(() => existsSync(announced), "connector started");
        const c = await connect(auth);
        try {
          for (const id of ["missing", "archived"]) {
            const res = await c.call(create, { threadId: id });
            assert.equal(res.cause[0].error.reason, "thread_unavailable");
            note("unshareable " + id, res);
          }
          const created = await c.call(create, { threadId: "shared" });
          assert.equal(created._tag, "Success", JSON.stringify(created));
          const { url, share: state } = created.value;
          const u = new URL(url);
          assert.equal(u.origin, "https://" + host);
          assert.equal(u.pathname, "/guest");
          share = state.id;
          link = u.hash.slice(1);
          assert.match(share, /^[\w-]{22}$/);
          assert.ok(
            Math.abs(Date.parse(state.expiresAt) - Date.parse(state.createdAt) - 86400000) < 3000,
          );
          const key = await readFile(join(secret, "guest-share-signing-key.bin"));
          assert.equal(
            link,
            share +
              "." +
              createHmac("sha256", key)
                .update("guest-invite:" + share)
                .digest()
                .subarray(0, 16)
                .toString("base64url"),
          );
          note("share state", { ...state, id: "id", createdAt: "now", expiresAt: "tomorrow" });
          const joined = await Promise.all([
            redeem(auth.base, link, "  \u6765\u8bbf  "),
            redeem(auth.base, link, "  \u6765\u8bbf  "),
          ]);
          const win = joined.find((r) => r.code === 204);
          assert.ok(win, JSON.stringify(joined));
          const lost = joined.find((r) => r.code === 409);
          fail("invite redeemed once", lost, 409, "used");
          const fields = win.cookie.split(/;\s*/);
          cookie = fields.shift();
          assert.ok(cookie.startsWith("t3_guest_" + share + "="));
          const [claims, sig] = cookie.slice(cookie.indexOf("=") + 1).split(".");
          assert.deepEqual(JSON.parse(Buffer.from(claims, "base64url")), {
            kind: "session",
            threadId: "shared",
            shareId: share,
          });
          assert.equal(sig, createHmac("sha256", key).update(claims).digest("base64url"));
          note("cookie flags", fields.map((x) => x.toLowerCase()).sort());
          assert.equal((await session(auth.base, share, cookie)).code, 204);
          fail("another share cookie", await session(auth.base, "other", cookie), 403, "invalid");
          await writeFile(ingress, "another.example");
          fail("hostname changed", await session(auth.base, share, cookie), 403, "inactive");
          await writeFile(ingress, host);
          await c.call("server.updateSettings", { patch: { guestSharingEnabled: false } });
          fail("disabled after join", await session(auth.base, share, cookie), 403, "inactive");
          await c.call("server.updateSettings", { patch: { guestSharingEnabled: true } });
          fail(
            "stream requires guest",
            await request(auth.base, "stream?share=" + share),
            403,
            "invalid",
          );
          fail(
            "before guest sees reply",
            await request(
              auth.base,
              "media?share=" + share + "&path=" + encodeURIComponent(join(dir, "shown.png")),
              { headers: { cookie } },
            ),
            403,
            "unavailable",
          );
          assert.equal(await checkGuestStream(auth.base, cookie, share, note), 204);
          await checkDeliveredImage(
            auth.base,
            dir,
            cookie,
            share,
            note,
            "image after closing stream",
          );
          const liveShare = JSON.parse(
            db
              .prepare(
                "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='shared'",
              )
              .get().payload_json,
          ).guestShare;
          await c.call("orchestration.dispatchCommand", {
            type: "thread.guest-message.dismiss",
            commandId: "dismiss-stream-probe",
            threadId: "shared",
            guestMessageId: liveShare.messages.at(-1).id,
          });
          await checkProposals({ db, c, base: auth.base, request, cookie, share, note, fail, dir });
        } finally {
          c.close();
        }
      },
      env,
      port,
    );
    await rm(announced, { force: true });
    await withServer(
      binary,
      dir,
      async (db, get, auth) => {
        await until(() => existsSync(announced), "connector restarted");
        // The child announces its listener before the parent has consumed its metrics address.
        let r = await session(auth.base, share, cookie);
        for (let n = 0; r.body?.reason === "inactive" && n < 40; n++) {
          await new Promise((resolve) => setTimeout(resolve, 50));
          r = await session(auth.base, share, cookie);
        }
        assert.equal(r.code, 204);
        note("session after restart", r);
        fail(
          "after server restart before delivery",
          await request(
            auth.base,
            "media?share=" + share + "&path=" + encodeURIComponent(join(dir, "shown.png")),
            { headers: { cookie } },
          ),
          403,
          "unavailable",
        );
        const cursor = Buffer.from(
          JSON.stringify({ v: 1, st: "shared", si: "cmd", p: 5, seq: 1, inclusive: true }),
        ).toString("base64url");
        const page = await request(auth.base, "history?share=" + share + "&cursor=" + cursor, {
          headers: { cookie },
        });
        assert.ok(page.body.items.some((x) => x.item.id === "reply"));
        await checkDeliveredImage(
          auth.base,
          dir,
          cookie,
          share,
          note,
          "history delivery allows image",
        );
        const c = await connect(auth);
        try {
          const stream = await openStream(auth.base, cookie, share);
          await stream.next();
          await stream.next();
          const opened = await c.call(create, { threadId: "shared" });
          assert.deepEqual(await stream.next(), { type: "ended" });
          note("replacing share ends stream", await stream.next());
          assert.equal(opened._tag, "Success");
          fail("replaced session", await session(auth.base, share, cookie), 403, "inactive");
          fail("replaced invite", await redeem(auth.base, link, "visitor"), 403, "invalid");
          const next = opened.value;
          const response = await redeem(auth.base, new URL(next.url).hash.slice(1), "visitor");
          assert.equal(response.code, 204);
          const current = next.share.id,
            token = response.cookie.split(";")[0];
          const after = {
            ...next.share,
            guestName: "visitor",
            messages: [{ id: "proposal", text: "pending", status: "pending", submittedAt: at }],
          };
          set(db, "threads", "thread_id", "shared", { guestShare: after });
          note("replacement with pending message", await c.call(create, { threadId: "shared" }));
          set(db, "threads", "thread_id", "shared", {
            guestShare: { ...after, expiresAt: "2000-01-01T00:00:00.000Z" },
          });
          fail("expired", await session(auth.base, current, token), 403, "inactive");
          await c.call("orchestration.dispatchCommand", {
            type: "thread.guest-share.close",
            threadId: "shared",
            commandId: "close",
          });
          fail("closed session", await session(auth.base, current, token), 403, "inactive");
        } finally {
          c.close();
        }
      },
      env,
      port,
    );
    return results;
  } finally {
    await rm(dir, { recursive: true, force: true, maxRetries: 5 });
  }
}
const [ref, go] = process.argv.slice(2);
const expected = await run(ref),
  actual = await run(go);
assert.deepEqual(actual, expected);
console.log(actual.length + " guest link, session and connector observations matched.");
