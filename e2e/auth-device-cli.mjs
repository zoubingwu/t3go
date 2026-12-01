// Exercise the administrative CLI and HTTP routes using isolated device and session records.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { mkdtemp, mkdir, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { promisify } from "node:util";
import { firstFrame, withServer } from "./server-fixture.mjs";

const exec = promisify(execFile);
const bins = process.argv.slice(2).map((p) => path.resolve(p));
assert.equal(bins.length, 2);
const root = await mkdtemp(path.join(os.tmpdir(), "t3-device-"));
async function run(bin, home, group, ...args) {
  return exec(bin, ["auth", group, ...args], {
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
}
async function cli(bin, home, ...args) {
  const r = await run(bin, home, "connect-device", ...args);
  assert.equal(r.stderr, "");
  return r.stdout;
}
async function listings(home) {
  let json;
  for (const args of [[], ["--json"]]) {
    const a = await cli(bins[0], home, "list", ...args);
    assert.equal(await cli(bins[1], home, "list", ...args), a);
    assert.ok(a.endsWith("\n\n"));
    if (args.length) json = JSON.parse(a);
  }
  return json;
}
function seed(db) {
  const insert =
    db.prepare(`INSERT INTO auth_pairing_links(id,credential,method,subject,scopes,created_at,expires_at,requires_connect_approval,requested_client_json,proof_key_thumbprint)
    VALUES (?,?,'one-time-token',?,'["access:read"]','2025-03-01T00:00:00.000Z',?,1,?,?)`);
  const client = JSON.stringify({
    label: "  Laptop  ",
    browser: "Chrome",
    deviceType: "desktop",
    unexpected: "discard",
  });
  for (const [id, key, subject, expires, metadata] of [
    ["aa", "ABCDEFGH-first", "cloud-connect", "2099-01-01", client],
    ["ab", "ABCDEFGH-second", "cloud-connect", "2099-01-01", null],
    ["zz", "ZYXWVUTS-solo", "cloud-connect", "2099-01-01", null],
    ["expired", "01234567-exp", "cloud-connect", "2025-03-01", null],
    ["private", "PPPPPPPP-mcp", "mcp-approval:auto", "2099-01-01", null],
  ])
    insert.run(id, "unused-" + id, subject, expires, metadata, key);
}
async function flow(bin, home, db) {
  seed(db);
  const { waiting, trusted } = await listings(home);
  assert.equal(trusted.length, 0);
  assert.equal(waiting.length, 3);
  const duplicate = waiting[1].verificationCode;
  assert.equal(duplicate, waiting[2].verificationCode);
  assert.deepEqual(waiting[2].client, {
    label: "Laptop",
    deviceType: "desktop",
    browser: "Chrome",
  });
  assert.match(
    await cli(bin, home, "approve", duplicate),
    /^No device waiting/,
  );
  assert.equal(
    db.prepare("SELECT count(*) n FROM auth_connect_devices").get().n,
    0,
  );
  db.exec("UPDATE auth_pairing_links SET consumed_at=created_at WHERE id='ab'");
  const typed = duplicate.toLowerCase().replace("-", " / ");
  assert.equal(
    await cli(bin, home, "approve", typed),
    "Approved " + typed + ". The device connects on its next try.\n\n",
  );
  assert.match(await cli(bin, home, "approve", typed), /^No device waiting/);
  let state = await listings(home);
  assert.equal(state.waiting.length, 1);
  assert.equal(state.trusted[0].proofKeyThumbprint, "ABCDEFGH-first");
  assert.deepEqual(state.trusted[0].client, waiting[2].client);
  db.prepare(
    "INSERT INTO auth_connect_devices(proof_key_thumbprint,approved_at) VALUES (?,?)",
  ).run("ABCDEFGH-second", state.trusted[0].approvedAt);
  assert.match(
    await cli(bin, home, "revoke", duplicate),
    /^More than one trusted device/,
  );
  db.exec(
    "DELETE FROM auth_connect_devices WHERE proof_key_thumbprint='ABCDEFGH-second'",
  );
  db.exec(`INSERT INTO auth_sessions(session_id,subject,scopes,method,issued_at,expires_at,proof_key_thumbprint)
       VALUES ('device-session','cloud-connect','["access:read"]','dpop-access-token','2025-01-01','2099-01-01','ABCDEFGH-first')`);
  assert.match(await cli(bin, home, "revoke", typed), /^Revoked /);
  assert.match(await cli(bin, home, "revoke", typed), /^No trusted device/);
  assert.ok(
    db
      .prepare(
        "SELECT revoked_at FROM auth_sessions WHERE session_id='device-session'",
      )
      .get().revoked_at,
  );
  assert.ok(
    db.prepare("SELECT revoked_at FROM auth_pairing_links WHERE id='aa'").get()
      .revoked_at,
  );
  assert.equal(
    db.prepare("SELECT revoked_at FROM auth_pairing_links WHERE id='ab'").get()
      .revoked_at,
    null,
  );
  assert.equal((await listings(home)).trusted.length, 0);
  return waiting[0].verificationCode;
}
async function offline(bin, home) {
  await mkdir(home);
  assert.deepEqual(JSON.parse(await cli(bin, home, "list", "--json")), {
    waiting: [],
    trusted: [],
  });
  const db = new DatabaseSync(path.join(home, "userdata/statev2.sqlite"));
  try {
    await flow(bin, home, db);
    db.exec(
      "INSERT INTO auth_connect_devices(proof_key_thumbprint,approved_at,client_json) VALUES ('bad','2025-01-01','{}')",
    );
    for (const b of bins)
      await assert.rejects(
        cli(b, home, "list", "--json"),
        (e) =>
          e.code === 1 &&
          e.stdout.includes(
            "ServerAuthConnectDevicesError: Failed to update T3 Connect devices.",
          ),
      );
  } finally {
    db.close();
  }
}
async function live(server, home) {
  await mkdir(home);
  const other = bins[1 - bins.indexOf(server)];
  await withServer(server, home, async (db, _http, auth) => {
    const code = await flow(other, home, db);
    const post = (suffix, data, headers = { cookie: auth.cookie }) =>
      fetch(auth.base + "/api/auth/" + suffix, {
        method: "POST",
        headers: { ...headers, "content-type": "application/json" },
        body: JSON.stringify(data),
      });
    const token = (
      await run(
        other,
        home,
        "session",
        "issue",
        "--scope",
        "access:read",
        "--token-only",
      )
    ).stdout.trim();
    const read = { authorization: "Bearer " + token };
    for (const [headers, body, status] of [
      [{}, {}, 401],
      [read, {}, 400],
      [read, { pairingLinkId: "zz" }, 403],
      [{ cookie: auth.cookie }, { pairingLinkId: " " }, 400],
    ]) {
      const r = await post("connect-devices/approve", body, headers);
      assert.equal(r.status, status);
      if (status === 400) assert.equal(await r.text(), "");
    }
    const approve = (id) =>
      post("connect-devices/approve", { pairingLinkId: id }).then((r) =>
        r.json(),
      );
    assert.deepEqual(await approve("expired"), { approved: false });
    assert.deepEqual(await approve("  zz "), { approved: true });
    const original = db
      .prepare(
        "SELECT approved_at FROM auth_connect_devices WHERE proof_key_thumbprint='ZYXWVUTS-solo'",
      )
      .get().approved_at;
    db.exec(
      `UPDATE auth_pairing_links SET requested_client_json='{"label":"updated","deviceType":"mobile"}' WHERE id='zz'`,
    );
    assert.deepEqual(await approve("zz"), { approved: true });
    const snapshot = await firstFrame(auth, "subscribeAuthAccess", {});
    assert.deepEqual(snapshot.payload.connectDevices, [
      {
        proofKeyThumbprint: "ZYXWVUTS-solo",
        verificationCode: code,
        client: { label: "updated", deviceType: "mobile" },
        approvedAt: original,
      },
    ]);
    assert.ok(
      snapshot.payload.pairingLinks.every(
        (p) => p.id !== "zz" && p.id !== "private",
      ),
    );
    assert.deepEqual(
      await (
        await post("connect-devices/revoke", { proofKeyThumbprint: "missing" })
      ).json(),
      { revoked: false },
    );
    db.exec(`INSERT INTO auth_sessions(session_id,subject,scopes,method,issued_at,expires_at)
      VALUES ('old','offline','[]','bearer-access-token','2025-01-01','2025-01-02');
      INSERT INTO auth_pairing_links(id,credential,subject,method,scopes,created_at,expires_at)
      VALUES ('without-key','unspent','one-time-token','one-time-token','[]','2025-01-01','2099-01-01');`);
    const n = db
      .prepare("SELECT count(*) n FROM auth_sessions WHERE revoked_at IS NULL")
      .get().n;
    assert.deepEqual(await (await post("clients/revoke-others", {})).json(), {
      revokedCount: n - 1,
    });
    assert.equal(
      db
        .prepare(
          "SELECT count(*) n FROM auth_pairing_links WHERE revoked_at IS NULL AND consumed_at IS NULL",
        )
        .get().n,
      0,
    );
    assert.equal(
      db.prepare("SELECT count(*) n FROM auth_connect_devices").get().n,
      0,
    );
    assert.deepEqual(await (await post("clients/revoke-others", {})).json(), {
      revokedCount: 0,
    });
  });
  await withServer(server, home, async () => {
    const state = JSON.parse(await cli(other, home, "list", "--json"));
    assert.deepEqual(state, { waiting: [], trusted: [] });
  });
}
try {
  for (const args of [
    ["--help"],
    ["approve", "--help"],
    ["list", "--help"],
    ["revoke", "--help"],
  ]) {
    const [a, b] = await Promise.all(
      bins.map((bin) => cli(bin, root, ...args)),
    );
    assert.equal(b.replaceAll("t3go auth", "t3 auth"), a);
  }
  for (const [i, bin] of bins.entries()) {
    await offline(bin, path.join(root, "offline" + i));
    await live(bin, path.join(root, "server" + i));
  }
  console.log(
    "Matched device lists, code collisions, approvals, revocation, access snapshots, bulk retirement and restarts across both CLIs and servers.",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
