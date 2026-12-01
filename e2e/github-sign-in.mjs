// Exercise the official device flow with a local GitHub HTTP socket and synthetic credentials.
import assert from "node:assert/strict";
import { once } from "node:events";
import {
  chmod,
  mkdtemp,
  mkdir,
  realpath,
  readFile,
  rm,
  writeFile,
} from "node:fs/promises";
import http from "node:http";
import { connect, firstFrame, withServer, until } from "./server-fixture.mjs";

async function exercise(binary) {
  const root = await realpath(await mkdtemp("/tmp/t3-signin-")),
    base = root + "/base";
  await mkdir(base);
  const env = {
    PATH: root + ":/bin:/usr/bin",
    GH_CONFIG_DIR: root,
    SHELL: root + "/shell",
    GH_TOKEN: "fixture-env",
    GITHUB_TOKEN: "",
    T3CODE_FEATURE_FLAGS: "github_app_client_id=fixture-client",
  };
  const seen = {},
    requests = [];
  let code = 0,
    mode = "pending",
    tokens = 0,
    refreshed = 0,
    refreshGate;
  const server = http.createServer(async (req, res) => {
    let raw = "";
    for await (const data of req) raw += data;
    const form = Object.fromEntries(new URLSearchParams(raw));
    requests.push([
      req.method,
      req.headers.host,
      req.url,
      form,
      req.headers.authorization,
    ]);
    let reply;
    if (req.url === "/login/device/code") {
      assert.equal(form.client_id, "fixture-client");
      if (mode === "hang") return;
      if (mode === "drop") {
        req.socket.destroy();
        return;
      }
      if (mode === "unavailable") res.statusCode = 503;
      if (mode === "invalid-json") {
        res.end("!");
        return;
      }
      reply =
        mode === "wrong-type"
          ? { device_code: 42 }
          : mode === "bad-json-shape"
            ? { expires_in: null }
            : mode === "missing"
              ? { error_description: "mock provider refused" }
              : {
                  device_code: "device-" + ++code,
                  user_code: "CODE-" + code,
                  verification_uri: "https://github.com/login/device",
                  expires_in: mode === "expiry" ? 0 : 180,
                  interval: 0.05,
                };
    } else if (req.url === "/login/oauth/access_token") {
      if (form.grant_type === "refresh_token") {
        refreshed++;
        if (mode === "refresh-blocked") await refreshGate.promise;
        if (mode === "refresh-failed") res.statusCode = 500;
        reply =
          mode === "refresh-revoked"
            ? { error: "bad_refresh_token" }
            : {
                access_token: "fixture-refreshed-" + refreshed,
                refresh_token: "fixture-rotated",
                expires_in: 3600,
              };
      } else {
        assert.equal(
          form.grant_type,
          "urn:ietf:params:oauth:grant-type:device_code",
        );
        switch (mode) {
          case "poll-drop":
            mode = "denied";
            req.socket.destroy();
            return;
          case "success":
            reply = {
              access_token: "fixture-app",
              refresh_token: "fixture-refresh",
              expires_in: 3600,
            };
            tokens++;
            break;
          case "denied":
            reply = { error: "access_denied" };
            break;
          case "slow":
            reply = { error: "slow_down", interval: 0.05 };
            mode = "denied";
            break;
          case "expired":
            reply = { error: "expired_token" };
            break;
          case "refused":
            reply = { error: "other", error_description: "mock reason" };
            break;
          default:
            reply = { error: "authorization_pending" };
        }
      }
    } else if (req.url === "/user") {
      if (mode === "reject-viewer") res.statusCode = 401;
      reply =
        mode === "no-viewer" ? { id: 17 } : { login: "fixture-user", id: 17 };
    } else {
      res.statusCode = 404;
      reply = {};
    }
    res.setHeader("Content-Type", "application/json");
    res.end(JSON.stringify(reply));
  });
  await writeFile(
    root + "/gh",
    '#!/bin/sh\ncase "$*" in\n "config get http_unix_socket"*) echo "' +
      root +
      '/gh.sock";;\n "--version") echo "fixture gh";;\n *) exit 1;;\nesac\n',
    { mode: 0o755 },
  );
  await writeFile(
    root + "/shell",
    '#!/bin/sh\necho __T3CODE_ENV_PATH_START__; echo "' +
      env.PATH +
      '"; echo __T3CODE_ENV_PATH_END__\n',
    { mode: 0o755 },
  );
  server.listen(root + "/gh.sock");
  await once(server, "listening");
  const input = { provider: "github", host: " GITHUB.COM " };
  const slot =
    base +
    "/userdata/secrets/source-control-" +
    ["github", "signIns", "github.com"]
      .map((v) => Buffer.from(v).toString("base64url"))
      .join("-") +
    ".bin";
  const readSession = async () => JSON.parse(await readFile(slot, "utf8"));
  const visible = (r) =>
    r._tag === "Success" ? r.value.sourceControlHosts : r;
  try {
    await withServer(
      binary,
      base,
      async (db, get, session) => {
        const c = await connect(session);
        const call = (what, arg = input) =>
          c.call("sourceControl.signIn" + what, arg, 22000);
        const start = async (name) => {
          const before = Date.now(),
            r = await call("Start");
          assert.equal(r._tag, "Success", JSON.stringify(r));
          assert(r.value.expiresAt >= before - 10);
          const { expiresAt, ...prompt } = r.value;
          assert(
            Math.abs(expiresAt - before - (mode === "expiry" ? 0 : 180000)) <
              2000,
          );
          seen[name] = prompt;
        };
        try {
          for (const [name, which, arg] of [
            ["missingHost", "Start", { provider: "github" }],
            ["blankHost", "Wait", { provider: "github", host: " " }],
            ["invalidKind", "Cancel", { provider: "GitHub", host: "a" }],
            ["longKind", "Start", { provider: "a".repeat(65), host: "a" }],
            ["otherDriver", "Wait", { provider: "custom", host: " Site " }],
            ["initial", "Wait", input],
            ["idleCancel", "Cancel", input],
            [
              "enterprise",
              "Start",
              { provider: "github", host: " Enterprise.Invalid " },
            ],
          ])
            seen[name] = await call(which, arg);
          for (const kind of [
            "missing",
            "unavailable",
            "bad-json-shape",
            "invalid-json",
            "wrong-type",
            "drop",
            "hang",
          ]) {
            mode = kind;
            seen[kind] = await call("Start");
          }
          for (const kind of [
            "expiry",
            "expired",
            "denied",
            "slow",
            "poll-drop",
            "refused",
          ]) {
            mode = kind;
            await start(kind + "Start");
            seen[kind] = await call("Wait");
          }
          mode = "success";
          await chmod(base + "/userdata/secrets", 0o500);
          try {
            await start("diskFailureStart");
            const r = await call("Wait");
            assert.equal(r._tag, "Failure");
            seen.diskFailure = JSON.parse(
              JSON.stringify(r)
                .replaceAll(root, "<root>")
                .replace(/\.bin\.[0-9a-f-]{36}\.tmp/g, ".bin.<uuid>.tmp"),
            );
          } finally {
            await chmod(base + "/userdata/secrets", 0o700);
          }
          tokens = 0;
          mode = "pending";
          await start("toCancel");
          const interrupted = c.stream("sourceControl.signInWait", input);
          interrupted.stop();
          await until(() => interrupted.exit(), "wait interrupted");
          seen.interrupt = interrupted.exit().cause[0]._tag;
          const wait = call("Wait");
          seen.cancel = await call("Cancel");
          seen.cancelled = await wait;
          seen.afterCancel = await call("Wait");
          mode = "pending";
          await start("first");
          const replaced = call("Wait");
          await start("second");
          seen.replaced = await replaced;
          mode = "success";
          seen.success = await call("Wait");
          seen.repeatWait = await call("Wait");
          assert.equal(seen.success.value.account, "fixture-user");
          assert.equal(tokens, 1);
          mode = "no-viewer";
          seen.noViewer = await call("Wait");
          mode = "success";
          seen.masked = visible(await c.call("server.getSettings", {}));
          const saved = await readSession();
          assert(saved.accessTokenExpiresAt > Date.now() + 3500e3);
          seen.stored = { ...saved, accessTokenExpiresAt: "future" };
          const before = await c.call(
            "server.discoverSourceControl",
            {},
            20000,
          );
          seen.discovery = before.value.sourceControlProviders.find(
            (p) => p.kind === "github",
          ).auth;
          seen.lastAuth = requests.filter((v) => v[2] === "/user").at(-1)[4];
          const set = async (fields) =>
            c.call("server.updateSettings", {
              patch: { sourceControlHosts: { github: fields } },
            });
          await set({ tokens: { "github.com": "fixture-manual" } });
          await c.call("server.discoverSourceControl", {}, 20000);
          seen.manualPrecedence = requests
            .filter((v) => v[2] === "/user")
            .at(-1)[4];
          await call("Wait");
          seen.waitAsApp = requests.filter((v) => v[2] === "/user").at(-1)[4];
          await set({ tokens: { "github.com": "" } });
          const origin = await connect(session);
          mode = "pending";
          const another = await origin.call("sourceControl.signInStart", input);
          assert.equal(another._tag, "Success");
          origin.close();
          mode = "success";
          seen.afterDisconnect = await call("Wait");
          assert.equal(tokens, 2);
        } finally {
          c.close();
        }
      },
      env,
    );
    const saved = await readSession();
    saved.accessTokenExpiresAt = 1;
    await writeFile(slot, JSON.stringify(saved));
    await withServer(
      binary,
      base,
      async (db, get, session) => {
        const c = await connect(session);
        try {
          seen.restartWait = await c.call("sourceControl.signInWait", input);
          const r = await c.call("server.discoverSourceControl", {}, 20000);
          seen.refresh = r.value.sourceControlProviders.find(
            (p) => p.kind === "github",
          ).auth;
          assert.equal(refreshed, 1);
          seen.rotated = (await readSession()).refreshToken;
          seen.rotatedAuth = requests.filter((v) => v[2] === "/user").at(-1)[4];
          const read = async () => {
            const res = await c.call("server.discoverSourceControl", {}, 20000);
            return res.value.sourceControlProviders.find(
              (p) => p.kind === "github",
            ).auth;
          };
          const save = async (value) => {
            const result = await c.call("server.updateSettings", {
              patch: {
                sourceControlHosts: {
                  github: {
                    signIns:
                      value === null
                        ? {}
                        : { "github.com": JSON.stringify(value) },
                  },
                },
              },
            });
            assert.equal(result._tag, "Success");
          };
          const stored = await readSession();
          mode = "reject-viewer";
          seen.refused = await read();
          mode = "success";
          const before = refreshed;
          seen.afterRefusal = await Promise.all([read(), read(), read()]);
          assert.equal(refreshed - before, 1);
          const sample = {
            ...stored,
            accessToken: "earlier",
            accessTokenExpiresAt: Date.now() + 55000,
          };
          mode = "refresh-failed";
          await save(sample);
          seen.earlyFallback = await read();
          seen.earlyAuth = requests.filter((v) => v[2] === "/user").at(-1)[4];
          await save({ ...sample, accessTokenExpiresAt: 1 });
          seen.expiredFailure = await read();
          mode = "refresh-revoked";
          seen.revoked = await read();
          seen.afterRevoked = visible(await c.call("server.getSettings", {}));
          for (const change of ["signedOut", "signedInAgain"]) {
            mode = "refresh-blocked";
            refreshGate = Promise.withResolvers();
            await save({ ...sample, accessTokenExpiresAt: 1 });
            const before = refreshed;
            const task = read();
            await until(() => refreshed > before, "refresh reached mock");
            await save(
              change === "signedOut"
                ? null
                : {
                    ...sample,
                    accessToken: "replacement",
                    accessTokenExpiresAt: null,
                  },
            );
            if (change === "signedInAgain")
              seen.readWhileOldRefresh = await read();
            refreshGate.resolve();
            seen[change] = await task;
            seen[change + "Auth"] = requests
              .filter((v) => v[2] === "/user")
              .at(-1)[4];
            seen[change + "Settings"] = visible(
              await c.call("server.getSettings", {}),
            );
          }
          db.prepare("UPDATE auth_sessions SET scopes='[]'").run();
          seen.deniedScope = await firstFrame(
            session,
            "sourceControl.signInStart",
            input,
          );
        } finally {
          c.close();
        }
      },
      env,
    );
    await withServer(
      binary,
      base,
      async (db, get, session) => {
        seen.off = await firstFrame(
          session,
          "sourceControl.signInStart",
          input,
        );
      },
      { ...env, T3CODE_FEATURE_FLAGS: "" },
    );
    return seen;
  } finally {
    await new Promise((done) => server.close(done));
    await rm(root, { recursive: true, force: true });
  }
}
const [upstream, go] = process.argv.slice(2);
const reference = await exercise(upstream);
const native = await exercise(go);
for (const key of Object.keys(reference))
  assert.deepEqual(native[key], reference[key], key);
console.log(Object.keys(reference).length + " sign-in observations matched");
