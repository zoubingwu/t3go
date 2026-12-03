// Run with the official executable, t3go, and the pinned source checkout.
import assert from "node:assert/strict";
import { execFile, spawn } from "node:child_process";
import { once } from "node:events";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import net from "node:net";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { setTimeout as delay } from "node:timers/promises";
import { pathToFileURL } from "node:url";
import { promisify } from "node:util";

const [official, ported, source] = process.argv.slice(2).map((p) => path.resolve(p));
const { QrCode } = await import(pathToFileURL(path.join(source, "packages/shared/src/qrCode.ts")));
const run = promisify(execFile);

function qrFor(link) {
  const qr = QrCode.encodeText(link, QrCode.Ecc.MEDIUM);
  const rows = [];
  for (let y = -2; y < qr.size + 2; y += 2) {
    let row = "";
    for (let x = -2; x < qr.size + 2; x++) {
      row += [" ", "▄", "▀", "█"][2 * Number(qr.getModule(x, y)) + Number(qr.getModule(x, y + 1))];
    }
    rows.push(row);
  }
  return rows.join("\n");
}

async function freePort() {
  const listener = net.createServer().listen(0, "127.0.0.1");
  await once(listener, "listening");
  const port = listener.address().port;
  await new Promise((resolve) => listener.close(resolve));
  return port;
}

