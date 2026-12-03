// Compare the public installation and star RPCs against an isolated GitHub API socket.
import assert from "node:assert/strict";
import { once } from "node:events";
import { mkdtemp, mkdir, realpath, rm, writeFile } from "node:fs/promises";
import http from "node:http";
import { setTimeout as delay } from "node:timers/promises";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

async function bounded(promise) {
  let timer;
  try {
    return await Promise.race([
      promise,
      new Promise((_, reject) => {
        timer = setTimeout(
          () => reject(new Error("mock GitHub request timed out")),
          10000,
        );
      }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}

async function exercise(binary) {
  const root = await realpath(await mkdtemp("/tmp/t3-app-access-")),
    base = root + "/base";
  await mkdir(base);
  const env = {
    PATH: root,
    SHELL: root + "/shell",
    GH_CONFIG_DIR: root,
    GH_TOKEN: "personal",
    GITHUB_TOKEN: "",
    GH_ENTERPRISE_TOKEN: "",
    GITHUB_ENTERPRISE_TOKEN: "",
    T3CODE_FEATURE_FLAGS: "github_app_client_id=mock",
  };
  const appToken = {
    accessToken: "app",
    accessTokenExpiresAt: null,
    refreshToken: null,
    refreshTokenExpiresAt: null,
  };
  const seen = {},
    log = [];
  let mode = "normal",
    starStatus = 204,
    starMessage = "",
    block,
    entered,
    oauth = 0,
    headers = {};
  const mk = (id, kind, login) => ({
    id,
    repository_selection: kind,
    account: login === null ? null : { login },
  });
  const service = http.createServer(async (req, res) => {
    const url = new URL(req.url, "http://fixture"),
      page = Number(url.searchParams.get("page"));
    for (const [k, v] of Object.entries(headers)) res.setHeader(k, v);
    const token = req.headers.authorization;
    log.push([req.method, req.headers.host, req.url, token ?? null]);
    let reply = {};
    if (url.pathname === "/login/device/code")
      reply = {
        device_code: "synthetic",
        user_code: "ABC",
        verification_uri: "https://github.com/login/device",
        expires_in: 120,
        interval: 0.05,
      };
    else if (url.pathname === "/login/oauth/access_token") {
      oauth++;
      reply = { access_token: "app" };
    } else if (url.pathname === "/user") reply = { login: "mock", id: 1 };
    else if (url.pathname.startsWith("/user/starred/")) {
      if (mode === "fallback" && token === "Bearer personal")
        res.statusCode = 204;
      else res.statusCode = starStatus;
      reply = { message: starMessage };
    } else if (url.pathname === "/user/installations") {
      if (mode === "block") {
        entered.resolve();
        await block.promise;
      }
      if (mode === "hang") {
        entered.resolve();
        await once(res, "close");
        block.resolve();
        return;
      }
      if (mode === "failure") {
        res.statusCode = 503;
      } else if (mode === "bad")
        reply = { installations: [{ id: 3, repository_selection: "all" }] };
      else if (mode === "tenRepos" || mode === "badRepo")
        reply = { installations: [mk(2, "selected", "Select")] };
      else if (mode === "tenInstalls")
        reply = {
          installations: Array.from({ length: 100 }, (_, i) =>
            mk(i, "all", "owner" + page + "-" + i),
          ),
        };
      else
        reply = {
          installations:
            page === 1
              ? [
                  mk(1, "all", "WHOLE"),
                  mk(2, "selected", "Select"),
                  ...Array.from({ length: 98 }, (_, i) =>
                    mk(i, "selected", null),
                  ),
                ]
              : [mk(3, "all", "Later")],
        };
    } else if (url.pathname === "/user/installations/2/repositories") {
      if (mode === "badRepo") reply = { repositories: [{ full_name: 3 }] };
      else
        reply = {
          repositories:
            mode === "tenRepos" || page === 1
              ? Array.from({ length: 100 }, (_, i) => ({
                  full_name: "SELECT/r" + page + "-" + i,
                }))
              : [{ full_name: "Select/Exact" }],
        };
    } else res.statusCode = 404;
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify(reply));
  });
  await writeFile(
    root + "/gh",
    '#!/bin/sh\ncase "$*" in\n "config get http_unix_socket"*) echo "' +
      root +
      '/gh.sock";;\n *) exit 1;;\nesac\n',
    { mode: 0o755 },
  );
  await writeFile(
    root + "/shell",
    '#!/bin/sh\necho __T3CODE_ENV_PATH_START__; echo "' +
      root +
      '"; echo __T3CODE_ENV_PATH_END__\n',
    { mode: 0o755 },
  );
  service.listen(root + "/gh.sock");
  await once(service, "listening");
  const p = {
    provider: "github",
    host: " GITHUB.COM ",
    repository: "owner/repo",
  };
  try {
    await withServer(
      binary,
      base,
      async (db, _get, session) => {
        const c = await connect(session);
        const call = (method, patch = {}) =>
          c.call("sourceControl." + method, { ...p, ...patch });
        const access = (repository, patch = {}) =>
          call("appAccess", { repository, ...patch });
        const validate = async (name, key, work) => {
          const offset = log.length;
          const answer = await work();
          seen[name] = { answer, calls: log.slice(offset) };
          if (key !== null) assert.deepEqual(answer.value, key, name);
        };
        const purge = async () => {
          for (let i = 0; i < 8; i++)
            await access("a/b", { host: i + ".invalid" });
        };
        const save = async (fields) =>
          assert.equal(
            (
              await c.call("server.updateSettings", {
                patch: { sourceControlHosts: { github: fields } },
              })
            )._tag,
            "Success",
          );
        try {
          await validate("signedOut", { status: "signed-out" }, () =>
            access("test/repo"),
          );
          await save({
            signIns: { "github.com": JSON.stringify(appToken) },
            tokens: { "github.com": "manual" },
          });
          await validate("stillCached", { status: "signed-out" }, () =>
            access("test/repo"),
          );
          await purge();
          for (const [key, repo, state] of [
            ["all", "Whole/Whatever", "covered"],
            ["select", "  SSH://git@Github.com:SELECT/Exact.git/  ", "covered"],
            ["notSelected", "Select/Unknown", "not-covered"],
            ["earlierPage", "select/r1-99", "covered"],
            ["laterInstall", "LATER/repo", "covered"],
            ["nameOnly", "WHOLE", "covered"],
            ["doubleSuffix", "Select/Exact.git.git/", "not-covered"],
          ])
            await validate(key, { status: state }, () => access(repo));
          assert.deepEqual(
            seen.all.calls.map((a) => a[3]),
            Array(4).fill("Bearer app"),
          );
          await validate("otherProvider", { status: "signed-out" }, () =>
            access("a/b", { provider: "custom" }),
          );
          await validate("otherHost", { status: "signed-out" }, () =>
            access("a/b", { host: "e.invalid" }),
          );
          for (const [label, rep, expected] of [
            ["tenRepos", "Select/unlisted", "covered"],
            ["tenInstalls", "owner10-9/unlisted", "covered"],
            ["bad", "nobody/new", "covered"],
            ["badRepo", "nobody/new", "covered"],
          ]) {
            mode = label;
            await purge();
            await validate(label, { status: expected }, () => access(rep));
          }
          mode = "block";
          await purge();
          block = Promise.withResolvers();
          entered = Promise.withResolvers();
          const waiting = c.stream("sourceControl.appAccess", p);
          await bounded(entered.promise);
          const other = access("Select/Exact");
          await delay(50);
          waiting.stop();
          await until(() => waiting.exit(), "cancel first waiter");
          seen.cancelWaiter = waiting.exit().cause[0]._tag;
          block.resolve();
          seen.sharedWaiter = await other;
          mode = "hang";
          await purge();
          entered = Promise.withResolvers();
          block = Promise.withResolvers();
          const abort = c.stream("sourceControl.appAccess", p);
          await bounded(entered.promise);
          abort.stop();
          await until(() => abort.exit(), "cancel last waiter");
          await bounded(block.promise);
          mode = "normal";
          await validate("afterCancel", { status: "not-covered" }, () =>
            access("absent/repo"),
          );
          await save({ hosts: { "github.com": { enabled: false } } });
          await purge();
          await validate("disabledPersonalHost", { status: "covered" }, () =>
            access("whole/test"),
          );
          await validate("disabledStar", false, () => call("star"));
          await save({ hosts: {} });
          for (const [label, method, repository, status, want] of [
            ["readStar", "starred", "org/repo", 204, true],
            ["writeStar", "star", "org/repo", 204, true],
            ["otherSuccess", "star", "org/repo", 200, false],
            ["escaped", "starred", "fo!o/\u7a7a \u683c#?+&'%()", 204, true],
            ["dot", "star", "org/..", 204, false],
            ["dots", "starred", "./repo", 204, false],
            ["slashes", "star", "a/b/c", 204, false],
            ["emptySegment", "star", "a/", 204, false],
            ["missingSlash", "starred", "name", 204, false],
          ]) {
            starStatus = status;
            await validate(label, want, () => call(method, { repository }));
          }
          await validate("unsupportedStar", false, () =>
            call("star", { provider: "custom" }),
          );
          await save({ tokens: { "github.com": "" } });
          mode = "fallback";
          for (const [label, status, msg, want] of [
            ["appOK", 204, "", true],
            ["missingRetry", 404, "", true],
            [
              "forbiddenRetry",
              403,
              "Resource not accessible by integration",
              true,
            ],
            ["otherForbidden", 403, "Forbidden", false],
            ["appUnauthorized", 401, "Unauthorized", false],
          ]) {
            starStatus = status;
            starMessage = msg;
            await validate(label, want, () => call("starred"));
          }
          // Signing in keeps the previous installation list until the client reads its new account.
          mode = "normal";
          await save({ signIns: {} });
          await purge();
          await validate("clear", { status: "signed-out" }, () =>
            access("whole/test"),
          );
          assert.equal((await call("signInStart"))._tag, "Success");
          await until(() => oauth, "device flow completed");
          await validate("beforeViewer", { status: "signed-out" }, () =>
            access("whole/test"),
          );
          assert.equal((await call("signInWait"))._tag, "Success");
          await validate("afterViewer", { status: "covered" }, () =>
            access("whole/test"),
          );
          await purge();
          mode = "failure";
          await validate("failedOpen", { status: "covered" }, () =>
            access("absent/repo"),
          );
          mode = "normal";
          await validate("failureCached", { status: "covered" }, () =>
            access("absent/repo"),
          );
          const retry = Date.now();
          await delay(30200);
          await validate("failureExpired", { status: "not-covered" }, () =>
            access("absent/repo"),
          );
          assert(Date.now() - retry >= 30000);
          mode = "bad";
          await validate("successCached", { status: "not-covered" }, () =>
            access("absent/repo"),
          );
          await delay(120200);
          await validate("successExpired", { status: "covered" }, () =>
            access("absent/repo"),
          );
          mode = "normal";
          starStatus = 204;
          await save({ tokens: { "github.com": "manual" } });
          let reset = Math.ceil(Date.now() / 1000) + 4;
          const quota = (remaining, when = reset) => ({
            "x-ratelimit-resource": "core",
            "x-ratelimit-limit": "100",
            "x-ratelimit-remaining": String(remaining),
            "x-ratelimit-reset": String(when),
          });
          headers = quota(8);
          await validate("enterReserve", true, () => call("starred"));
          await validate("holdStarred", false, () => call("starred"));
          await validate("holdStar", false, () => call("star"));
          await purge();
          headers = quota(100, reset - 1);
          await validate("reserveForInstalls", { status: "covered" }, () =>
            access("whole/test"),
          );
          await validate("olderBalanceIgnored", false, () => call("starred"));
          await purge();
          headers = quota(0);
          await validate(
            "quotaExhaustedDuringPaging",
            { status: "covered" },
            () => access("unlisted/test"),
          );
          await purge();
          await validate("noBalance", { status: "covered" }, () =>
            access("unlisted/test"),
          );
          headers = {};
          await delay(Math.max(0, reset * 1000 - Date.now() + 100));
          await validate("balanceRestored", true, () => call("starred"));
          starStatus = 429;
          headers = { "retry-after": "2" };
          await validate("rateLimited", false, () => call("star"));
          headers = {};
          starStatus = 204;
          await validate("cooldown", false, () => call("starred"));
          await purge();
          await validate("allowPaused", { status: "not-covered" }, () =>
            access("unlisted/test"),
          );
          await validate("pauseSurvivesInteractiveRead", false, () =>
            call("starred"),
          );
          await delay(2150);
          await validate("retryAfter", true, () => call("star"));
          for (const method of ["appAccess", "starred", "star"]) {
            await validate("blank" + method, null, () =>
              call(method, { repository: "  " }),
            );
          }
          db.prepare("UPDATE auth_sessions SET scopes='[]'").run();
          for (const method of ["appAccess", "starred", "star"])
            seen["denied" + method] = await firstFrame(
              session,
              "sourceControl." + method,
              p,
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
      async (_db, _get, session) => {
        seen.featureOff = await firstFrame(
          session,
          "sourceControl.appAccess",
          p,
        );
      },
      { ...env, T3CODE_FEATURE_FLAGS: "" },
    );
    return seen;
  } finally {
    service.closeAllConnections();
    await new Promise((done) => service.close(done));
    await rm(root, { recursive: true, force: true });
  }
}
const [official, native] = process.argv.slice(2);
const [reference, current] = await Promise.all([
  exercise(official),
  exercise(native),
]);
for (const name of Object.keys(reference))
  assert.deepEqual(current[name], reference[name], name);
console.log(
  Object.keys(reference).length +
    " GitHub repository access and star comparisons passed",
);
