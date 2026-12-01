// Run web, supervised and desktop backends on isolated copies of a real release database.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { createHmac } from "node:crypto";
import { once } from "node:events";
import {
  mkdtemp,
  readFile,
  writeFile,
  rm,
  cp,
  mkdir,
  stat,
} from "node:fs/promises";
import net from "node:net";
import path from "node:path";
import os from "node:os";
import { DatabaseSync } from "node:sqlite";
import { setTimeout as delay } from "node:timers/promises";
import { binaryRelease, firstFrame, withServer, until, connect } from "./server-fixture.mjs";

const bins = process.argv.slice(2, 4).map((p) => path.resolve(p));
const timed = process.argv.includes("--periodic");
assert.equal(bins.length, 2);
const base = await mkdtemp(path.join(os.tmpdir(), "t3 storage 'test-")),
  seed = path.join(base, "seed");
const results = new Map();
const deadline = (promise, ms, label) => {
  let t;
  return Promise.race([
    promise,
    new Promise(
      (_, reject) => (t = setTimeout(() => reject(Error(label)), ms)),
    ),
  ]).finally(() => clearTimeout(t));
};
const sql = (file, fn) => {
  const db = new DatabaseSync(file);
  try {
    return fn(db);
  } finally {
    db.close();
  }
};
const missing = (f) =>
  stat(f).then(
    () => false,
    (e) => {
      if (e.code === "ENOENT") return true;
      throw e;
    },
  );
