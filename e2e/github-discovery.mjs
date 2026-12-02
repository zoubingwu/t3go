// Exercise the same public discovery RPC against both binaries, without a real account.
import assert from "node:assert/strict";
import { once } from "node:events";
import {
  mkdir,
  mkdtemp,
  realpath,
  readFile,
  rename,
  rm,
  writeFile,
} from "node:fs/promises";
import http from "node:http";
import { existsSync } from "node:fs";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

async function exercise(binary, official) {
  const root = await realpath(await mkdtemp("/tmp/t3-discover-"));
  const bin = root + "/bin",
    db = root + "/state",
    socket = root + "/api.sock";
  await Promise.all([mkdir(bin), mkdir(db)]);
  const seen = {},
    requests = [];
  let apiStatus = 200,
    body = JSON.stringify({ login: " Viewer " });
  const httpd = http.createServer((req, res) => {
    requests.push([req.url, req.headers.authorization]);
    res.writeHead(apiStatus, { "content-type": "application/json" }).end(body);
  });
  httpd.listen(socket);
  await once(httpd, "listening");
  const env = {
    PATH: bin,
    SHELL: bin + "/shell",
    FIXTURE: root,
    GH_CONFIG_DIR: root,
    GH_TOKEN: "",
    GITHUB_TOKEN: "",
    GH_ENTERPRISE_TOKEN: "",
    GITHUB_ENTERPRISE_TOKEN: "",
    GH_HOST: "",
    T3CODE_FEATURE_FLAGS: "",
    T3CODE_DESKTOP_ENV_READY: "1",
  };
  const script = (name, content) =>
    writeFile(bin + "/" + name, "#!/bin/sh\n" + content + "\n", {
      mode: 0o755,
    });
  const auth = async (stdout, code = 0, stderr = "") =>
    Promise.all([
      writeFile(
        root + "/auth",
        typeof stdout === "string" ? stdout : JSON.stringify(stdout),
      ),
      writeFile(root + "/exit", String(code)),
      writeFile(root + "/stderr", stderr),
    ]);
  const row = (host, login, extra = {}) => ({
    host,
    login,
    state: "success",
    active: false,
    ...extra,
  });
  const data = {
    hosts: {
      one: [row("sample.invalid", "elsewhere")],
      two: [
        row("GitHub.COM", " primary ", { active: true }),
        row("github.com", "second"),
      ],
    },
  };
  try {
    await script(
      "shell",
      'echo __T3CODE_ENV_PATH_START__; /bin/cat "$FIXTURE/path"; echo __T3CODE_ENV_PATH_END__',
    );
    await writeFile(root + "/path", bin);
    await script(
      "gh",
      'case "$*" in\n "--version") /bin/cat "$FIXTURE/version"; exit "$(/bin/cat "$FIXTURE/vcode")";;\n "auth status --json hosts") if [ -f "$FIXTURE/hold" ]; then echo $$ > "$FIXTURE/pid"; exec /bin/sleep 30; fi; /bin/cat "$FIXTURE/auth"; /bin/cat "$FIXTURE/stderr" >&2; exit "$(/bin/cat "$FIXTURE/exit")";;\n "config get http_unix_socket"*) echo "$FIXTURE/api.sock";;\n *) exit 3;;\nesac',
    );
    await script("git", 'echo "\\033[31mfixture git\\033[0m"');
    await script("jj", 'echo "fixture jj" >&2');
    await writeFile(root + "/version", "\n gh fixture \nnext\n");
    await writeFile(root + "/vcode", "0");
    await auth(data);
    await withServer(
      binary,
      db,
      async (dbHandle, _get, session) => {
        const c = await connect(session, ["settingsSecretReferences"]);
        const probe = async (name) => {
          const reply = await c.call("server.discoverSourceControl", {}, 18000);
          assert.equal(reply._tag, "Success", JSON.stringify(reply));
          const value = reply.value;
          if (!official)
            assert.deepEqual(
              value.sourceControlProviders.map((p) => p.kind),
              ["github"],
            );
          value.sourceControlProviders = value.sourceControlProviders.filter(
            (p) => p.kind === "github",
          );
          assert.equal(value.sourceControlProviders.length, 1);
          seen[name] = JSON.parse(
            JSON.stringify(value).replaceAll(root, "<root>"),
          );
          return value.sourceControlProviders[0];
        };
        const patch = async (github) =>
          assert.equal(
            (
              await c.call("server.updateSettings", {
                patch: { sourceControlHosts: { github } },
              })
            )._tag,
            "Success",
          );
        try {
          assert.equal((await probe("active")).auth.account.value, "primary");
          await patch({ hosts: { "github.com": { account: "second" } } });
          assert.equal((await probe("pinned")).auth.account.value, "second");
          data.hosts.two[0].tokenSource = "GITHUB_TOKEN";
          await auth(data);
          assert.equal(
            (await probe("environmentAccount")).auth.account.value,
            "primary",
          );
          await patch({ hosts: { "github.com": { enabled: false } } });
          assert.equal(
            (await probe("switchHost")).auth.host.value,
            "sample.invalid",
          );
          await patch({
            hosts: {
              "github.com": { enabled: false },
              "sample.invalid": { enabled: false },
            },
          });
          assert.equal(
            (await probe("allDisabled")).auth.status,
            "unauthenticated",
          );
          await patch({ hosts: {} });
          for (const [name, stdout, code, stderr] of [
            [
              "failed",
              {
                hosts: {
                  one: [
                    row("a", "u", {
                      state: "error",
                      active: true,
                      error: " expired ",
                    }),
                  ],
                },
              },
            ],
            ["empty", { hosts: { one: [row("a", " ")] } }],
            [
              "invalidOptional",
              { hosts: { one: [row("a", "b", { tokenSource: null })] } },
            ],
            ["old", "", 1, "unknown flag: --json"],
            ["signedOut", "- Token: private\nmessage", 1],
            ["unknown", "", 0, ""],
            ["emptyError", "", 1, ""],
            ["authTruncated", "x".repeat(8500)],
          ]) {
            await auth(stdout, code, stderr);
            await probe(name);
          }
          await writeFile(root + "/vcode", "7");
          await probe("brokenVersion");
          await writeFile(root + "/vcode", "0");
          await auth(data);
          await rename(bin + "/gh", bin + "/off");
          assert.equal((await probe("missing")).status, "missing");
          await rename(bin + "/off", bin + "/gh");
          await patch({ tokens: { "github.com": "fixture-token" } });
          assert.equal((await probe("saved")).auth.account.value, "Viewer");
          for (const [label, status, reply] of [
            ["refused", 401, "{}"],
            ["serverError", 500, "{}"],
            ["malformed", 200, "!"],
            ["invalidViewer", 200, "{}"],
            ["blank", 200, '{"login":" "}'],
          ]) {
            apiStatus = status;
            body = reply;
            await probe(label);
          }
          await patch({
            tokens: {
              "github.com": { provider: "vault", reference: "fixture" },
            },
          });
          await probe("unresolved");
          const savedProvider = await c.call("server.updateSettings",{patch:{secretProviders:{vault:{kind:"one_password",label:"Discovery fixture",config:{account:"github-team"}}}}});
          assert.equal(savedProvider._tag,"Success");
          await script("op", 'if [ "$*" = "--cache=false read --account=github-team --no-newline op://github/item/token" ]; then printf fixture-from-op; else exit 9; fi');
          await patch({tokens:{"github.com":{provider:"vault",reference:"op://github/item/token"}}});
          body=JSON.stringify({login:"secret-account"});
          assert.equal((await probe("resolved token")).auth.account.value,"secret-account");
          assert.deepEqual(requests.at(-1),["/user","Bearer fixture-from-op"]);
          assert(requests.length >= 6);
          seen.requests = requests.splice(0);
          await patch({ tokens: { "github.com": "" } });
          await writeFile(root + "/hold", "");
          const held = c.stream("server.discoverSourceControl", {});
          await until(() => existsSync(root + "/pid"), "auth child started");
          const pid = Number(await readFile(root + "/pid", "utf8"));
          held.stop();
          await until(() => held.exit(), "interrupt discovery");
          seen.interrupt = held.exit().cause[0]._tag;
          await until(() => {
            try {
              process.kill(pid, 0);
              return false;
            } catch {
              return true;
            }
          }, "auth child exited");
          await probe("timeout");
          await rm(root + "/hold");
          const extra = root + "/extra";
          await mkdir(extra);
          await writeFile(extra + "/jj", '#!/bin/sh\necho "new jj"\n', {
            mode: 0o755,
          });
          await writeFile(root + "/path", extra + ":" + bin);
          // Allow the discovery service's ten-second login shell cache to expire.
          await new Promise((done) => setTimeout(done, 10200));
          await Promise.all([probe("refreshA"), probe("refreshB")]);
          assert.equal(
            seen.refreshA.versionControlSystems[1].version.value,
            "new jj",
          );
          dbHandle.prepare("UPDATE auth_sessions SET scopes='[]'").run();
          seen.denied = await firstFrame(
            session,
            "server.discoverSourceControl",
            {},
          );
          assert.equal(
            seen.denied.cause[0].error.requiredPermission,
            "orchestration:read",
          );
        } finally {
          c.close();
        }
      },
      env,
    );
    await mkdir(root + "/other");
    apiStatus = 200;
    body = '{"login":"env-user"}';
    await withServer(
      binary,
      root + "/other",
      async (_db, _get, session) => {
        const c = await connect(session);
        try {
          const r = await c.call("server.discoverSourceControl", {}, 18000);
          seen.env = r.value.sourceControlProviders.find(
            (p) => p.kind === "github",
          );
          assert.equal(seen.env.auth.account.value, "env-user");
          seen.envRequests = requests.splice(0);
        } finally {
          c.close();
        }
      },
      {
        ...env,
        GH_TOKEN: "fixture-env",
        GITHUB_TOKEN: "fixture-lower",
        T3CODE_FEATURE_FLAGS: "github_app_client_id=fixture",
      },
    );
    return seen;
  } finally {
    await new Promise((done) => httpd.close(done));
    await rm(root, { recursive: true, force: true });
  }
}

const [official, native] = process.argv.slice(2);
const expected = await exercise(official, true),
  actual = await exercise(native, false);
for (const key of Object.keys(expected))
  assert.deepEqual(actual[key], expected[key], key);
console.log(
  Object.keys(expected).length + " GitHub discovery comparisons passed",
);
