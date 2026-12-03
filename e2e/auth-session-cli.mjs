import { supportedHelp } from "./cli-help-fixture.mjs";
// Compare the two CLIs against each other's databases, HTTP handlers and live sockets.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { once } from "node:events";
import { mkdir, mkdtemp, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { promisify } from "node:util";
import { until, withServer } from "./server-fixture.mjs";

const exec = promisify(execFile);
const bins = process.argv.slice(2).map((p) => path.resolve(p));
assert.equal(bins.length, 2);
const root = await mkdtemp(path.join(os.tmpdir(), "t3-session-"));
async function cli(bin, home, ...args) {
  try {
    const r = await exec(bin, ["auth", "session", ...args], {
      cwd: home,
      timeout: 30000,
      env: {
        ...process.env,
        HOME: home,
        T3CODE_HOME: home,
        T3CODE_TELEMETRY_ENABLED: "false",
        DO_NOT_TRACK: "1",
        NO_COLOR: "1",
      },
    });
    assert.equal(r.stderr, "");
    return { status: 0, out: r.stdout };
  } catch (e) {
    if (typeof e.code !== "number") throw e;
    return { status: e.code, out: e.stdout + e.stderr };
  }
}
async function ok(bin, home, ...args) {
  const r = await cli(bin, home, ...args);
  assert.equal(r.status, 0, args[0] + " failed");
  assert.ok(r.out.endsWith("\n\n"));
  return r.out;
}
const claims = (token) =>
  JSON.parse(Buffer.from(token.split(".")[0], "base64url"));
const issue = async (bin, home, ...args) =>
  JSON.parse(await ok(bin, home, "issue", "--json", ...args));
async function compareLists(home) {
  for (const options of [[], ["--json"]]) {
    const a = await ok(bins[0], home, "list", ...options);
    assert.equal(await ok(bins[1], home, "list", ...options), a);
  }
}
function deviceFixture(db) {
  db.exec(`
    INSERT INTO auth_connect_devices(proof_key_thumbprint,approved_at) VALUES ('test-key','2025-01-01T00:00:00.000Z');
    INSERT INTO auth_sessions(session_id,subject,scopes,method,issued_at,expires_at,revoked_at,proof_key_thumbprint)
    VALUES ('old-device','device','["orchestration:read"]','dpop-access-token','2025-01-01','2025-02-01','2025-02-01','test-key'),
           ('new-device','device','["orchestration:read"]','dpop-access-token','2025-01-01','2099-02-01',NULL,'test-key');
    INSERT INTO auth_pairing_links(id,credential,method,scopes,subject,created_at,expires_at,consumed_at,proof_key_thumbprint)
    VALUES ('bound','bound','one-time-token','["access:read"]','fixture','2025-01-01','2025-01-02',NULL,'test-key'),
           ('spent','spent','one-time-token','["access:read"]','fixture','2025-01-01','2025-01-02','2025-01-01','test-key'),
           ('other','other','one-time-token','["access:read"]','fixture','2025-01-01','2099-01-02',NULL,'unrelated-key');
  `);
}
async function revokeDevice(bin, home, db) {
  deviceFixture(db);
  assert.equal(
    await ok(bin, home, "revoke", "old-device"),
    "Revoked session old-device.\n\n",
  );
  assert.equal(
    db
      .prepare(
        "SELECT count(*) n FROM auth_connect_devices WHERE proof_key_thumbprint='test-key'",
      )
      .get().n,
    0,
  );
  assert.equal(
    db
      .prepare(
        "SELECT count(*) n FROM auth_sessions WHERE proof_key_thumbprint='test-key' AND revoked_at IS NULL",
      )
      .get().n,
    0,
  );
  assert.deepEqual(
    db
      .prepare(
        "SELECT id FROM auth_pairing_links WHERE id IN ('bound','other','spent') AND revoked_at IS NOT NULL",
      )
      .all()
      .map((r) => r.id),
    ["bound"],
  );
  assert.equal(
    await ok(bin, home, "revoke", "old-device"),
    "No active session found for old-device.\n\n",
  );
}
async function offline(bin, home) {
  await mkdir(home);
  assert.deepEqual(JSON.parse(await ok(bin, home, "list", "--json")), []);
  assert.equal(await ok(bin, home, "list"), "No active sessions.\n\n");
  const db = new DatabaseSync(path.join(home, "userdata/statev2.sqlite"));
  try {
    const dflt = await issue(bin, home);
    const c = claims(dflt.token);
    assert.equal(c.exp - c.iat, 30 * 86400000);
    assert.equal(c.sub, "cli-issued-session");
    assert.deepEqual(c.scopes, dflt.scopes);
    const args = [
      "--subject",
      "",
      "--label",
      " <&> ",
      "--scope",
      "access:read",
      "--scope",
      "access:read",
    ];
    const v = await issue(bin, home, ...args);
    assert.equal(claims(v.token).sub, "");
    assert.deepEqual(v.client, { label: " <&> ", deviceType: "bot" });
    assert.deepEqual(v.scopes, ["access:read"]);
    const tokenOnly = (
      await ok(
        bin,
        home,
        "issue",
        "--json",
        "--token-only",
        "--subject",
        "x<&>",
      )
    ).trim();
    assert.equal(claims(tokenOnly).sub, "x<&>");
    const out = await ok(
      bin,
      home,
      "issue",
      "--subject",
      "test",
      "--label",
      "box",
      "--scope",
      "access:write",
    );
    assert.match(out, /\nSubject: test\nClient: box \| bot\nExpires at: /);
    for (const [ttl, ms] of [
      ["300000d", 25920000000000],
      ["-1 seconds", -1000],
      ["0.5 nanos", 0],
    ]) {
      const issued = await issue(bin, home, "--ttl=" + ttl);
      const data = claims(issued.token);
      assert.equal(data.exp - data.iat, ms);
      assert.equal(Date.parse(issued.expiresAt), data.exp);
      if (ms <= 0) {
        assert.equal(
          await ok(bin, home, "revoke", data.sid),
          "Revoked session " + data.sid + ".\n\n",
        );
      }
    }
    const r = await cli(bin, home, "issue", "--ttl", "Infinity", "--json");
    assert.equal(r.status, 1);
    assert.match(r.out, /RangeError: Invalid time value/);
    db.prepare(
      "UPDATE auth_sessions SET client_user_agent='fixture',client_os='OS',client_browser='Browser',client_ip_address='127.0.0.1',last_connected_at='2025-01-01T03:14:00+03:00',scopes='[\"review:write\"]' WHERE session_id=?",
    ).run(v.sessionId);
    await compareLists(home);
    const listed = JSON.parse(await ok(bin, home, "list", "--json"));
    assert.ok(listed[0].scopes.includes("access:write"));
    assert.ok(listed.every((r) => !("token" in r) && !r.connected));
    assert.equal(
      listed.find((r) => r.sessionId === v.sessionId).lastConnectedAt,
      "2025-01-01T00:14:00.000Z",
    );
    await revokeDevice(bin, home, db);
    db.prepare("UPDATE auth_sessions SET method='bad' WHERE session_id=?").run(
      v.sessionId,
    );
    for (const b of bins) {
      const r = await cli(b, home, "list", "--json");
      assert.equal(r.status, 1);
      assert.match(
        r.out,
        /ServerAuthSessionsListError: Failed to list sessions/,
      );
    }
  } finally {
    db.close();
  }
}
async function live(server, home) {
  await mkdir(home);
  await withServer(server, home, async (db, _http, { base }) => {
    for (const [i, issuer] of bins.entries()) {
      const v = await issue(
        issuer,
        home,
        "--scope",
        "orchestration:read",
        "--subject",
        "read",
      );
      const headers = { authorization: "Bearer " + v.token };
      const state = () =>
        fetch(base + "/api/auth/session", { headers }).then((r) => r.json());
      assert.equal((await state()).sessionId, v.sessionId);
      const forbidden = await fetch(base + "/api/auth/clients/revoke", {
        method: "POST",
        headers: { ...headers, "content-type": "application/json" },
        body: JSON.stringify({ sessionId: v.sessionId }),
      });
      assert.equal(forbidden.status, 403);
      const ticket = () =>
        fetch(base + "/api/auth/websocket-ticket/rpc", {
          method: "POST",
          headers,
        });
      async function openSocket() {
        const r = await ticket();
        assert.equal(r.status, 200);
        const ws = new WebSocket(
          base.replace("http:", "ws:") +
            "/ws?orchestrationProtocol=2&wsTicket=" +
            (await r.json()).ticket,
        );
        await once(ws, "open", { signal: AbortSignal.timeout(10000) });
        return ws;
      }
      const ws = await openSocket();
      let second;
      try {
        await until(
          () =>
            db
              .prepare(
                "SELECT last_connected_at AS ts FROM auth_sessions WHERE session_id=?",
              )
              .get(v.sessionId).ts,
          "socket registration",
        );
        const list = JSON.parse(await ok(issuer, home, "list", "--json")).find(
          (r) => r.sessionId === v.sessionId,
        );
        assert.equal(list.connected, false);
        assert.ok(list.lastConnectedAt);
        second = await openSocket();
        const pong = once(second, "message", {
          signal: AbortSignal.timeout(10000),
        });
        second.send(JSON.stringify({ _tag: "Ping" }));
        const [frame] = await pong;
        assert.equal(JSON.parse(frame.data)._tag, "Pong");
        assert.equal(
          db
            .prepare(
              "SELECT last_connected_at ts FROM auth_sessions WHERE session_id=?",
            )
            .get(v.sessionId).ts,
          list.lastConnectedAt,
        );
        const closed = [ws, second].map((socket) =>
          once(socket, "close", { signal: AbortSignal.timeout(15000) }),
        );
        await Promise.all([
          ...closed,
          (async () => {
            const outs = await Promise.all([
              ok(bins[1 - i], home, "revoke", v.sessionId),
              ok(issuer, home, "revoke", v.sessionId),
            ]);
            assert.deepEqual(outs.sort(), [
              "No active session found for " + v.sessionId + ".\n\n",
              "Revoked session " + v.sessionId + ".\n\n",
            ]);
          })(),
        ]);
        assert.equal((await state()).authenticated, false);
        assert.equal((await ticket()).status, 401);
      } finally {
        second?.close();
        ws.close();
      }
    }
    await revokeDevice(bins[1 - bins.indexOf(server)], home, db);
  });
}
try {
  for (const args of [
    ["--help"],
    ["issue", "--help"],
    ["list", "-h"],
    ["revoke", "--help"],
    ["revoke"],
    ["revoke", "  "],
    ["issue", "--scope", "bad"],
    ["issue", "--ttl", "bad"],
    ["issue", "--token-only=bad"],
    ["list", "--json=bad"],
  ]) {
    const [a, b] = await Promise.all(
      bins.map((bin) => cli(bin, root, ...args)),
    );
    assert.deepEqual(
      { ...b, out: b.out.replaceAll("t3go auth", "t3 auth") },
      { ...a, out: supportedHelp(a.out) },
      String(args),
    );
  }
  for (const [i, b] of bins.entries()) {
    await offline(b, path.join(root, "off" + i));
    await live(b, path.join(root, "live" + i));
  }
  console.log(
    "Matched session issue, list, revoke, device trust and active sockets across both CLI and server implementations.",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
