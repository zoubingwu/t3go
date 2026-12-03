import { supportedHelp } from "./cli-help-fixture.mjs";
// Run both released CLIs against the same isolated data directories and live servers.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import {
  mkdtemp,
  mkdir,
  readFile,
  writeFile,
  rm,
  stat,
} from "node:fs/promises";
import net from "node:net";
import { once } from "node:events";
import os from "node:os";
import path from "node:path";
import { promisify } from "node:util";
import { DatabaseSync } from "node:sqlite";
import { withServer } from "./server-fixture.mjs";

const exec = promisify(execFile);
const [official, native] = process.argv.slice(2).map((p) => path.resolve(p));
const root = await mkdtemp(path.join(os.tmpdir(), "t3-auth-pairing-"));
const alphabet = /^[23456789ABCDEFGHJKLMNPQRSTUVWXYZ]{12}$/;
const iso = /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$/;
const compareName = (s) => s.replaceAll("t3go auth", "t3 auth");
async function cli(bin, dir, args, extras = {}, prefix = ["auth", "pairing"]) {
  const env = {
    ...process.env,
    HOME: dir,
    T3CODE_HOME: dir,
    T3CODE_TELEMETRY_ENABLED: "false",
    DO_NOT_TRACK: "1",
    NO_COLOR: "1",
    ...extras,
  };
  try {
    const { stdout, stderr } = await exec(bin, [...prefix, ...args], {
      env,
      cwd: dir,
      timeout: 30000,
    });
    return { code: 0, out: stdout, err: stderr };
  } catch (e) {
    if (typeof e.code !== "number") throw e;
    return { code: e.code, out: e.stdout, err: e.stderr };
  }
}
function json(r) {
  assert.equal(r.code, 0, r.err + r.out);
  assert.equal(r.err, "");
  assert.equal(r.out.trimEnd() + "\n\n", r.out);
  return JSON.parse(r.out);
}
function issued(v) {
  assert.match(v.id, /^[a-f0-9-]{36}$/);
  assert.match(v.credential, alphabet);
  assert.match(v.expiresAt, iso);
}
async function offline(dir) {
  await mkdir(dir);
  for (const args of [
    ["nonesuch"],
    ["pairing", ""],
    ["--", "session", "--help"],
    ["--help", "pairing"],
    ["--log-level", "info", "session", "list", "--help"],
    ["session", "--version", "list", "--help"],
    ["session list"],
  ]) {
    const run = (bin) => cli(bin, dir, args, {}, ["auth"]);
    const before = await run(official), after = await run(native);
    assert.deepEqual(
      [after.code, compareName(after.out), compareName(after.err)],
      [before.code, supportedHelp(before.out), before.err],
      String(args),
    );
  }
  for (const args of [
    ["--help"],
    ["create", "--help"],
    ["list", "-h"],
    ["revoke", "--help"],
    ["create", "--ttl", "bad"],
    ["create", "--base-url", "not a URL"],
    ["create", "--base-url", "ftp://bad"],
    ["create", "--scope", "bogus"],
    ["create", "--scope"],
    ["list", "--json=bad"],
    ["list", "--json", "--no-json"],
    ["revoke"],
    ["revoke", "   "],
    ["list", "oops"],
    ["list", "--unknown"],
    ["list", "--jso"],
    ["list", "--no-jso"],
    ["list", "--no-json", "false"],
    ["list", "--no-json=true", "extra", "--bad"],
    ["list", "--json=bad", "extra"],
  ]) {
    const before = await cli(official, dir, args),
      after = await cli(native, dir, args);
    assert.deepEqual(
      [after.code, compareName(after.out), compareName(after.err)],
      [before.code, supportedHelp(before.out), before.err],
      String(args),
    );
  }
  for (const bin of [native, official]) {
    const home = path.join(dir, bin === native ? "go" : "upstream");
    await mkdir(home);
    assert.deepEqual(json(await cli(bin, home, ["list", "--json"])), []);
    const other = bin === native ? official : native;
    const args = [
      "create",
      "--scope",
      "filesystem:read",
      "--scope",
      "relay:configure",
      "--scope",
      "filesystem:read",
      "--label",
      " <&> ",
      "--ttl",
      "15 minutes",
      "--base-url",
      "https://EXAMPLE.invalid:443/old?token=old#abc",
      "--json",
    ];
    const grant = json(await cli(bin, home, args));
    issued(grant);
    assert.deepEqual(grant.scopes, ["filesystem:read", "relay:configure"]);
    assert.equal(grant.label, " <&> ");
    assert.equal(
      grant.pairUrl,
      "https://example.invalid/pair#token=" + grant.credential,
    );
    const db = new DatabaseSync(path.join(home, "userdata/statev2.sqlite"));
    try {
      const row = db
        .prepare("SELECT * FROM auth_pairing_links WHERE id=?")
        .get(grant.id);
      assert.equal(row.credential, grant.credential);
      assert.equal(
        Date.parse(grant.expiresAt) - Date.parse(row.created_at),
        900000,
      );
      const list = await cli(bin, home, ["list", "--json"]);
      assert.deepEqual(list, await cli(other, home, ["list", "--json"]));
      assert.ok(!list.out.includes(grant.credential));
      assert.deepEqual(json(list), [
        {
          id: grant.id,
          label: grant.label,
          scopes: grant.scopes,
          createdAt: row.created_at,
          expiresAt: grant.expiresAt,
        },
      ]);
      assert.deepEqual(
        await cli(bin, home, ["list"]),
        await cli(other, home, ["list"]),
      );
      for (const [ttl, millis] of [
        ["300000d", 25920000000000],
        ["-1 seconds", -1000],
        ["0.5 nanos", 0],
      ]) {
        const trial = json(
          await cli(bin, home, ["create", "--ttl=" + ttl, "--json"]),
        );
        issued(trial);
        const t = db
          .prepare(
            "SELECT created_at AS stamp FROM auth_pairing_links WHERE id=?",
          )
          .get(trial.id);
        assert.equal(Date.parse(trial.expiresAt) - Date.parse(t.stamp), millis);
        assert.equal((await cli(other, home, ["revoke", trial.id])).code, 0);
      }
      for (const ttl of ["Infinity", "-Infinity"]) {
        const size = db
          .prepare("SELECT count(*) AS n FROM auth_pairing_links")
          .get().n;
        const r = await cli(bin, home, ["create", "--ttl=" + ttl, "--json"]);
        assert.equal(r.code, 1);
        assert.match(r.out, /RangeError: Invalid time value/);
        assert.equal(
          db.prepare("SELECT count(*) AS n FROM auth_pairing_links").get().n,
          size,
        );
      }
      const late = json(
        await cli(bin, home, ["create", "--ttl", "0ms", "--json"]),
      );
      issued(late);
      assert.equal(json(await cli(other, home, ["list", "--json"])).length, 1);
      const revoke = await cli(bin, home, ["revoke", late.id]);
      assert.equal(revoke.out, `Revoked pairing credential ${late.id}.\n\n`);
      const both = await Promise.all(
        [bin, other].map((b) => cli(b, home, ["revoke", grant.id])),
      );
      assert.deepEqual(
        both.map((x) => x.code),
        [0, 0],
      );
      assert.equal(both.filter((x) => x.out.startsWith("Revoked ")).length, 1);
      assert.deepEqual(json(await cli(bin, home, ["list", "--json"])), []);

      const secret = json(await cli(bin, home, ["create", "--json", "yes"]));
      issued(secret);
      db.prepare(
        "UPDATE auth_pairing_links SET scopes=?, subject='mcp-approval:auto' WHERE id=?",
      ).run('["invalid"]', secret.id);
      for (const b of [bin, other]) {
        const bad = await cli(b, home, ["list", "--json"]);
        assert.equal(bad.code, 1);
        assert.match(
          bad.out,
          /ServerAuthPairingLinksListError: Failed to list pairing links/,
        );
        assert.ok(!bad.out.includes(secret.credential));
      }
      db.prepare("UPDATE auth_pairing_links SET scopes='[]' WHERE id=?").run(
        secret.id,
      );
      for (const [subject, needs, trusted] of [
        ["one-time-token", 0, false],
        ["administrative-bootstrap", 0, false],
        ["mcp-approval:peer-link:read-only", 0, false],
        ["cloud-connect", 1, true],
        ["cloud-connect", 1, false],
      ]) {
        const proof = "key-" + subject + String(trusted);
        if (trusted)
          db.prepare(
            "INSERT INTO auth_connect_devices(proof_key_thumbprint,approved_at) VALUES (?,?)",
          ).run(proof, new Date().toISOString());
        db.prepare(
          "UPDATE auth_pairing_links SET subject=?,requires_connect_approval=?,proof_key_thumbprint=? WHERE id=?",
        ).run(subject, needs, proof, secret.id);
        const list = await cli(bin, home, ["list", "--json"]);
        assert.deepEqual(list, await cli(other, home, ["list", "--json"]));
        assert.equal(
          json(list).length,
          Number(
            !trusted &&
              !subject.startsWith("mcp-approval:") &&
              subject !== "administrative-bootstrap",
          ),
        );
        if (trusted) {
          assert.match(
            (await cli(bin, home, ["revoke", secret.id])).out,
            /No active pairing credential/,
          );
        }
      }
      const stateFile = path.join(home, "userdata/server-runtime.json");
      const listener = net.createServer().listen(0, "127.0.0.1");
      await once(listener, "listening");
      const origin = "http://127.0.0.1:" + listener.address().port;
      await new Promise((done) => listener.close(done));
      await writeFile(
        stateFile,
        JSON.stringify({
          version: 1,
          pid: process.pid,
          port: Number(new URL(origin).port),
          host: "127.0.0.1",
          origin,
          startedAt: new Date().toISOString(),
          ownerId: "stale",
        }),
      );
      const r = await cli(bin, home, ["revoke", secret.id]);
      assert.equal(r.code, 0, r.err + r.out);
      assert.match(r.out, /Revoked pairing credential/);
      assert.equal(
        db
          .prepare(
            "SELECT connect_denied AS denied FROM auth_pairing_links WHERE id=?",
          )
          .get(secret.id).denied,
        1,
      );
      await assert.rejects(stat(stateFile), { code: "ENOENT" });
    } finally {
      db.close();
    }
  }
}
async function live(server, dir) {
  await mkdir(dir);
  await withServer(server, dir, async (db, http, auth) => {
    for (const bin of [official, native]) {
      const other = bin === native ? official : native;
      const mint = () => cli(bin, dir, ["create", "--json"]);
      const login = (credential) =>
        fetch(auth.base + "/api/auth/browser-session", {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ credential }),
        });
      const v = json(await mint());
      issued(v);
      const session = await login(v.credential);
      assert.equal(session.status, 200);
      assert.ok(session.headers.has("set-cookie"));
      const spent = await cli(other, dir, ["revoke", v.id]);
      assert.equal(
        spent.out,
        `No active pairing credential found for ${v.id}.\n\n`,
      );
      const fresh = json(await mint());
      const before = db
        .prepare(
          "SELECT count(*) AS n FROM auth_sessions WHERE subject='cli' AND revoked_at IS NOT NULL",
        )
        .get().n;
      const r = await cli(other, dir, ["revoke", fresh.id]);
      assert.equal(r.code, 0, r.err + r.out);
      assert.equal(r.out, `Revoked pairing credential ${fresh.id}.\n\n`);
      assert.equal(
        db
          .prepare(
            "SELECT count(*) AS n FROM auth_sessions WHERE subject='cli' AND revoked_at IS NOT NULL",
          )
          .get().n,
        before + 1,
      );
      assert.notEqual((await login(fresh.credential)).status, 200);
      assert.deepEqual(json(await cli(bin, dir, ["list", "--json"])), []);

      const retry = json(await mint());
      const file = path.join(dir, "userdata/server-runtime.json");
      const old = await readFile(file, "utf8");
      const broken = net
        .createServer((socket) => socket.once("data", () => socket.destroy()))
        .listen(0, "127.0.0.1");
      await once(broken, "listening");
      const state = {
        ...JSON.parse(old),
        origin: "http://127.0.0.1:" + broken.address().port,
        port: broken.address().port,
      };
      try {
        await writeFile(file, JSON.stringify(state));
        const unconfirmed = await cli(bin, dir, ["revoke", retry.id]);
        assert.equal(unconfirmed.code, 1);
        assert.match(
          unconfirmed.out,
          /RunningServerNoReplyError:/,
          unconfirmed.err,
        );
        await new Promise((done) => broken.close(done));
        const refused = await cli(bin, dir, ["revoke", retry.id]);
        assert.equal(refused.code, 1);
        assert.match(
          refused.out,
          /RunningServerUnreachableError:/,
          refused.err,
        );
        assert.equal(
          db
            .prepare(
              "SELECT revoked_at AS at FROM auth_pairing_links WHERE id=?",
            )
            .get(retry.id).at,
          null,
        );
      } finally {
        if (broken.listening) await new Promise((done) => broken.close(done));
        await writeFile(file, old);
      }
      assert.match(
        (await cli(bin, dir, ["revoke", retry.id])).out,
        /Revoked pairing credential/,
      );
    }
  });
}
async function policy() {
  const policy = JSON.parse(await readFile("/etc/t3code/policy.json", "utf8"));
  assert.deepEqual(policy.limits.clients, ["local-browser"]);
  for (const bin of [official, native]) {
    const dir = path.join(root, bin === native ? "go" : "upstream");
    await mkdir(dir);
    assert.deepEqual(json(await cli(bin, dir, ["list", "--json"])), []);
    const denied = await cli(bin, dir, ["create", "--json"]);
    assert.equal(denied.code, 1);
    assert.match(
      denied.out,
      /ManagedPolicyRefusedError: Lab's policy does not allow remote clients, so this server cannot create pairing links/,
    );
    const db = new DatabaseSync(path.join(dir, "userdata/statev2.sqlite"));
    try {
      assert.equal(
        db.prepare("SELECT count(*) AS n FROM auth_pairing_links").get().n,
        0,
      );
      db.prepare(
        "INSERT INTO auth_pairing_links(id,credential,method,scopes,subject,created_at,expires_at) VALUES ('old','fixture','one-time-token','[]','one-time-token',?,?)",
      ).run(new Date().toISOString(), "2099-01-01T00:00:00.000Z");
      assert.deepEqual(json(await cli(bin, dir, ["list", "--json"])), []);
      assert.match(
        db
          .prepare(
            "SELECT revoked_at AS stamp FROM auth_pairing_links WHERE id='old'",
          )
          .get().stamp,
        iso,
      );
    } finally {
      db.close();
    }
  }
}

