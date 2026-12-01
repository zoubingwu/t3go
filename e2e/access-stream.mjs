// Compare observable access-management events from two released server processes.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { connect, until, withServer } from "./server-fixture.mjs";

const bins = process.argv.slice(2).map((p) => path.resolve(p));
assert.equal(bins.length, 2);
const root = await mkdtemp(path.join(os.tmpdir(), "t3-access-stream-"));
async function exercise(bin, home) {
  await mkdir(home);
  const report = [];
  await withServer(bin, home, async (db, _http, auth) => {
    const { base, cookie } = auth;
    const ids = new Map();
    const owner = db
      .prepare(
        "SELECT session_id id FROM auth_sessions WHERE revoked_at IS NULL",
      )
      .get().id;
    ids.set(owner, "owner");
    const sockets = [];
    async function open(cookieValue = cookie) {
      const client = await connect({ base, cookie: cookieValue });
      sockets.push(client);
      return client;
    }
    async function post(route, data, cred = cookie, extra = {}) {
      return fetch(base + "/api/auth/" + route, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          ...(cred ? { cookie: cred } : {}),
          ...extra,
        },
        body: JSON.stringify(data),
      });
    }
    function canonical(obj) {
      if (Array.isArray(obj)) return obj.map(canonical);
      if (typeof obj !== "object" || obj === null) return ids.get(obj) ?? obj;
      const out = {};
      for (const [k, v] of Object.entries(obj)) {
        if (k.endsWith("At") && v !== null) {
          assert.match(v, /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$/);
          out[k] = "timestamp";
        } else out[k] = canonical(v);
      }
      return out;
    }
    async function pair(name, scopes, opts = {}) {
      const r = await post("pairing-token", {
        label: name,
        ...(scopes ? { scopes } : {}),
        ...opts,
      });
      assert.equal(r.status, 200);
      const p = await r.json();
      ids.set(p.id, name + "-link");
      return p;
    }
    async function browser(p, old = null) {
      const r = await post(
        "browser-session",
        { credential: p.credential },
        old,
        {
          "user-agent": "Mozilla/5.0 (iPad) Version/18 Safari/605.1",
          "x-forwarded-for": "192.0.2.33, ::ffff:203.0.113.19",
        },
      );
      assert.equal(r.status, 200);
      return r.headers.getSetCookie()[0].split(";")[0];
    }
    function observer(client, auto = true) {
      const sub = client.stream("subscribeAuthAccess", {}, auto);
      let offset = 0;
      return {
        ...sub,
        async take(type) {
          const at = offset++;
          const event = await until(
            () =>
              sub.list[at] ??
              (sub.exit() && assert.fail(JSON.stringify(sub.exit()))),
            type + " at " + at,
          );
          assert.equal(event.type, type, "event at " + at);
          assert.equal(event.version, 1);
          assert.equal(event.revision, at + 1);
          return event.payload;
        },
      };
    }
    try {
      const primary = await open(),
        admin = observer(primary);
      report.push(canonical(await admin.take("snapshot")));
      const p = await pair("tablet", ["access:read", "orchestration:read"]);
      report.push(canonical(await admin.take("pairingLinkUpserted")));
      const secondCookie = await browser(p);
      for (const [route, input, credential, status] of [
        ["pairing-token", { scopes: ["review:write"] }, cookie, 400],
        ["pairing-token", { scopes: ["bogus"] }, secondCookie, 400],
        ["pairing-token", { purpose: "peer-link" }, cookie, 400],
        ["pairing-token", { label: null }, cookie, 400],
        ["pairing-token", { label: " \t " }, cookie, 400],
        ["pairing-token", { scopes: [] }, cookie, 400],
        [
          "pairing-token",
          { scopes: ["access:read", "access:read"] },
          cookie,
          400,
        ],
        ["pairing-token", { scopes: [] }, secondCookie, 403],
        ["pairing-token", {}, secondCookie, 403],
        ["pairing-links/revoke", { id: "  " }, secondCookie, 400],
        ["clients/revoke", { SessionID: "bad-case" }, cookie, 400],
        ["clients/revoke", { sessionId: "missing" }, secondCookie, 403],
        ["clients/revoke", {}, null, 401],
      ]) {
        const result = await post(route, input, credential);
        assert.equal(result.status, status, JSON.stringify([route, input]));
        const body = await result.text();
        if (body) {
          const err = JSON.parse(body);
          assert.ok(err.traceId);
          delete err.traceId;
          report.push(err);
        } else report.push("empty response");
      }
      const firstSession = db
        .prepare(
          "SELECT session_id id FROM auth_sessions WHERE client_label='tablet'",
        )
        .get().id;
      ids.set(firstSession, "tablet-session");
      report.push(
        canonical(await admin.take("pairingLinkRemoved")),
        canonical(await admin.take("clientUpserted")),
      );
      const second = await open(secondCookie);
      const connected = await admin.take("clientUpserted");
      assert.equal(connected.connected, true);
      assert.equal(connected.current, false);
      report.push(canonical(connected));
      const read = observer(second);
      report.push(canonical(await read.take("snapshot")));
      const another = await open(secondCookie);
      assert.equal((await admin.take("clientUpserted")).current, false);
      assert.equal((await read.take("clientUpserted")).current, true);
      another.close();
      assert.equal((await admin.take("clientUpserted")).connected, true);
      assert.equal((await read.take("clientUpserted")).connected, true);
      second.close();
      assert.equal((await admin.take("clientUpserted")).connected, false);

      const replacement = await pair("new", ["orchestration:read"]);
      await admin.take("pairingLinkUpserted");
      const newCookie = await browser(replacement, secondCookie);
      const newID = db
        .prepare(
          "SELECT session_id id FROM auth_sessions WHERE client_label='new'",
        )
        .get().id;
      ids.set(newID, "new-session");
      report.push(
        canonical(await admin.take("pairingLinkRemoved")),
        canonical(await admin.take("clientRemoved")),
        canonical(await admin.take("clientUpserted")),
      );
      const restricted = await open(newCookie);
      await admin.take("clientUpserted");
      const denied = observer(restricted);
      const failed = await until(() => denied.exit(), "missing scope");
      assert.equal(failed.cause[0].error.requiredPermission, "access:read");
      report.push(failed);
      restricted.close();
      await admin.take("clientUpserted");
      const retired = await post("clients/revoke", { sessionId: newID });
      assert.deepEqual(await retired.json(), { revoked: true });
      report.push(canonical(await admin.take("clientRemoved")));
      assert.deepEqual(
        await (await post("clients/revoke", { sessionId: newID })).json(),
        { revoked: false },
      );
      await pair("private", undefined, { access: "read-only" });

      db.exec(`INSERT INTO auth_sessions(session_id,subject,scopes,method,issued_at,expires_at,proof_key_thumbprint,client_label)
        VALUES ('device-session',' device ','["access:read"]','dpop-access-token','2025-01-01','2099-01-01','ABCDEFGH-fixture',' laptop ')`);
      db.exec(`INSERT INTO auth_pairing_links(id,credential,method,subject,scopes,created_at,expires_at,requires_connect_approval,proof_key_thumbprint)
        VALUES ('waiting','unused','one-time-token','cloud-connect','["access:read"]','2025-01-01','2099-01-01',1,'ABCDEFGH-fixture')`);
      assert.deepEqual(
        await (
          await post("connect-devices/approve", { pairingLinkId: "waiting" })
        ).json(),
        { approved: true },
      );
      report.push(
        canonical(await admin.take("pairingLinkRemoved")),
        canonical(await admin.take("snapshot")),
      );
      assert.deepEqual(
        await (
          await post("connect-devices/revoke", {
            proofKeyThumbprint: "ABCDEFGH-fixture",
          })
        ).json(),
        { revoked: true },
      );
      report.push(
        canonical(await admin.take("pairingLinkRemoved")),
        canonical(await admin.take("snapshot")),
      );

      const bearerLink = await pair("headless", [
        "access:read",
        "filesystem:read",
      ]);
      report.push(canonical(await admin.take("clientRemoved")));
      await admin.take("pairingLinkUpserted");
      const oauth = async (scope) =>
        fetch(base + "/oauth/token", {
          method: "POST",
          headers: { "user-agent": "curl/8.0 (Linux)" },
          body: new URLSearchParams({
            grant_type: "urn:ietf:params:oauth:grant-type:token-exchange",
            subject_token: bearerLink.credential,
            subject_token_type:
              "urn:t3:params:oauth:token-type:environment-bootstrap",
            requested_token_type:
              "urn:ietf:params:oauth:token-type:access_token",
            scope,
            client_device_type: "tablet",
            client_label: "different",
            client_os: "embedded",
          }),
        });
      for (const [scope, reason] of [
        ["access:read  filesystem:read", "invalid_scope"],
        ["review:write", "invalid_scope"],
        ["access:write", "scope_not_granted"],
      ]) {
        const r = await oauth(scope);
        assert.equal(r.status, 400);
        assert.equal((await r.json()).reason, reason);
      }
      const grant = await oauth(
        "filesystem:read access:write filesystem:read access:read unknown",
      );
      assert.equal(grant.status, 200);
      const token = await grant.json();
      assert.equal(token.scope, "filesystem:read access:read");
      const { sessionId: bearerId } = await (
        await fetch(base + "/api/auth/session", {
          headers: { authorization: "Bearer " + token.access_token },
        })
      ).json();
      ids.set(bearerId, "headless-session");
      report.push(
        canonical(await admin.take("pairingLinkRemoved")),
        canonical(await admin.take("clientUpserted")),
      );
      assert.deepEqual(
        await (await post("clients/revoke", { sessionId: bearerId })).json(),
        { revoked: true },
      );
      await admin.take("clientRemoved");

      const slow = observer(primary, false);
      await slow.take("snapshot");
      for (let i = 0; i < 12; i++) {
        await pair("queued" + i, ["access:read"]);
        await delay(2);
      }
      await until(
        () => admin.list.some((e) => e.payload?.label === "queued11"),
        "delivery to independent reader",
      );
      await delay(120);
      assert.equal(slow.chunks(), 1);
      for (let i = 0; i < 12; i++) {
        slow.ack();
        const link = await slow.take("pairingLinkUpserted");
        assert.equal(link.label, "queued" + i);
        await admin.take("pairingLinkUpserted");
      }
      slow.stop();
      await until(() => slow.exit(), "interrupt");
      admin.stop();
      await until(() => admin.exit(), "interrupt");
      primary.close();
      const reconnect = await open();
      const resumed = observer(reconnect);
      const snap = await resumed.take("snapshot");
      assert.equal(snap.pairingLinks.length, 12);
      report.push(canonical(snap));
      const link = snap.pairingLinks[0];
      assert.deepEqual(
        await (await post("pairing-links/revoke", { id: link.id })).json(),
        { revoked: true },
      );
      report.push(canonical(await resumed.take("pairingLinkRemoved")));
      const before = await pair("marker", ["access:read"]);
      await resumed.take("pairingLinkUpserted");
      assert.deepEqual(
        await (await post("pairing-links/revoke", { id: link.id })).json(),
        { revoked: false },
      );
      assert.deepEqual(
        await (await post("pairing-links/revoke", { id: before.id })).json(),
        { revoked: true },
      );
      assert.equal((await resumed.take("pairingLinkRemoved")).id, before.id);
      db.exec(`INSERT INTO auth_sessions(session_id,subject,scopes,method,issued_at,expires_at)
        VALUES ('old-client','old','[]','bearer-access-token','2020-01-01','2021-01-01'),
               ('live-client','live','["access:read"]','dpop-access-token','2022-01-01','2099-01-01');
        INSERT INTO auth_connect_devices(proof_key_thumbprint,approved_at)
        VALUES ('bulk-key','2022-01-01')`);
      const unspent = db
        .prepare(
          "SELECT count(*) n FROM auth_pairing_links WHERE consumed_at IS NULL AND revoked_at IS NULL",
        )
        .get().n;
      assert.deepEqual(await (await post("clients/revoke-others", {})).json(), {
        revokedCount: 2,
      });
      for (let i = 0; i < unspent; i++)
        report.push(canonical(await resumed.take("pairingLinkRemoved")));
      report.push(canonical(await resumed.take("snapshot")));
      report.push(
        canonical(await resumed.take("clientRemoved")),
        canonical(await resumed.take("clientRemoved")),
      );
      assert.deepEqual(await (await post("clients/revoke-others", {})).json(), {
        revokedCount: 0,
      });
      db.exec(`INSERT INTO auth_sessions(session_id,subject,scopes,method,issued_at,expires_at)
        VALUES ('blank','   ','[]','bearer-access-token','2025-01-01','2099-01-01')`);
      const invalid = observer(reconnect);
      const defect = await until(() => invalid.exit(), "blank session subject");
      assert.equal(defect.cause[0]._tag, "Die");
      report.push(defect);
      db.exec("DELETE FROM auth_sessions WHERE session_id='blank'");
      db.exec(
        "UPDATE auth_sessions SET method='invalid' WHERE session_id=(SELECT session_id FROM auth_sessions WHERE revoked_at IS NULL LIMIT 1)",
      );
      const broken = observer(reconnect);
      const failure = await until(
        () => broken.exit(),
        "corrupt session snapshot",
      );
      assert.equal(failure.cause[0].error._tag, "AuthAccessStreamError");
      report.push(failure);
      db.prepare(
        "UPDATE auth_sessions SET method='browser-session-cookie' WHERE session_id=?",
      ).run(owner);
    } finally {
      for (const c of sockets) c.close();
    }
  });
  await withServer(bin, home, async (db, _http, auth) => {
    const c = await connect(auth);
    try {
      const sub = c.stream("subscribeAuthAccess", {});
      const e = await until(() => sub.list[0], "restart snapshot");
      assert.equal(e.type, "snapshot");
      assert.equal(e.revision, 1);
      const { clientSessions, pairingLinks, connectDevices } = e.payload;
      assert.deepEqual(pairingLinks, []);
      assert.deepEqual(connectDevices, []);
      assert.ok(clientSessions.every((s) => s.connected === s.current));
      report.push(
        clientSessions.map((s) => [s.subject, s.current, s.connected]),
      );
    } finally {
      c.close();
    }
  });
  return report;
}
try {
  const [a, b] = await Promise.allSettled(
    bins.map((b, i) => exercise(b, path.join(root, String(i)))),
  );
  if (a.status === "rejected")
    throw new Error("release comparison failed", { cause: a.reason });
  if (b.status === "rejected")
    throw new Error("Go comparison failed", { cause: b.reason });
  assert.deepEqual(b.value, a.value);
  console.log(
    "Matched auth access snapshots, ordered deltas, per-subscriber identity, socket transitions, filtered grants, device refreshes, flow control, cancellation and typed errors.",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
