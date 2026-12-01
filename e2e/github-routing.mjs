// Compare the PR router and its credential-bound identity reads through paired sockets.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import {
  mkdtemp,
  mkdir,
  realpath,
  readFile,
  readdir,
  rename,
  rm,
  writeFile,
} from "node:fs/promises";
import { setTimeout as delay } from "node:timers/promises";
import http from "node:http";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

async function exercise(binary, official) {
  const dir = await realpath(await mkdtemp("/tmp/t3-route-"));
  const paths = [],
    seen = {};
  const base = dir + "/base",
    repo = dir + "/repo",
    scratch = dir + "/scratch";
  const host = "github.com",
    enterprise = "github.enterprise.invalid";
  const env = {
    PATH: dir + ":/usr/bin:/bin",
    GH_CONFIG_DIR: dir,
    GH_TOKEN: "first-test",
    GITHUB_TOKEN: "",
    GH_ENTERPRISE_TOKEN: "second-test",
    GH_HOST: enterprise,
    GITHUB_ENTERPRISE_TOKEN: "",
    GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_ALLOW_PROTOCOL: "file",
    GH_REPO: "",
  };
  let mode = "okay";
  let switching;
  const api = http.createServer(async (req, res) => {
    let raw = "";
    for await (const c of req) raw += c;
    paths.push([
      req.method,
      req.headers.host,
      req.url,
      req.headers.authorization,
      raw && JSON.parse(raw),
    ]);
    res.setHeader("Content-Type", "application/json");
    if (req.headers.authorization === "Bearer switch-old") {
      await switching.promise;
      res.end(JSON.stringify({ id: 42, login: "Previous" }));
      return;
    }
    if (req.headers.authorization === "Bearer switch-new") {
      res.end(JSON.stringify({ id: 43, login: "New" }));
      return;
    }
    if (mode === "hold" && req.headers.authorization === "Bearer held-test") {
      await once(res, "close");
      return;
    }
    if (mode === "badjson") {
      res.end("invalid");
      return;
    }
    if (mode === "fallback-invalid" && req.method === "POST") {
      res.end(JSON.stringify({ data: { viewer: null } }));
      return;
    }
    if (mode.startsWith("fallback") && req.method === "GET")
      res.statusCode = 403;
    if (/^\d+$/.test(mode)) res.statusCode = Number(mode);
    res.end(
      JSON.stringify(
        req.method === "POST"
          ? { data: { viewer: { login: "other", databaseId: 35 } } }
          : mode === "invalid"
            ? { id: 0, login: " " }
            : { id: 18, login: "Alice" },
      ),
    );
  });
  try {
    await Promise.all([base, repo, scratch, dir + "/ent"].map((p) => mkdir(p)));
    for (const [root, remote] of [
      [repo, host],
      [dir + "/ent", enterprise],
    ]) {
      for (const args of [
        ["init", "-q"],
        ["remote", "add", "origin", "https://" + remote + "/Org/Repo.git"],
      ])
        execFileSync("git", ["-C", root, ...args], {
          env: { ...process.env, ...env },
        });
    }
    await writeFile(
      dir + "/gh",
      '#!/bin/sh\nif [ "$1 $2" = "config get" ]; then echo "' +
        dir +
        '/socket"; else exit 1; fi\n',
      { mode: 0o755 },
    );
    api.listen(dir + "/socket");
    await once(api, "listening");
    const ref = { projectId: "local", repository: "Org/Repo", number: 1 };
    await withServer(
      binary,
      base,
      async (db, get, auth) => {
        const c = await connect(auth);
        const route = (p = {}) =>
          c.call("pullRequests.routing", { ...ref, ...p });
        const identity = (val) =>
          c.call("pullRequests.routingIdentity", { host: val });
        let generation = 20;
        const token = async (value) => {
          // Rotate an existing release-format settings file without using the settings editor.
          const state = path.join(base, "userdata");
          const slot = ["github", "tokens", host]
            .map((x) => Buffer.from(x).toString("base64url"))
            .join("-");
          const file = path.join(
            state,
            "secrets",
            "source-control-" + slot + ".bin",
          );
          await writeFile(file + ".new", value, { mode: 0o600 });
          await rename(file + ".new", file);
          const settings = {
            sidebarAutoSettleAfterDays: ++generation,
            sourceControlHosts: { github: { tokens: { [host]: "••••••" } } },
          };
          const config = path.join(state, "settings.json");
          await writeFile(config + ".new", JSON.stringify(settings));
          await rename(config + ".new", config);
          for (let i = 0; i < 100; i++) {
            const { value: current } = await c.call("server.getSettings", {});
            if (current?.sidebarAutoSettleAfterDays === generation) return;
            await delay(50);
          }
          throw Error("Settings did not reload");
        };
        try {
          seen.empty = await identity(host);
          seen.noProject = await route({ host });
          for (const [id, root] of [
            ["plain", scratch],
            ["local", repo],
            ["enterprise", dir + "/ent"],
          ]) {
            const result = await c.call("projects.mutate", {
              type: "project.create",
              projectId: id,
              commandId: id,
              title: id,
              workspaceRoot: root,
            });
            assert.equal(result._tag, "Success", JSON.stringify(result));
            if (id === "plain") {
              seen.noHost = await route({ projectId: id });
              seen.publicFallback = await route({ projectId: id, host });
              seen.hostWithoutCheckout = await identity(host);
            }
          }
          seen.own = await route({
            repository: "ORG/repo",
            expectedAccountId: "ignored-by-route",
          });
          seen.byHost = await identity("GITHUB.COM");
          seen.mismatch = await route({ repository: "elsewhere/change" });
          seen.crossProject = await route({ projectId: "plain", host });
          seen.crossRepository = await route({
            projectId: "missing",
            host,
            repository: "elsewhere/change",
          });
          seen.unknown = await route({ host: "unconfigured.invalid" });
          seen.malformed = await firstFrame(auth, "pullRequests.routing", {
            ...ref,
            number: -1,
          });
          seen.invalidHost = await firstFrame(
            auth,
            "pullRequests.routingIdentity",
            { host: "" },
          );
          mode = "fallback";
          seen.enterprise = await identity(enterprise);
          for (const sample of [
            "badjson",
            "invalid",
            "fallback-invalid",
            "401",
            "404",
            "500",
          ]) {
            mode = sample;
            await token("mode-" + sample);
            seen[sample] = await identity(host);
          }
          mode = "okay";
          seen.retry = await identity(host);
          await token("concurrent-test");
          const start = paths.length;
          const results = await Promise.all(
            Array.from({ length: 5 }, () => route()),
          );
          results.forEach((r) => assert.deepEqual(r, results[0]));
          assert.equal(paths.length - start, 1);
          seen.concurrent = results[0];
          await token("switch-old");
          switching = Promise.withResolvers();
          const oldAccount = route();
          try {
            await until(
              () => paths.at(-1)?.[3] === "Bearer switch-old",
              "previous account lookup",
            );
            const saved = await c.call("server.updateSettings", {
              patch: {
                sourceControlHosts: {
                  github: { tokens: { [host]: "switch-new" } },
                },
              },
            });
            assert.equal(saved._tag, "Success");
            assert.equal(
              saved.value.sourceControlHosts.github.tokens[host],
              "••••••",
            );
            seen.newAccount = await route();
            assert.equal(seen.newAccount.value.accountId, "43");
          } finally {
            switching.resolve();
          }
          seen.oldAccount = await oldAccount;
          assert.equal(seen.oldAccount.value.accountId, "42");
          seen.stillNew = await route();
          assert.deepEqual(seen.stillNew, seen.newAccount);
          await token("held-test");
          mode = "hold";
          const held = c.stream("pullRequests.routing", ref);
          const pending = () => paths.at(-1)?.[3] === "Bearer held-test";
          await until(pending, "pending identity read");
          const other = await identity(enterprise);
          assert.equal(other._tag, "Success");
          held.stop();
          await until(() => held.exit(), "cancel identity read");
          seen.interrupt = held.exit().cause[0]._tag;
          mode = "okay";
          seen.afterCancel = await route();
          const saved = await c.call("server.updateSettings", {
            patch: {
              sourceControlHosts: {
                github: { tokens: { [host]: "go-saved" } },
              },
            },
          });
          assert.equal(saved._tag, "Success");
          db.prepare("UPDATE auth_sessions SET scopes='[]'").run();
          seen.denied = await firstFrame(auth, "pullRequests.routing", ref);
        } finally {
          c.close();
        }
      },
      env,
    );
    // Use the release itself to create the installation opened by the next server.
    await withServer(
      official,
      base,
      async (db, get, auth) => {
        seen.readByRelease = await firstFrame(
          auth,
          "pullRequests.routing",
          ref,
        );
        assert.equal(paths.at(-1)[3], "Bearer go-saved");
        const patch = {
          sourceControlHosts: {
            github: { tokens: { [host]: "release-saved" } },
          },
        };
        assert.equal(
          (await firstFrame(auth, "server.updateSettings", { patch }))._tag,
          "Success",
        );
        const dataDir = path.join(base, "userdata");
        const config = await readFile(
          path.join(dataDir, "settings.json"),
          "utf8",
        );
        assert(!config.includes("release-saved"));
        const files = await readdir(path.join(dataDir, "secrets"));
        assert(files.some((f) => f.startsWith("source-control-")));
      },
      env,
    );
    await withServer(
      binary,
      base,
      async (db, get, auth) => {
        seen.restart = await firstFrame(auth, "pullRequests.routing", ref);
        db.exec(
          "ALTER TABLE projection_projects RENAME TO test_hidden_projects",
        );
        try {
          seen.dbHostLookup = await firstFrame(
            auth,
            "pullRequests.routingIdentity",
            { host },
          );
          seen.dbProjectLookup = await firstFrame(
            auth,
            "pullRequests.routing",
            ref,
          );
        } finally {
          db.exec(
            "ALTER TABLE test_hidden_projects RENAME TO projection_projects",
          );
        }
      },
      env,
    );
    assert.equal(paths.at(-1)[3], "Bearer release-saved");
    seen.exchanges = paths;
    return JSON.parse(JSON.stringify(seen).replaceAll(dir, "<root>"));
  } finally {
    api.closeAllConnections();
    if (api.listening) await new Promise((resolve) => api.close(resolve));
    await rm(dir, { recursive: true, force: true });
  }
}
const [official, native] = process.argv.slice(2).map((p) => path.resolve(p));
const [expected, actual] = await Promise.all([
  exercise(official, official),
  exercise(native, official),
]);
for (const name of Object.keys(expected))
  assert.deepEqual(actual[name], expected[name], name);
console.log(
  Object.keys(expected).length +
    " GitHub routing observations matched both servers",
);
