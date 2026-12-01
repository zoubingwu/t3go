// Run inside an offline Linux container with {"schemaVersion":1,"organization":"Lab",
// "limits":{"clients":["local-browser"]}} mounted read-only at /etc/t3code/policy.json.
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import {
  mkdir,
  mkdtemp,
  readFile,
  rm,
  writeFile,
  readdir,
} from "node:fs/promises";
import net from "node:net";
import { DatabaseSync } from "node:sqlite";
import { createPrivateKey, createPublicKey, sign, verify } from "node:crypto";
import { once } from "node:events";
import os from "node:os";
import path from "node:path";
import { connect, withServer } from "./server-fixture.mjs";

// The second fixture enables both local-browser and remote, with connect set to false.
const [official, native] = process.argv.slice(2);
const policy = JSON.parse(await readFile("/etc/t3code/policy.json", "utf8"));
const localOnly = !policy.limits.clients.includes("remote");
const singleMode =
  policy.limits.clients.length === 1 &&
  policy.limits.clients[0] !== "local-browser";
if (!singleMode)
  assert.deepEqual(
    policy.limits,
    localOnly
      ? { clients: ["local-browser"] }
      : { clients: ["local-browser", "remote"], connect: false },
  );
assert.equal(policy.organization, "Lab");
const root = await mkdtemp(path.join(os.tmpdir(), "t3-policy-clients-"));
const secretNames = [
  "cloud-cli-desired-link",
  "cloud-linked-user-id",
  "cloud-relay-url",
  "cloud-relay-issuer",
  "cloud-relay-environment-credential",
  "cloud-mint-ed25519-public-key",
  "cloud-endpoint-runtime-config",
  "cloud-endpoint-confirmed-origin",
  "cloud-publish-agent-activity",
  "cloud-hold-webhooks-while-offline",
  "cloud-link-revoked",
];
async function exercise(binary, dir) {
  await mkdir(dir);
  const bin = path.join(dir, "bin");
  await mkdir(bin);
  // Each case runs only this synthetic CLI. No tailnet or real routes are involved.
  const calls = path.join(dir, "calls");
  const state = path.join(dir, "status");
  await writeFile(
    path.join(bin, "tailscale"),
    `#!/bin/sh
echo "$*" >> "$CALLS"
case "$*" in
  "serve status --json")
    case "$READ_FAILURE" in
      timeout) exec sleep 10 ;;
      denied) echo "permission denied" >&2; exit 1 ;;
      stopped) echo "tailscaled.service not running" >&2; exit 1 ;;
    esac
    cat "$STATUS" ;;
  "status --json") echo '{"Self":{"DNSName":"box.ts.net.","CapMap":{"https":[]}}}' ;;
  "serve --bg --https=8443 http://127.0.0.1:6383") echo '{"Web":{"box.ts.net:8443":{"Handlers":{"/":{"Proxy":"6383"}}}}}' > "$STATUS" ;;
  "serve --https=8443 --set-path=/ off"|"serve --tcp=8043 off"|"serve --https=8443 --set-path=/app off") [ "$KEEP_ROUTE" = 1 ] || echo null > "$STATUS" ;;
  *) exit 42 ;;
esac
`,
    { mode: 0o755 },
  );
  const env = {
    ...process.env,
    HOME: dir,
    T3CODE_HOME: dir,
    T3CODE_TELEMETRY_ENABLED: "false",
    DO_NOT_TRACK: "1",
    PATH: bin + ":/usr/bin:/bin",
    CALLS: calls,
    STATUS: state,
  };
  const result = [];
  const output = (args, extras = {}) => {
    const r = spawnSync(binary, args, {
      cwd: dir,
      env: { ...env, ...extras },
      encoding: "utf8",
      timeout: 15000,
    });
    assert.equal(r.error, undefined);
    assert.equal(r.status, 1, r.stdout + "\n" + r.stderr);
    const msg = r.stdout.match(/ManagedPolicyRefusedError: ([^\n]+)/)?.[1];
    assert.ok(msg, r.stdout + "\n" + r.stderr);
    return msg;
  };
  const fixedPort = 6383;
  async function denied(label, flags, data = null, extras = {}) {
    await writeFile(state, JSON.stringify(data));
    await writeFile(calls, "");
    const msg = output(
      ["serve", "--port", String(fixedPort), "--base-dir", dir, ...flags],
      extras,
    );
    result.push([label, msg, (await readFile(calls, "utf8")).trim()]);
  }
  if (singleMode) {
    const mode = policy.limits.clients[0];
    assert.ok(["desktop", "remote"].includes(mode));
    await denied("browser excluded", ["--host", "127.0.0.1"]);
    await denied(
      "other mode excluded",
      mode === "desktop"
        ? ["--host", "0.0.0.0"]
        : ["--host", "127.0.0.1", "--mode", "desktop"],
    );
    await writeFile(state, "null");
    const host = mode === "remote" ? "0.0.0.0" : "localhost";
    const child = spawn(
      binary,
      [
        "serve",
        "--base-dir",
        dir,
        "--host",
        host,
        "--port",
        String(fixedPort),
        "--mode",
        mode === "desktop" ? "desktop" : "web",
      ],
      { env, cwd: dir, stdio: "ignore" },
    );
    const exited = once(child, "exit");
    try {
      const urls = ["127.0.0.1", ...(mode === "desktop" ? ["[::1]"] : [])];
      let body;
      for (let i = 0; i < 150 && !body; i++) {
        for (const ip of urls)
          try {
            const res = await fetch(
              "http://" + ip + ":" + fixedPort + "/api/auth/session",
            );
            if (res.ok) {
              body = await res.json();
              break;
            }
          } catch {}
        if (!body) await new Promise((done) => setTimeout(done, 50));
        assert.equal(child.exitCode, null);
      }
      assert.equal(
        body?.auth.policy,
        mode === "desktop" ? "desktop-managed-local" : "remote-reachable",
      );
      result.push([
        "allowed mode",
        body.auth.policy,
        body.auth.bootstrapMethods,
        body.authenticated,
      ]);
    } finally {
      child.kill();
      await exited;
    }
    return result;
  }
  if (localOnly) {
    for (const host of [
      "0.0.0.0",
      "127.office.example",
      "::ffff:127.0.0.1",
      "",
    ]) {
      await denied("host " + host, ["--host", host]);
    }
    await denied("desktop", ["--host", "127.0.0.1", "--mode", "desktop"]);
    await denied("LAN", ["--lan"]);
    await denied("serve flag", ["--tailscale-serve"]);
    await denied("serve env", [], null, { T3CODE_TAILSCALE_SERVE: "true" });
    const listener = net.createServer().listen(fixedPort, "127.0.0.1");
    await once(listener, "listening");
    try {
      await denied("occupied port", ["--host", "127.0.0.1"]);
    } finally {
      await new Promise((resolve) => listener.close(resolve));
    }
    const tcp = { TCP: { 8043: { TCPForward: "127.0.0.1:" + fixedPort } } };
    const web = (name, target) => ({
      Web: { [name + ":8443"]: { Handlers: { "/app": { Proxy: target } } } },
    });
    for (const [label, data] of [
      ["service", { Services: { "svc:peer": tcp } }],
      ["foreground", { Foreground: { abc: tcp } }],
      ["ambiguous", web("box.ts.net", "http://localhost:" + fixedPort)],
      ["old name", web("old.ts.net", String(fixedPort))],
      ["malformed nested", { ...tcp, Services: { bad: { Web: null } } }],
      [
        "combined",
        {
          ...web("old.ts.net", "https+insecure://[::ffff:7f00:1]:06383"),
          Services: { "svc:peer": tcp },
          Foreground: { abc: tcp },
        },
      ],
    ])
      await denied(label, [], data);
    await denied("off leaves route", [], tcp, { KEEP_ROUTE: "1" });
    await denied("CLI permission failure", [], null, {
      READ_FAILURE: "denied",
    });
    await denied("CLI timeout", [], null, { READ_FAILURE: "timeout" });
    for (const [label, config, off, extra = {}] of [
      ["remove TCP", tcp, "serve --tcp=8043 off"],
      [
        "remove current web path",
        web("box.ts.net", "https+insecure://[::ffff:7f00:1]:06383"),
        "serve --https=8443 --set-path=/app off",
      ],
      ["different loopback", web("box.ts.net", "http://127.0.0.2:6383"), null],
      ["daemon stopped", null, null, { READ_FAILURE: "stopped" }],
    ]) {
      await writeFile(state, JSON.stringify(config));
      await writeFile(calls, "");
      await withServer(
        binary,
        dir,
        async () => {},
        { ...env, ...extra },
        fixedPort,
      );
      const actions = (await readFile(calls, "utf8"))
        .trim()
        .split("\n")
        .filter((cmd) => cmd.endsWith(" off"));
      assert.deepEqual(actions, off ? [off] : []);
      result.push([label, actions]);
    }
  }

  if (!localOnly) {
    const bg = "serve --bg --https=8443 http://127.0.0.1:6383";
    for (const change of [false, true]) {
      await writeFile(state, "null");
      await writeFile(calls, "");
      await withServer(
        binary,
        dir,
        async () => {
          for (
            let i = 0;
            i < 100 && !(await readFile(calls, "utf8")).includes(bg);
            i++
          )
            await new Promise((resolve) => setTimeout(resolve, 50));
          assert.ok((await readFile(calls, "utf8")).includes(bg));
          if (change)
            await writeFile(
              state,
              JSON.stringify({
                Web: {
                  "elsewhere.ts.net:8443": {
                    Handlers: { "/": { Proxy: "6383" } },
                  },
                },
              }),
            );
        },
        {
          ...env,
          T3CODE_TAILSCALE_SERVE: "true",
          T3CODE_TAILSCALE_SERVE_PORT: "8443",
        },
        fixedPort,
      );
      const off = (await readFile(calls, "utf8"))
        .trim()
        .split("\n")
        .filter((cmd) => cmd.endsWith(" off"));
      assert.deepEqual(
        off,
        change ? [] : ["serve --https=8443 --set-path=/ off"],
      );
      result.push(["published route at shutdown", change, off]);
    }
  }
  await writeFile(state, "null");
  const secrets = path.join(dir, "userdata", "secrets");
  await withServer(
    binary,
    dir,
    async (db, http, auth) => {
      const c = await connect(auth);
      try {
        const v = await c.call("server.getConfig", {});
        assert.deepEqual(v.value.managedPolicy.limits, {
          ...policy.limits,
          connect: false,
        });
        result.push(["config", v.value.managedPolicy]);
      } finally {
        c.close();
      }
      for (const input of [
        {},
        { access: "read-only" },
        { access: "full-access", purpose: "peer-link" },
        { access: "approval-required" },
        { access: "auto-accept-edits" },
        { access: "auto" },
        { scopes: ["orchestration:read", "orchestration:read"] },
      ]) {
        const response = await fetch(auth.base + "/api/auth/pairing-token", {
          method: "POST",
          headers: { cookie: auth.cookie, "content-type": "application/json" },
          body: JSON.stringify(input),
        });
        const body = await response.json();
        if (input.scopes) {
          assert.equal(response.status, 400);
          assert.ok(body.traceId);
          delete body.traceId;
        } else if (localOnly) {
          assert.equal(response.status, 403);
        } else {
          assert.equal(response.status, 200);
          assert.match(body.id, /^[a-f0-9-]{36}$/i);
          assert.ok(Date.parse(body.expiresAt) > Date.now());
          const stored = db
            .prepare(
              "SELECT subject,scopes,credential FROM auth_pairing_links WHERE id=?",
            )
            .get(body.id);
          assert.equal(body.credential, stored.credential);
          const m = body.credential.match(
            /^(.*?)[23456789ABCDEFGHJKLMNPQRSTUVWXYZ]{12}$/,
          );
          assert.ok(m);
          body.prefix = m[1];
          delete body.credential;
          delete body.id;
          delete body.expiresAt;
          body.subject = stored.subject;
          body.scopes = JSON.parse(stored.scopes);
        }
        result.push(["pair via HTTP", input, response.status, body]);
      }
      if (localOnly)
        for (const flag of [[], ["--tailscale"]])
          result.push([
            "pair " + flag,
            output(["pair", "--base-dir", dir, ...flag]),
          ]);
      const future = "2099-01-01T00:00:00.000Z",
        past = "2001-01-01T00:00:00.000Z";
      const sessions = [
        ["link", "one-time-token", "127.0.0.1"],
        ["cloud", "cloud-connect", null],
        ["desktop", "desktop-bootstrap", "10.0.0.9"],
        ["local", "administrative-bootstrap", "127.0.0.2"],
        ["remote", "administrative-bootstrap", "10.0.0.9"],
        ["unset", "administrative-bootstrap", null],
        ["expired", "one-time-token", null, past],
        ["revoked", "one-time-token", null, future, past],
      ];
      const insert = db.prepare(
        "INSERT INTO auth_sessions(session_id,subject,method,scopes,issued_at,expires_at,client_ip_address,revoked_at) VALUES (?,?, 'browser-session-cookie','[]',?,?,?,?)",
      );
      for (const [id, sub, ip, exp = future, rev = null] of sessions)
        insert.run("fixture-" + id, sub, past, exp, ip, rev);
      const grant = db.prepare(
        "INSERT INTO auth_pairing_links(id,credential,subject,method,scopes,created_at,expires_at,consumed_at) VALUES (?,?,?,'one-time-token','[]',?,?,?)",
      );
      for (const [id, sub, exp, used] of [
        ["link", "one-time-token"],
        ["cloud", "cloud-connect"],
        ["approve", "mcp-approval:operator"],
        ["kept", "administrative-bootstrap"],
        ["expired", "one-time-token", past],
        ["used", "one-time-token", future, past],
      ])
        grant.run("fixture-" + id, id, sub, past, exp ?? future, used ?? null);
      for (const [id, approved] of [
        ["fixture-waiting", false],
        ["fixture-trusted", true],
      ]) {
        const thumb = id.padEnd(43, "x");
        if (approved)
          db.prepare(
            "INSERT INTO auth_connect_devices(proof_key_thumbprint,approved_at) VALUES (?,?)",
          ).run(thumb, past);
        grant.run(id, id, "cloud-connect", past, future, null);
        db.prepare(
          "UPDATE auth_pairing_links SET requires_connect_approval=1, proof_key_thumbprint=? WHERE id=?",
        ).run(thumb, id);
      }
    },
    env,
  );
  for (const name of [...secretNames, "fixture-kept"])
    await writeFile(path.join(secrets, name + ".bin"), "fixture");
  const readRows = (db, table, id) =>
    db
      .prepare(
        `SELECT ${id} AS id, revoked_at AS at FROM ${table} WHERE ${id} LIKE 'fixture-%' ORDER BY 1`,
      )
      .all();
  let previous;
  const keyFile = path.join(secrets, "cloud-link-ed25519-key-pair.bin");
  const initialKey = await readFile(keyFile, "utf8");
  const { privateKey, publicKey } = JSON.parse(initialKey);
  assert.equal(createPublicKey(publicKey).asymmetricKeyType, "ed25519");
  const proof = sign(
    null,
    Buffer.from("fixture"),
    createPrivateKey(privateKey),
  );
  assert.ok(
    verify(null, Buffer.from("fixture"), createPublicKey(publicKey), proof),
  );
  for (let i = 0; i < 2; i++)
    await withServer(
      binary,
      dir,
      async (db) => {
        assert.equal(await readFile(keyFile, "utf8"), initialKey);
        const rows = [
          ...readRows(db, "auth_sessions", "session_id"),
          ...readRows(db, "auth_pairing_links", "id"),
        ];
        if (previous) assert.deepEqual(rows, previous);
        previous = rows;
        const removed = rows.filter((x) => x.at !== null).map((x) => x.id);
        assert.deepEqual(
          removed,
          localOnly
            ? [
                "fixture-cloud",
                "fixture-link",
                "fixture-remote",
                "fixture-revoked",
                "fixture-approve",
                "fixture-cloud",
                "fixture-link",
                "fixture-waiting",
              ]
            : [
                "fixture-cloud",
                "fixture-revoked",
                "fixture-cloud",
                "fixture-waiting",
              ],
        );
        const pending = db
          .prepare(
            "SELECT id,connect_denied AS denied FROM auth_pairing_links WHERE requires_connect_approval=1 ORDER BY id",
          )
          .all()
          .map((r) => [r.id, r.denied]);
        assert.deepEqual(pending, [
          ["fixture-trusted", 0],
          ["fixture-waiting", 1],
        ]);
        const remaining = (await readdir(secrets)).filter(
          (name) => name.startsWith("cloud-") || name === "fixture-kept.bin",
        );
        assert.deepEqual(remaining, [
          "cloud-link-ed25519-key-pair.bin",
          "fixture-kept.bin",
        ]);
        result.push(["restart " + i, removed, remaining]);
      },
      env,
    );
  // An existing environment can still have its original split private and public files.
  const legacy = path.join(root, path.basename(dir) + "-legacy");
  const keyDir = path.join(legacy, "userdata", "secrets");
  await mkdir(keyDir, { recursive: true });
  await writeFile(
    path.join(keyDir, "cloud-link-ed25519-private-key.bin"),
    privateKey,
  );
  await writeFile(
    path.join(keyDir, "cloud-link-ed25519-public-key.bin"),
    publicKey,
  );
  await withServer(
    binary,
    legacy,
    async () => {
      const pair = JSON.parse(
        await readFile(
          path.join(keyDir, "cloud-link-ed25519-key-pair.bin"),
          "utf8",
        ),
      );
      assert.deepEqual(pair, { privateKey, publicKey });
      result.push(["legacy environment key", true]);
    },
    env,
  );
  return result;
}
// Keep the port and data directory when switching binaries so an existing browser
// presents the same cookie. Model an archived remote client by changing its saved IP.
async function existingBrowsers(from, to, dir) {
  await mkdir(dir);
  const port = 6393;
  const env = { PATH: "/usr/bin:/bin" };
  const cookies = [];
  for (let i = 0; i < 2; i++) {
    await withServer(
      from,
      dir,
      async (db, http, auth) => {
        const session = await (await http("/api/auth/session")).json();
        assert.equal(session.authenticated, true);
        cookies.push([auth.cookie, session.sessionId]);
      },
      env,
      port,
    );
  }
  const db = new DatabaseSync(path.join(dir, "userdata", "statev2.sqlite"));
  try {
    db.prepare(
      "UPDATE auth_sessions SET client_ip_address=? WHERE session_id=?",
    ).run("192.0.2.11", cookies[1][1]);
  } finally {
    db.close();
  }
  await withServer(
    to,
    dir,
    async (db, http, auth) => {
      for (const [i, [cookie, id]] of cookies.entries()) {
        const res = await fetch(auth.base + "/api/auth/session", {
          headers: { cookie },
        });
        const body = await res.json();
        assert.equal(body.authenticated, i === 0 || !localOnly);
        if (body.authenticated) assert.equal(body.sessionId, id);
      }
    },
    env,
    port,
  );
}

try {
  const expected = await exercise(official, path.join(root, "official"));
  const actual = await exercise(native, path.join(root, "native"));
  assert.deepEqual(actual, expected);
  if (!singleMode) {
    await existingBrowsers(official, native, path.join(root, "upgrade"));
    await existingBrowsers(native, official, path.join(root, "return"));
  }
  console.log(
    actual.length +
      " client policy comparisons matched" +
      (singleMode
        ? ""
        : "; existing browser cookies verified in both migration directions"),
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