async function storagePaths() {
  let first;
  for (const bin of [official, native]) {
    const dir = path.join(root, bin === native ? "go-paths" : "official-paths");
    await mkdir(dir);
    const alt = {
      T3CODE_HOME: undefined,
      VITE_DEV_SERVER_URL: "http://127.0.0.1:1789",
    };
    const r = await cli(bin, dir, ["list"], alt);
    assert.equal(r.code, 0, r.err);
    const out = r.out.replace(
      /\[\d\d:\d\d:\d\d\.\d{3}\] INFO \(#\d+\): /g,
      "INFO ",
    );
    if (first !== undefined) assert.equal(out, first);
    first = out;
    const data = path.join(dir, ".t3/dev");
    await stat(path.join(data, "statev2.sqlite"));
    const explicit = path.join(dir, "separate");
    assert.deepEqual(
      json(
        await cli(bin, dir, ["list", "--base-dir", explicit, "--json"], alt),
      ),
      [],
    );
    const db = new DatabaseSync(path.join(explicit, "userdata/statev2.sqlite"));
    const lock = new DatabaseSync(
      path.join(explicit, "userdata/server-owner.sqlite"),
    );
    try {
      db.prepare(
        "DELETE FROM effect_sql_migrations WHERE migration_id=119",
      ).run();
      lock.exec("BEGIN EXCLUSIVE");
      const r = await cli(bin, dir, ["list", "--base-dir", explicit, "--json"]);
      assert.equal(r.code, 1);
      assert.match(r.out, /ServerOwnsDatabaseError: Another T3 Code process/);
      assert.equal(
        db
          .prepare("SELECT max(migration_id) AS id FROM effect_sql_migrations")
          .get().id,
        118,
      );
    } finally {
      lock.close();
      db.close();
    }
  }
}

try {
  if (process.argv[4] === "--local-policy") {
    await policy();
    console.log(
      "Both CLIs denied remote pairing and retired old links under the mounted local-only policy",
    );
  } else {
    await storagePaths();
    await offline(path.join(root, "offline"));
    await live(official, path.join(root, "live-official"));
    await live(native, path.join(root, "live-native"));
    console.log(
      "auth pairing CLI matched across fresh stores and both live servers, including cross-redemption, revocation and concurrent writers",
    );
  }
} finally {
  await rm(root, { recursive: true, force: true });
}