async function compare(serverBinary) {
  const dir = await mkdtemp(path.join(os.tmpdir(), "t3go-pair-"));
  const port = await freePort(),
    origin = "http://127.0.0.1:" + port;
  const commands = path.join(dir, "bin");
  await mkdir(commands);
  // Every Serve operation goes through this fixture, including failure cases.
  await writeFile(
    path.join(commands, "tailscale"),
    `#!/bin/sh
if [ "$1" = status ]; then
 case "$PAIR_SCENARIO" in
  missing) echo '{"Self":{}}' ;;
  disabled) echo '{"Self":{"DNSName":"localhost.","CapMap":{}}}' ;;
  *) echo '{"Self":{"DNSName":"localhost.","CapMap":{"https":[]}}}' ;;
 esac
elif [ "$2" = status ]; then
 case "$PAIR_SCENARIO" in
  occupied) echo "{\\"TCP\\":{\\"$PAIR_HTTPS_PORT\\":{\\"TCPForward\\":\\"127.0.0.1:9999\\"}}}" ;;
  *) echo null ;;
 esac
else
 echo "$@" >> "$PAIR_LOG"
fi
`,
    { mode: 0o755 },
  );
  const env = {
    ...process.env,
    HOME: dir,
    T3CODE_HOME: dir,
    T3CODE_TELEMETRY_ENABLED: "false",
    DO_NOT_TRACK: "1",
    PATH: commands + path.delimiter + process.env.PATH,
    PAIR_LOG: path.join(dir, "serve-calls"),
    PAIR_HTTPS_PORT: String(await freePort()),
  };
  const options = { cwd: dir, env, timeout: 30000 };
  const child = spawn(
    serverBinary,
    ["serve", "--base-dir", dir, "--port", String(port), "--host", "127.0.0.1"],
    { ...options, timeout: undefined, stdio: "ignore" },
  );
  const stopped = once(child, "exit");
  let db;
  try {
    let ready = false;
    for (let i = 0; i < 250; i++) {
      ready = await fetch(origin + "/.well-known/t3/environment").then(
        (r) => r.ok,
        () => false,
      );
      if (ready) break;
      await delay(40);
    }
    assert.ok(ready, "server started");
    db = new DatabaseSync(path.join(dir, "userdata/statev2.sqlite"));
    db.exec("PRAGMA busy_timeout=5000");
    const select = db.prepare(
      "SELECT scopes, subject, label, created_at, expires_at FROM auth_pairing_links WHERE credential=?",
    );
    const count = () => db.prepare("SELECT count(*) AS n FROM auth_pairing_links").get().n;
    const results = [];
    for (const cli of [official, ported]) {
      const pair = (args, opts = options) => run(cli, ["pair", "--base-dir", dir, ...args], opts);
      const contracts = [];
      for (const args of [
        [],
        [
          "--scope",
          "filesystem:read",
          "--scope",
          "terminal:read",
          "--scope",
          "filesystem:read",
          "--ttl",
          "15 minutes",
          "--label",
          "\u6d4b\u8bd5 \u624b\u673a",
        ],
        ["--scope", "relay:configure", "--ttl", "1H"],
        ["--ttl", "0ms"],
      ]) {
        const { stdout } = await pair(args);
        const token = /^Token: (\w+)$/m.exec(stdout)?.[1];
        assert.ok(token && /^[23456789ABCDEFGHJKLMNPQRSTUVWXYZ]{12}$/.test(token), "pair code");
        const link = new URL("/pair#token=" + token, origin).href;
        assert.ok(
          stdout.includes("\n\n" + qrFor(link) + "\n\nPairing URL: " + link + "\n"),
          "QR modules and URL",
        );
        assert.ok(
          stdout.includes("App link: t3code://pair?" + new URLSearchParams({ pairingUrl: link })),
          "native app URL",
        );
        const row = select.get(token);
        assert.ok(row, "credential persisted");
        assert.ok(stdout.includes("Expires: " + row.expires_at), "printed expiry");
        const ttl = Date.parse(row.expires_at) - Date.parse(row.created_at);
        const scopes = JSON.parse(row.scopes);
        assert.equal(row.subject, "one-time-token");
        assert.equal(row.label, args.includes("--label") ? "\u6d4b\u8bd5 \u624b\u673a" : "t3 pair");
        assert.equal(
          ttl,
          args.includes("0ms")
            ? 0
            : args.includes("1H")
              ? 3600000
              : args.includes("15 minutes")
                ? 900000
                : 300000,
        );
        if (args.length === 0) assert.ok(!scopes.includes("relay:configure"));
        if (args.includes("filesystem:read"))
          assert.deepEqual(scopes, ["filesystem:read", "terminal:read"]);
        const credential = token.toLowerCase().match(/.{4}/g).join("- ");
        const redeem = () =>
          fetch(origin + "/api/auth/browser-session", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ credential }),
          });
        const first = await redeem();
        if (ttl > 0) {
          assert.equal(first.status, 200);
          assert.deepEqual((await first.json()).permissions, scopes);
        } else assert.equal(first.status, 401);
        assert.equal((await redeem()).status, 401);
        contracts.push({ scopes, ttl, label: row.label });
      }
      const before = count();
      for (const args of [
        ["--scope", "wrong"],
        ["--scope", "review:write"],
        ["--ttl", "1h2m"],
        ["--tailscale-serve-port", "0"],
      ]) {
        await assert.rejects(pair(args), (e) => Boolean(e.code));
      }
      const tsArgs = ["--tailscale", "--tailscale-serve-port", env.PAIR_HTTPS_PORT];
      for (const [mode, message] of [
        ["missing", "no MagicDNS name"],
        ["disabled", "not enabled on your tailnet"],
        ["occupied", "already serves something"],
      ]) {
        await assert.rejects(
          pair(tsArgs, { ...options, env: { ...env, PAIR_SCENARIO: mode } }),
          (e) => (e.stdout + e.stderr).includes(message),
        );
      }
      assert.equal(count(), before, "failed commands minted no grants");
      const { stdout } = await pair(tsArgs);
      assert.ok(
        stdout.includes("Pairing URL: https://localhost:" + env.PAIR_HTTPS_PORT + "/pair#token="),
      );
      assert.ok(stdout.includes("HTTPS endpoint has not answered yet"));
      assert.ok(
        (await readFile(env.PAIR_LOG, "utf8"))
          .trim()
          .split("\n")
          .every((line) => line === "serve --bg --https=" + env.PAIR_HTTPS_PORT + " " + origin),
      );
      results.push(contracts);
    }
    const statePath = path.join(dir, "userdata/server-runtime.json");
    const originalState = JSON.parse(await readFile(statePath, "utf8"));
    const descriptor = await (await fetch(origin + "/.well-known/t3/environment")).json();
    let body;
    const stub = http
      .createServer((req, res) => {
        assert.equal(req.url, "/.well-known/t3/environment");
        res.setHeader("Content-Type", "application/json");
        res.end(JSON.stringify(body));
      })
      .listen(0, "127.0.0.1");
    await once(stub, "listening");
    const mockOrigin = "http://127.0.0.1:" + stub.address().port;
    const worktree = path.join(dir, "detached");
    await mkdir(worktree);
    await writeFile(path.join(worktree, ".git"), "gitdir: ../repo/worktrees/example\n");
    try {
      for (const cli of [official, ported]) {
        const countBefore = count();
        for (const [change, reply, expected] of [
          [{ pid: 2147483647 }, descriptor, "No running T3 Code server"],
          [{ origin: mockOrigin }, { label: "Other service" }, "No running T3 Code server"],
          [
            { origin: mockOrigin },
            { ...descriptor, orchestrationProtocolVersion: 3 },
            "speaks orchestration protocol 3",
          ],
          [
            { origin: mockOrigin },
            { ...descriptor, orchestrationProtocolVersion: undefined },
            "speaks orchestration protocol 1",
          ],
        ]) {
          body = reply;
          await writeFile(statePath, JSON.stringify({ ...originalState, ...change }));
          await assert.rejects(run(cli, ["pair", "--base-dir", dir], options), (e) =>
            (e.stdout + e.stderr).includes(expected),
          );
        }
        await writeFile(statePath, JSON.stringify(originalState));
        await assert.rejects(run(cli, ["pair"], { ...options, cwd: worktree }), (e) =>
          (e.stdout + e.stderr).includes("In a linked worktree, pass --base-dir"),
        );
        assert.equal(count(), countBefore);
      }
    } finally {
      await writeFile(statePath, JSON.stringify(originalState));
      await new Promise((resolve) => stub.close(resolve));
    }
    assert.deepEqual(results[1], results[0]);
  } finally {
    db?.close();
    if (child.exitCode === null && child.signalCode === null) child.kill("SIGTERM");
    await stopped;
    await rm(dir, { recursive: true, force: true });
  }
}
try {
  await compare(official);
  await compare(ported);
  console.log(
    "pair: both CLIs matched on both servers, including QR modules, grants, redemption, errors and simulated Tailscale Serve",
  );
} catch (error) {
  // CLI output may include credentials. Print only assertions and their call sites.
  if (error.code === "ERR_ASSERTION") throw error;
  console.error(
    "Pair comparison failed:",
    error.code,
    error.stack
      ?.split("\n")
      .filter((l) => l.includes("e2e/pair.mjs"))
      .join("\n"),
  );
  process.exitCode = 1;
}