const hmac = (s, v) => createHmac("sha256", s).update(v).digest("hex");
try {
  await mkdir(seed);
  const cookie = await withServer(bins[0], seed, (_db, _http, c) => c.cookie);
  for (const binary of bins) {
    const { version } = binaryRelease(binary);
    const record = (k, v) => {
      if (binary === bins[0]) results.set(k, v);
      else assert.deepEqual(v, results.get(k), k);
    };
    for (const mode of [
      "manual",
      "manual desktop",
      "env without IPC",
      "managed automatic",
      "full vacuum",
      "managed successful",
      "managed locked",
      "managed retry",
      "failed request",
      "desktop seed",
      "desktop secret",
      "dev",
      ...(process.platform === "linux" && process.env.T3GO_DISK_FIXTURE === "1"
        ? ["shortfall same", "shortfall temp"]
        : []),
      ...(timed ? ["periodic"] : []),
    ]) {
      const lowSpace = mode.startsWith("shortfall");
      const root =
        mode === "shortfall same"
          ? path.join("/dev/shm", path.basename(base))
          : path.join(base, "data");
      if (mode !== "managed retry") {
        await rm(root, { recursive: true, force: true });
        await cp(seed, root, { recursive: true });
      }
      const dev = mode === "dev",
        dir = path.join(root, dev ? "dev" : "userdata"),
        db = path.join(dir, "statev2.sqlite");
      if (dev) await cp(path.join(root, "userdata"), dir, { recursive: true });
      const marker = path.join(dir, "reclaim-requested"),
        failed = path.join(dir, "reclaim-failed");
      const managed =
        lowSpace ||
        mode.startsWith("managed") ||
        mode === "full vacuum" ||
        mode === "failed request";
      const desktop = mode.startsWith("desktop ");
      const repair = [
        "managed successful",
        "managed locked",
        "managed retry",
        "failed request",
        "desktop seed",
      ].includes(mode);
      const previousFailure =
        mode === "managed retry"
          ? await readFile(failed, "utf8")
          : "previous attempt\n";
      if (mode !== "managed retry") await writeFile(failed, previousFailure);
      if (mode === "periodic")
        await writeFile(path.join(dir, "compacted-at-v2"), String(Date.now()));
      if (
        (repair && mode !== "managed retry") ||
        lowSpace ||
        mode === "full vacuum"
      )
        sql(db, (d) =>
          d.exec(
            "PRAGMA auto_vacuum=" +
              (mode === "full vacuum" ? "FULL" : "NONE") +
              "; VACUUM",
          ),
        );
      if (mode === "failed request") await mkdir(marker);
      const listener = net.createServer().listen(0, "127.0.0.1");
      await once(listener, "listening");
      const port = listener.address().port;
      await new Promise((r) => listener.close(r));
      const env = {
        ...process.env,
        HOME: base,
        T3CODE_HOME: root,
        NO_COLOR: "1",
        DO_NOT_TRACK: "1",
        T3CODE_TELEMETRY_ENABLED: "false",
        T3CODE_CLI_PATH: binary,
      };
      if (lowSpace) {
        env.SQLITE_TMPDIR = "/dev/shm";
        sql(db, (d) =>
          d.exec(
            "CREATE TABLE large_live_table(x); INSERT INTO large_live_table VALUES (zeroblob(" +
              (mode === "shortfall same" ? 28 : 70) * 1024 * 1024 +
              "))",
          ),
        );
      }
      const args = ["serve", "--port", String(port), "--host", "127.0.0.1"];
      if (dev) {
        delete env.T3CODE_HOME;
        env.HOME = root;
        env.VITE_DEV_SERVER_URL = "http://localhost:5199";
        await mkdir(path.join(root, ".t3"), { recursive: true });
        await cp(dir, path.join(root, ".t3/dev"), { recursive: true });
      } else args.push("--base-dir", root);
      if (managed || mode === "env without IPC")
        env.T3_SERVICE_LAUNCHER_CONTEXT = JSON.stringify({
          protocol: 4,
          childVersion: version,
        });
      if (mode === "manual desktop") args.push("--mode", "desktop");
      if (desktop) args.push("--bootstrap-fd", "3");
      const countGrants = () =>
        sql(
          db,
          (d) => d.prepare("SELECT COUNT(*) n FROM auth_pairing_links").get().n,
        );
      const initialGrants = managed ? countGrants() : 0;
      const child = spawn(binary, args, {
        cwd: root,
        env,
        stdio: [
          "ignore",
          "pipe",
          "pipe",
          managed ? "ipc" : desktop ? "pipe" : "ignore",
        ],
      });
      const exit = once(child, "exit");
      let out = "";
      for (const s of [child.stdout, child.stderr])
        s.on("data", (b) => (out = (out + b).slice(-12000)));
      const url = "http://127.0.0.1:" + port,
        client = { base: url, cookie };
      let held;
      try {
        if (desktop)
          child.stdio[3].end(
            JSON.stringify({
              mode: "desktop",
              noBrowser: true,
              port,
              t3Home: root,
              host: "127.0.0.1",
              desktopBootstrapToken: "fixture-seed",
              ...(mode === "desktop secret"
                ? { desktopBootstrapSecret: "rotate" }
                : {}),
              desktopReadinessSecret: "ready",
              tailscaleServeEnabled: false,
              tailscaleServePort: 443,
            }) + "\n",
          );
        const liveDir = dev ? path.join(root, ".t3", "dev") : dir;
        await deadline(
          (async () => {
            for (;;) {
              assert.equal(child.exitCode, null, mode + " " + out.slice(-600));
              try {
                const r = await fetch(url + "/.well-known/t3/environment");
                if (r.ok) break;
              } catch {}
              await delay(40);
            }
          })(),
          18000,
          mode + " startup",
        );
        const state = await deadline(
          (async () => {
            for (;;) {
              assert.equal(child.exitCode, null, mode);
              try {
                return JSON.parse(
                  await readFile(
                    path.join(liveDir, "server-runtime.json"),
                    "utf8",
                  ),
                );
              } catch (e) {
                if (e.code !== "ENOENT") throw e;
              }
              await delay(25);
            }
          })(),
          8000,
          "runtime record " + mode,
        );
        record(mode + " service flag", state.serviceManaged === true);
        if (mode === "managed automatic") {
          await until(
            () => out.includes("on this machine to connect a device."),
            "managed startup",
          );
          assert(!out.includes("/pair#token="));
          assert.equal(countGrants(), initialGrants);
          record(
            "managed startup pairing",
            out
              .match(
                /Run `[^`]+ pair` on this machine to connect a device\./,
              )?.[0]
              .replace("t3go pair", "t3 pair"),
          );
        }
        const proof = await fetch(
          url + "/.well-known/t3/desktop-readiness?challenge=check",
        );
        record(mode + " readiness", [proof.status, await proof.text()]);
        if (desktop) {
          assert.equal(
            await (
              await fetch(
                url + "/.well-known/t3/desktop-readiness?challenge=check",
              )
            ).text(),
            hmac("ready", "t3-desktop-readiness:check"),
          );
          const login = async (credential) => {
            const r = await fetch(url + "/api/auth/browser-session", {
              method: "POST",
              headers: { "content-type": "application/json" },
              body: JSON.stringify({ credential }),
            });
            return [r.status, r.headers.getSetCookie()[0]?.split(";")[0]];
          };
          if (mode === "desktop secret") {
            record(
              mode + " static seed rejected",
              (await login("fixture-seed"))[0],
            );
            client.cookie = (
              await login(
                hmac(
                  "rotate",
                  "t3-desktop-bootstrap:" + Math.floor(Date.now() / 43200000),
                ),
              )
            )[1];
          } else client.cookie = (await login("fixture-seed"))[1];
          assert(client.cookie);
        }
        if (!desktop) {
          const anon = await (await fetch(url + "/api/auth/session")).json();
          client.cookie =
            anon.auth.sessionCookieName + cookie.slice(cookie.indexOf("="));
        }
        const session = await (
          await fetch(url + "/api/auth/session", {
            headers: { cookie: client.cookie },
          })
        ).json();
        assert.equal(session.authenticated, true, mode + " test session");
        const ctl = await connect(client);
        try {
          const read = ctl.stream("server.getDatabaseStorage", {});
          await until(() => read.list.length > 0, "storage status");
          const status = read.list.at(-1);
          if (dev) {
            record("dev status", status);
            assert.equal(status, null);
          } else {
            assert(status);
            assert(
              Number.isSafeInteger(status.databaseBytes) &&
                status.databaseBytes > 0,
            );
            assert(
              Number.isSafeInteger(status.reclaimableBytes) &&
                status.reclaimableBytes >= 0,
            );
            const number = sql(
              db,
              (d) =>
                d.prepare("SELECT page_size FROM pragma_page_size").get()
                  .page_size,
            );
            assert.equal(status.databaseBytes % number, 0);
            record(mode + " status", {
              ...status,
              databaseBytes: "page aligned",
              reclaimableBytes: status.reclaimableBytes > 0,
              compactCommand: status.compactCommand.replace(binary, "<bin>"),
            });
            assert.equal(status.canReclaim, managed || desktop);
            assert.equal(status.reclaimFailure, previousFailure);
          }
          if (mode === "periodic") {
            sql(db, (d) =>
              d.exec(
                "CREATE TABLE fill(x);INSERT INTO fill VALUES(zeroblob(10000000));DELETE FROM fill",
              ),
            );
            const before = sql(
              db,
              (d) => d.prepare("PRAGMA freelist_count").get().freelist_count,
            );
            const numberOfBytes = sql(
              db,
              (d) => d.prepare("PRAGMA page_size").get().page_size,
            );
            await deadline(
              (async () => {
                while (
                  !read.list
                    .slice(1)
                    .some(
                      (s) =>
                        s?.reclaimableBytes === (before - 1024) * numberOfBytes,
                    )
                )
                  await delay(100);
              })(),
              85000,
              "minute pass",
            );
            const after = sql(
              db,
              (d) => d.prepare("PRAGMA freelist_count").get().freelist_count,
            );
            assert.equal(before - after, 1024);
            record("minute pass pages", before - after);
          }
          if (mode === "manual") {
            const scopes = sql(
              db,
              (d) =>
                d
                  .prepare(
                    "SELECT scopes FROM auth_sessions WHERE revoked_at IS NULL LIMIT 1",
                  )
                  .get().scopes,
            );
            sql(db, (d) =>
              d
                .prepare("UPDATE auth_sessions SET scopes=?")
                .run('["filesystem:read"]'),
            );
            for (const tag of [
              "server.getDatabaseStorage",
              "server.reclaimDatabaseSpace",
            ])
              record(tag + " permission", await firstFrame(client, tag, {}));
            sql(db, (d) =>
              d.prepare("UPDATE auth_sessions SET scopes=?").run(scopes),
            );
          }
          if (mode === "managed locked") {
            held = new DatabaseSync(db);
            held.prepare("SELECT count(*) FROM sqlite_master").get();
          }
          const reply = await ctl.call("server.reclaimDatabaseSpace", {});
          if (reply._tag === "Fail" || reply._tag === "Failure") {
            const normalized = JSON.parse(
              JSON.stringify(reply).replaceAll(
                JSON.stringify(binary).slice(1, -1),
                "<bin>",
              ),
            );
            if (dev)
              normalized.cause = JSON.parse(
                JSON.stringify(normalized.cause).replaceAll(
                  "t3go doctor",
                  "t3 doctor",
                ),
              );
            record(mode + " reclaim error", normalized);
            if (lowSpace) {
              assert(JSON.stringify(reply).includes("Reclaiming needs "));
              assert(await missing(marker));
            }
            if (mode === "failed request") {
              assert(await missing(failed));
              await rm(marker, { recursive: true });
            }
          } else {
            assert(
              repair && mode !== "failed request",
              mode + JSON.stringify(reply),
            );
            record(mode + " accepted", reply);
            assert(
              Math.abs(Date.now() - Number(await readFile(marker, "utf8"))) <
                3000,
            );
            await deadline(exit, 22000, "managed shutdown " + mode);
            assert(await missing(marker));
            if (held) {
              const reason = await readFile(failed, "utf8");
              record(mode + " failure persisted", reason);
              assert(reason.includes("kept the database open"));
            } else {
              assert(await missing(failed));
              record(
                mode + " repaired mode",
                sql(
                  db,
                  (d) => d.prepare("PRAGMA auto_vacuum").get().auto_vacuum,
                ),
              );
            }
          }
        } finally {
          ctl.close();
        }
      } catch (error) {
        throw Error(path.basename(binary) + " " + mode, { cause: error });
      } finally {
        held?.close();
        if (child.exitCode === null && child.signalCode === null) {
          if (managed && child.connected) child.send({ type: "stop" });
          else child.kill();
          try {
            await deadline(exit, 15000, "stop " + mode);
          } finally {
            if (child.exitCode === null && child.signalCode === null)
              child.kill("SIGKILL");
          }
        }
        if (mode === "shortfall same")
          await rm(root, { recursive: true, force: true });
      }
    }
  }
  console.log(
    results.size +
      " matching storage, authorization, supervisor and shutdown repair observations",
  );
} finally {
  await rm(base, { recursive: true, force: true });
}
