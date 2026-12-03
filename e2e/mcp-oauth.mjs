// Compare public MCP discovery, dynamic registration and authorization against a shared data directory.
import assert from "node:assert/strict";
import http from "node:http";
import { createHash, createHmac } from "node:crypto";
import { execFileSync } from "node:child_process";
import { mkdtemp, mkdir, writeFile, readFile, rm } from "node:fs/promises";
import { setTimeout as delay } from "node:timers/promises";
import { queueChecks } from "./mcp-queue.mjs";
import { seedActive } from "./queue-fixture.mjs";
import { outsideCall, outsideMerge, transportChecks } from "./mcp-transport.mjs";
import { binaryRelease, withServer } from "./server-fixture.mjs";

const [official, candidate] = process.argv.slice(2);
const home = await mkdtemp("/tmp/t3-mcp-oauth-");
const reg = "/oauth/mcp/register",
  auth = "/oauth/mcp/authorize";
let original, reissued, limitedToken, previousPending, carryToken;
async function visit(binary, prior) {
  const records = [];
  return await withServer(binary, home, async (db, get, { base, cookie }) => {
    async function sample(label, path, { method = "GET", body, headers } = {}) {
      const res = await new Promise((resolve, reject) => {
        const req = http.request(base + path, { method, headers }, resolve);
        req.on("error", reject);
        req.end(body);
      });
      const chunks = [];
      for await (const b of res) chunks.push(b);
      const raw = Buffer.concat(chunks)
        .toString()
        .replaceAll(base, "<base>")
        .replaceAll(base.replace("http:", "https:"), "<secure-base>");
      const h = Object.fromEntries(
        [
          "content-type",
          "access-control-allow-origin",
          "access-control-allow-credentials",
          "access-control-allow-methods",
          "access-control-allow-headers",
          "access-control-max-age",
          "cache-control",
          "pragma",
          "location",
          "referrer-policy",
          "x-frame-options",
          "content-security-policy",
          "x-content-type-options",
        ]
          .filter((k) => res.headers[k] != null)
          .map((k) => [
            k,
            res.headers[k]
              .replaceAll(base, "<base>")
              .replaceAll(encodeURIComponent(base), "<base>"),
          ]),
      );
      const data = h["content-type"]?.startsWith("application/json") ? JSON.parse(raw) : raw;
      if (data?.environmentHost)
        data.environmentHost = data.environmentHost.replace(new URL(base).host, "<host>");
      if (data?.redirectTo)
        data.redirectTo = data.redirectTo.replaceAll(encodeURIComponent(base), "<base>");
      records.push([label, res.statusCode, h, data]);
      return { data, h, status: res.statusCode };
    }
    if (carryToken) {
      const sid = JSON.parse(Buffer.from(carryToken.split(".")[0], "base64url")).sid;
      const response = await fetch(base + "/mcp", {
        method: "POST",
        headers: {
          authorization: "Bearer " + carryToken,
          accept: "application/json, text/event-stream",
          "content-type": "application/json",
        },
        body: JSON.stringify({
          jsonrpc: "2.0",
          id: 1,
          method: "initialize",
          params: {
            protocolVersion: "2025-06-18",
            capabilities: {},
            clientInfo: { name: "fixture", version: "1" },
          },
        }),
      });
      assert.equal(response.status, 200, "MCP accepts token from previous backend");
      assert((await response.text()).includes("T3 Code"));
      const old = await fetch(base + "/oauth/mcp/revoke", {
        method: "POST",
        body: new URLSearchParams({ token: carryToken }),
      });
      assert.equal(old.status, 200);
      const retired = await fetch(base + "/mcp", {
        headers: { authorization: "Bearer " + carryToken },
      });
      assert.equal(retired.status, 401, "revocation takes effect on the next transport request");
      assert(
        db.prepare("SELECT revoked_at FROM auth_sessions WHERE session_id=?").get(sid).revoked_at,
        "next backend can revoke earlier token",
      );
    }
    for (const p of [
      "/.well-known/oauth-protected-resource",
      "/.well-known/oauth-protected-resource/mcp",
      "/.well-known/oauth-authorization-server",
    ]) {
      await sample("local " + p, p);
      await sample("via proxy " + p, p, {
        headers: {
          host: "My.Example:443",
          "x-forwarded-proto": "https",
          "x-forwarded-host": "ignored.example",
          origin: "https://agent.example",
        },
      });
      await sample("preflight " + p, p, {
        method: "OPTIONS",
        headers: {
          origin: "https://agent.example",
          "access-control-request-method": "GET",
          "access-control-request-headers": "authorization",
        },
      });
    }
    const register = (label, body) =>
      sample(label, reg, {
        method: "POST",
        body: typeof body === "string" ? body : JSON.stringify(body),
        headers: { "content-type": "application/json" },
      });
    for (const [i, b] of [
      "",
      "{",
      "null",
      "[]",
      "{} {}",
      {},
      { client_name: null },
      { redirect_uris: 3 },
      { redirect_uris: ["https://agent.test", false] },
      { software_id: 0 },
      { token_endpoint_auth_method: {} },
      { redirect_uris: Array(11).fill("http://localhost/cb") },
    ].entries())
      await register("metadata " + i, b);
    for (const uri of [
      "https://agent.test/sign#",
      "http://example.test/cb",
      "file:///callback",
      "https://fixture@agent.test/cb",
      "http://localhost.example/cb",
      "https://agent.test/" + "x".repeat(500),
    ])
      await register("redirect " + uri.slice(0, 32), { redirect_uris: [uri] });
    const metadata = {
      client_name: "  Agent <A>  ",
      redirect_uris: ["http://localhost:1234/return?app=A", "https://agent.test:443/return?q=one"],
      grant_types: ["ignored"],
      response_types: ["ignored"],
      unknown: true,
    };
    const normal = await register("registered", metadata);
    assert.equal(normal.status, 201);
    const id = normal.data.client_id;
    assert.equal((await register("retry", metadata)).data.client_id, id);
    if (prior) assert.equal(id, prior);
    for (const [label, name] of [
      ["empty", " "],
      ["long", "x".repeat(120)],
      ["astral", "a".repeat(99) + "🐋"],
      ["escaped", "<>\u2028"],
    ]) {
      await register(label, {
        client_name: name,
        redirect_uris: ["http://[::1]/a"],
      });
    }
    const uri = "https://" + "\u4e2d".repeat(470) + ".example/cb";
    await register("large combined metadata", {
      redirect_uris: Array(10).fill(uri),
    });
    const peer = { ...metadata, software_id: "t3code-peer-link" };
    await register("peer disabled", peer);
    const args = {
      client_id: prior ?? id,
      redirect_uri: "http://localhost:5321/return?app=A",
      response_type: "code",
      code_challenge: "t".repeat(43),
      code_challenge_method: "S256",
      state: "a + % &",
    };
    const ask = (label, delta = {}, extra = "") =>
      sample(label, auth + "?" + new URLSearchParams({ ...args, ...delta }) + extra);
    for (const u of [
      "http://localhost:5555/return?app=A",
      "https://agent.test/return?q=one",
      "http://localhost:1234/other",
      "http://127.0.0.1:5321/return?app=A",
      "https://agent.test:444/return?q=one",
      "http://localhost:1234/return?app=A#",
    ])
      await ask("authorize " + u, { redirect_uri: u });
    for (const [label, delta] of [
      ["unknown", { client_id: "" }],
      ["missing method", { code_challenge_method: "" }],
      ["missing challenge", { code_challenge: "" }],
      ["bad challenge", { code_challenge: "!".repeat(43) }],
      ["response type", { response_type: "token" }],
      ["resource", { resource: "https://another.test/mcp" }],
      ["resource fragment", { resource: base + "/mcp#" }],
      ["invalid resource", { resource: "/mcp" }],
    ])
      await ask(label, delta);
    await ask("duplicate query", {}, "&response_type=token");
    await ask("empty state", { state: "", response_type: "token" });
    // Successful authorization preserves the raw query, including the current port inside the resource.
    const local = await ask("resource accepted", {
      resource: base + "/mcp///?a",
    });
    assert.equal(local.status, 302);
    const approval = (name, p, h = {}) =>
      sample(name, "/oauth/mcp/approval", {
        method: "POST",
        body: JSON.stringify(p),
        headers: { "content-type": "application/json", ...h },
      });
    await approval("anonymous approval", args);
    await approval("unknown app approval", {});
    await approval("unknown callback approval", {
      ...args,
      redirect_uri: "http://localhost/new",
    });
    await approval("redirect on scope failure", {
      ...args,
      response_type: "token",
    });
    await approval("malformed approval", { ...args, state: null });
    const current = (await (await get("/api/auth/session")).json()).sessionId;
    const initialScopes = db
      .prepare("SELECT scopes FROM auth_sessions WHERE session_id=?")
      .get(current).scopes;
    const key = await readFile(home + "/userdata/secrets/mcp-oauth-signing-key.bin");
    const csrf = (p) =>
      createHmac("sha256", key)
        .update(
          "mcp-csrf." + JSON.stringify([current, p.client_id, p.redirect_uri, p.code_challenge]),
        )
        .digest("base64url");
    for (const scopes of [
      null,
      ["access:write", "orchestration:read"],
      ["orchestration:read", "orchestration:operate"],
      ["access:write", "orchestration:read", "orchestration:operate"],
    ]) {
      if (scopes)
        db.prepare("update auth_sessions set scopes=? where session_id=?").run(
          JSON.stringify(scopes),
          current,
        );
      const { data } = await approval("signed-in approval " + JSON.stringify(scopes), args, {
        cookie,
      });
      if (data.csrfToken) {
        assert.equal(data.csrfToken, csrf(args));
        data.csrfToken = "<verified>";
      }
    }
    db.prepare("UPDATE auth_sessions SET scopes=? WHERE session_id=?").run(initialScopes, current);
    const verifier = "R".repeat(64),
      p = {
        ...args,
        code_challenge: createHash("sha256").update(verifier).digest("base64url"),
      };
    const decision = (label, d, payload = p, headers = { cookie }) =>
      sample(label, "/oauth/mcp/decision", {
        method: "POST",
        headers: { "content-type": "application/json", ...headers },
        body: JSON.stringify({ authorization: payload, decision: d }),
      });
    const form = (label, endpoint, fields) =>
      sample(label, "/oauth/mcp/" + endpoint, {
        method: "POST",
        headers: { "content-type": "application/x-www-form-urlencoded" },
        body: new URLSearchParams(fields).toString(),
      });
    async function grant(label, access = "read-only", other, params = p) {
      const res = await decision(
        label,
        other ?? { _tag: "browser-session", access, csrfToken: csrf(params) },
        params,
      );
      assert.equal(res.status, 200, label);
      const u = new URL(res.data.redirectTo);
      const code = u.searchParams.get("code");
      assert.match(code, /^[A-Za-z0-9_-]{43}$/);
      u.searchParams.set("code", "<issued>");
      res.data.redirectTo = u.href;
      return code;
    }
    const redeem = (label, code, extra = {}) =>
      form(label, "token", {
        grant_type: "authorization_code",
        code,
        client_id: p.client_id,
        redirect_uri: p.redirect_uri,
        code_verifier: verifier,
        ...extra,
      });
    async function checkSender(token, linked) {
      const id = "sender-header-" + (linked ? "peer" : "client");
      seedActive(db, id, "preparing");
      try {
        const sender = { environmentId: "site/a", threadId: "thread+1", title: "\u7b14\u8bb0 / title" };
        for (const [header, expected] of [
          ["%20site%2Fa/thread+1%20/" + encodeURIComponent(sender.title), linked ? sender : null],
          ["site/id/%ff", null],
          ["site//title", null],
          ["site/id/title/extra", null],
        ]) {
          const reply = await outsideCall(base, token, "t3_thread_send",
            { threadId: id, message: "hello", mode: "queue" }, { "t3-sender-thread": header });
          assert.equal(reply.isError, false, reply.content[0].text);
          const row = db.prepare("SELECT payload_json FROM orchestration_v2_projection_messages WHERE message_id=?")
            .get(reply.structuredContent.messageId);
          const msg = JSON.parse(row.payload_json);
          assert.equal(msg.senderThreadId, undefined);
          assert.deepEqual(msg.linkedSender ?? null, expected);
          records.push(["sender header " + id + " " + header, msg.linkedSender ?? null]);
        }
      } finally {
        for (const table of ["messages", "nodes", "run_attempts", "runs", "provider_threads", "threads"]) {
          db.prepare("DELETE FROM orchestration_v2_projection_" + table + " WHERE thread_id=?").run(id);
        }
        db.prepare("DELETE FROM orchestration_events WHERE stream_id=?").run(id);
        db.prepare("DELETE FROM orchestration_command_receipts WHERE aggregate_id=?").run(id);
      }
    }
    if (previousPending) {
      const res = await redeem("restart discards pending approval", previousPending);
      assert.equal(res.data.error, "invalid_grant");
      records.pop();
    }
    await decision("denied", { _tag: "deny" });
    await decision(
      "needs paired browser",
      { _tag: "browser-session", access: "auto", csrfToken: "" },
      { ...p },
      {},
    );
    await decision("invalid decision", {
      _tag: "browser-session",
      access: "other",
      csrfToken: "x",
    });
    await decision("unrecognized pairing code", {
      _tag: "pairing-code",
      access: "read-only",
      code: "UNKNOWN",
    });
    for (const endpoint of ["approval", "decision", "token", "revoke"]) {
      const wantsForm = ["token", "revoke"].includes(endpoint);
      for (const [type, body] of [
        ["text/plain;charset=utf-8", "{}"],
        ["application/x-www-form-urlencoded", "grant_type=a&grant_type=b"],
        ["application/json", "{"],
        [
          wantsForm ? "application/x-www-form-urlencoded" : "application/json",
          wantsForm ? "unused=bad%" : "[]",
        ],
      ]) {
        await sample("typed " + endpoint + " " + body, "/oauth/mcp/" + endpoint, {
          method: "POST",
          body,
          headers: { "content-type": type },
        });
      }
    }
    await form("unsupported grant", "token", { grant_type: "refresh_token" });
    await form("missing fields", "token", { grant_type: "authorization_code" });
    for (const level of [
      "read-only",
      "approval-required",
      "auto-accept-edits",
      "auto",
      "full-access",
    ]) {
      const code = await grant("approve " + level, level),
        res = await redeem("redeem " + level, code);
      assert.equal(res.status, 200);
      const token = res.data.access_token,
        claims = JSON.parse(Buffer.from(token.split(".")[0], "base64url"));
      assert.equal(claims.sub, "mcp-client");
      assert.equal(claims.rtc, level === "read-only" ? undefined : level);
      assert.equal(claims.exp - claims.iat, 30 * 24 * 3600000);
      const row = db
        .prepare(
          "SELECT subject,method,scopes,client_label,client_device_type FROM auth_sessions WHERE session_id=?",
        )
        .get(claims.sid);
      delete res.data.access_token;
      res.data.session = row;
      assert(Math.abs(res.data.expires_in - 2592000) < 2);
      res.data.expires_in = 2592000;
      await redeem("spent " + level, code);
      records.push(["merge " + level, await outsideMerge(base, token)]);
      if (["read-only", "approval-required", "full-access"].includes(level))
        records.push(...(await queueChecks({ db, base, token, level })));
      if (level === "full-access") {
        const source = home + "/clone-source";
        const dest = home + "/clone-destination";
        execFileSync("git", ["init", "-q", source]);
        execFileSync("git", ["-C", source, "-c", "user.name=fixture", "-c", "user.email=test@example.invalid",
          "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture"]);
        const clone = async (args, headers) => {
          const value = await outsideCall(base, token, "t3_project_clone", args, headers);
          const info = value._meta["io.modelcontextprotocol/serverInfo"];
          assert.equal(info.version, binaryRelease(binary).version);
          info.version = "<server version>";
          return value;
        };
        const input = { destinationPath: dest, remoteUrl: source };
        try {
          records.push(["clone without source", await clone({ destinationPath: dest })]);
          records.push(["clone with mode ceiling", await clone(input, { "T3-Mode-Limit": "auto/default" })]);
          const result = await clone(input);
          assert.equal(result.isError, false, result.content[0].text);
          assert.equal(execFileSync("git", ["-C", dest, "rev-parse", "HEAD"], {encoding:"utf8"}),
            execFileSync("git", ["-C", source, "rev-parse", "HEAD"], {encoding:"utf8"}));
          records.push(["clone project checkout", result]);
          records.push(["clone occupied destination", await clone(input)]);
        } finally {
          await rm(dest, { recursive: true, force: true });
        }
        await checkSender(token, false);
        const update = db.prepare("UPDATE auth_sessions SET scopes=? WHERE session_id=?");
        update.run("[]", claims.sid);
        try {
          records.push(["merge after downgrade", await outsideMerge(base, token)]);
        } finally {
          update.run(row.scopes, claims.sid);
        }
        records.push([
          "merge from outside with limit",
          await outsideMerge(base, token, {}, { "t3-mode-limit": "approval-required/plan" }),
        ]);
      }
      if (level === "read-only") {
        limitedToken = token;
        records.push(...(await transportChecks({ binary, base, cookie, token, home, db })));
        const session = await fetch(base + "/api/auth/session", {
          headers: { authorization: "Bearer " + token },
        });
        assert.equal((await session.json()).authenticated, false);
      } else {
        await form("revoke " + level, "revoke", { token });
        assert(
          db.prepare("SELECT revoked_at FROM auth_sessions WHERE session_id=?").get(claims.sid)
            .revoked_at,
        );
        records.pop();
      }
    }
    const makePair = async (spec) => {
      const res = await fetch(base + "/api/auth/pairing-token", {
        method: "POST",
        headers: { cookie, "content-type": "application/json" },
        body: JSON.stringify(spec),
      });
      assert.equal(res.status, 200);
      return (await res.json()).credential;
    };
    const pairCode = await makePair({ access: "read-only" });
    await decision("insufficient pairing scopes", {
      _tag: "pairing-code",
      access: "full-access",
      code: pairCode,
    });
    await grant("one-time pairing approval", "read-only", {
      _tag: "pairing-code",
      access: "read-only",
      code: pairCode.toLowerCase(),
    });
    await decision("pairing consumed", {
      _tag: "pairing-code",
      access: "read-only",
      code: pairCode,
    });
    await grant("plain pairing approval", "auto", {
      _tag: "pairing-code",
      access: "auto",
      code: await makePair({}),
    });
    const bad = await grant("authorize before failed proof");
    await redeem("incorrect verifier", bad, { code_verifier: "x".repeat(43) });
    await redeem("code already spent", bad);
    const pending = await grant("authorize before revoke others");
    const revoked = await fetch(base + "/api/auth/clients/revoke-others", {
      method: "POST",
      headers: { cookie },
    });
    assert.equal(revoked.status, 200);
    await redeem("revoke others invalidates codes", pending);
    const shared = await grant("approve concurrent exchange");
    const simultaneous = await Promise.all(
      Array.from({ length: 6 }, () =>
        fetch(base + "/oauth/mcp/token", {
          method: "POST",
          body: new URLSearchParams({
            grant_type: "authorization_code",
            code: shared,
            client_id: p.client_id,
            redirect_uri: p.redirect_uri,
            code_verifier: verifier,
          }),
        }).then((r) => r.json()),
      ),
    );
    assert.equal(simultaneous.filter((x) => x.access_token).length, 1);
    assert.equal(simultaneous.filter((x) => x.error === "invalid_grant").length, 5);
    carryToken = simultaneous.find((x) => x.access_token).access_token;
    records.push(["concurrent exchange has one winner", true]);
    if (process.env.T3GO_OAUTH_EXPIRY) {
      const expired = await grant("time-limited code");
      await delay(61000);
      const response = await redeem("expired code", expired);
      assert.equal(response.data.error, "invalid_grant");
    }
    previousPending = await grant("pending before restart");
    const status = await fetch(base + "/api/auth/session", {
      headers: { authorization: "Bearer " + limitedToken },
    });
    assert.equal((await status.json()).authenticated, false);
    records.push(["MCP bearer limited to MCP", true]);
    await writeFile(
      home + "/userdata/settings.json",
      JSON.stringify({ linkedEnvironmentsEnabled: true }),
    );
    try {
      for (let i = 0; i < 50; i++) {
        const result = await register("peer enabled", peer);
        if (result.status === 201) break;
        records.pop();
        assert(i < 49, "settings change was not observed");
        await delay(50);
      }
      const peerId = records.at(-1)[3].client_id;
      const peerArgs = { ...p, client_id: peerId };
      const peerDecision = await decision(
        "peer-bound pairing",
        {
          _tag: "pairing-code",
          access: "read-only",
          code: await makePair({ purpose: "peer-link", access: "read-only" }),
        },
        peerArgs,
      );
      assert.equal(peerDecision.status, 200);
      const link = new URL(peerDecision.data.redirectTo),
        code = link.searchParams.get("code");
      link.searchParams.set("code", "<issued>");
      peerDecision.data.redirectTo = link.href;
      const token = await redeem("peer grant", code, { client_id: peerId });
      const claims = JSON.parse(Buffer.from(token.data.access_token.split(".")[0], "base64url"));
      assert.equal(claims.plk, 1);
      const bearer = { authorization: "Bearer " + token.data.access_token };
      const peerProbe = () => fetch(base + "/mcp", { headers: bearer });
      const expiry = () =>
        db.prepare("SELECT expires_at FROM auth_sessions WHERE session_id=?").get(claims.sid)
          .expires_at;
      function setDeadline(t) {
        db.prepare("UPDATE auth_sessions SET expires_at=? WHERE session_id=?").run(
          new Date(t).toISOString(),
          claims.sid,
        );
      }
      const fresh = await peerProbe();
      assert.equal(fresh.status, 405);
      assert.equal(fresh.headers.get("t3-link-expires-at"), expiry());
      const checkLinks = async (label, credential) => {
        const reply = await outsideCall(base, credential, "t3_environment_links", {});
        if (reply.isError) {
          records.push([label, JSON.parse(reply.content[0].text)]);
        } else {
          assert.match(reply.structuredContent.environmentId, /^[0-9a-f-]{36}$/);
          records.push([label, { ...reply.structuredContent, environmentId: "<self>" }]);
        }
      };
      await checkLinks("links for outside client", carryToken);
      await checkLinks("links for fenced peer", token.data.access_token);
      records.push(["merge from linked client", await outsideMerge(base, token.data.access_token)]);
      records.push([
        "merge to unknown environment",
        await outsideMerge(base, token.data.access_token, { environmentId: "other" }),
      ]);
      const writeCode = await grant("peer writer", "full-access", {
        _tag: "pairing-code", access: "full-access",
        code: await makePair({ purpose: "peer-link", access: "full-access" }),
      }, peerArgs);
      const writeToken = await redeem("peer writer token", writeCode, { client_id: peerId });
      await checkLinks("links for full access peer", writeToken.data.access_token);
      await checkSender(writeToken.data.access_token, true);
      delete writeToken.data.access_token;
      assert(Math.abs(writeToken.data.expires_in - 2592000) < 2);
      writeToken.data.expires_in = 2592000;
      setDeadline(Date.now() + 5 * 86400000);
      const leases = await Promise.all(
        Array.from({ length: 6 }, () =>
          peerProbe().then((r) => r.headers.get("t3-link-expires-at")),
        ),
      );
      assert.equal(new Set(leases).size, 1);
      assert.equal(leases[0], expiry());
      assert(Math.abs(Date.parse(expiry()) - Date.now() - 30 * 86400000) < 3000);
      records.push(["concurrent peer requests renew one persisted deadline", true]);
      await writeFile(home + "/userdata/settings.json", "{}");
      for (let i = 0; ; i++) {
        const off = await peerProbe();
        if (off.status === 403) {
          records.push([
            "linked environment disabled",
            off.status,
            await off.json(),
            off.headers.get("t3-link-expires-at"),
          ]);
          break;
        }
        assert(i < 100);
        await delay(30);
      }
      setDeadline(Date.now() - 60000);
      const ended = await peerProbe();
      records.push([
        "expired peer",
        ended.status,
        await ended.json(),
        ended.headers.get("t3-link-expires-at"),
      ]);
      assert.equal(ended.status, 401);
      delete token.data.access_token;
      assert(Math.abs(token.data.expires_in - 2592000) < 2);
      token.data.expires_in = 2592000;
    } finally {
      await writeFile(home + "/userdata/settings.json", "{}");
    }
    if (!prior) original = id;
    else reissued = id;
    return records;
  });
}
try {
  await mkdir(home + "/userdata/secrets", { recursive: true });
  await writeFile(home + "/userdata/secrets/mcp-oauth-signing-key.bin", Buffer.alloc(0), {
    mode: 0o600,
  });
  const a = await visit(official);
  const b = await visit(candidate, original);
  for (let i = 0; i < a.length; i++) assert.deepEqual(b[i], a[i], a[i][0]);
  assert.equal(a.length, b.length);
  const back = await visit(official, reissued);
  for (let i = 0; i < a.length; i++)
    assert.deepEqual(back[i], a[i], a[i][0] + " after switching back");
  console.log(
    a.length +
      " MCP OAuth and transport observations matched, including switching back to the official binary.",
  );
} finally {
  await rm(home, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
}
