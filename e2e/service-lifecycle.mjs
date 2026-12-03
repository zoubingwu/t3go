// Give each service a private launchd job name and home while exercising the installed binary.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { cp, mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { existsSync } from "node:fs";
import { once } from "node:events";
import net from "node:net";
import { tmpdir } from "node:os";
import { basename, dirname, join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { promisify } from "node:util";
import { fileURLToPath } from "node:url";
import { binaryRelease, firstFrame } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";
const exec = promisify(execFile);
const label = "com.t3tools.t3code.service";

async function launchctl([verb, target, file]) {
  const home = process.env.HOME;
  assert.match(basename(home), /^t3-boot-[A-Za-z0-9]+$/);
  const domain = "gui/" + process.getuid();
  const privateLabel = "t3go.integration." + basename(home);
  const job = domain + "/" + privateLabel;
  const run = (...args) => exec("/bin/launchctl", args, { timeout: 30000 });
  switch (verb) {
    case "enable": // Fresh private jobs start enabled. Avoid writing a persistent enable override.
    case "print-disabled":
      return 0;
    case "print":
      assert.equal(target, domain + "/" + label);
      try {
        await run("print", job);
        return 0;
      } catch {
        return 1;
      }
    case "bootout": {
      const wait = target === "--wait";
      assert.equal(wait ? file : target, domain + "/" + label);
      try {
        // The reference uses an undocumented --wait switch absent on macOS 15.
        // Translate it to the same stop-and-wait operation on the private job.
        await run("bootout", job);
        if (wait) {
          for (let i = 0; i < 300; i++) {
            try {
              await run("print", job);
            } catch {
              return 0;
            }
            await delay(50);
          }
          throw Error("private launchd job still present");
        }
        return 0;
      } catch {
        return 1;
      }
    }
    case "bootstrap": {
      assert.equal(target, domain);
      assert.equal(file, join(home, "Library/LaunchAgents", label + ".plist"));
      const { stdout } = await exec("/usr/bin/plutil", [
        "-convert",
        "json",
        "-o",
        "-",
        file,
      ]);
      const unit = JSON.parse(stdout);
      assert.equal(unit.Label, label);
      assert.equal(unit.EnvironmentVariables.T3CODE_HOME, join(home, "data"));
      assert.equal(unit.WorkingDirectory, home);
      unit.Label = privateLabel;
      for (const [key, value] of Object.entries(process.env)) {
        if (
          key.startsWith("T3GO_FIXTURE_") ||
          [
            "HOME",
            "TMPDIR",
            "DO_NOT_TRACK",
            "T3CODE_TELEMETRY_ENABLED",
            "T3CODE_OTEL_SDK_DISABLED",
          ].includes(key)
        )
          unit.EnvironmentVariables[key] = value;
      }
      const plist = join(home, "private.plist");
      await writeFile(plist, JSON.stringify(unit));
      await exec("/usr/bin/plutil", ["-convert", "xml1", plist]);
      await run("bootstrap", domain, plist);
      return 0;
    }
    default:
      throw Error("unexpected launchctl verb " + verb);
  }
}

async function waitForAccess(url, base, lan) {
  for (let i = 0; i < 250; i++) {
    const response = await fetch(url + "/.well-known/t3/environment", {
      signal: AbortSignal.timeout(1000),
    }).catch(() => null);
    if (response?.ok) {
      const state = await readFile(
        join(base, "userdata/server-runtime.json"),
        "utf8",
      )
        .then(JSON.parse)
        .catch(() => null);
      if (state?.pid && Boolean(state.privateNetworkOnly) === lan)
        return state.pid;
    }
    await delay(100);
  }
  assert.fail("service did not become ready");
}

async function checkLAN({ cli, official, base, url, version, threadId, localCookie }) {
  const transcript = [];
  const up = async (...flags) => {
    const output = await cli("up", ...flags);
    transcript.push(
      output
        .replace(/^  T3 Connect +.*\n/gm, "")
        .replaceAll(base, "<home>")
        .replaceAll("t3go ", "t3 ")
        .replaceAll("t3@" + version, "t3@<version>"),
    );
    return output;
  };
  await up("--no-lan", ...(official ? ["--no-connect"] : []));
  assert.match(await up("--lan"), /Service installed/);
  const active = await waitForAccess(url, base, true);
  const pid = async () =>
    JSON.parse(
      await readFile(join(base, "userdata/server-runtime.json"), "utf8"),
    ).pid;
  assert.match(await up("--lan"), /on · pairing code only/);
  assert.equal(
    await pid(),
    active,
    "unchanged LAN settings keep the running service",
  );
  const text = await cli("pair");
  const link = new URL(text.match(/^Pairing URL: (.+)$/m)[1]);
  const credential = new URLSearchParams(link.hash.slice(1)).get("token");
  assert.ok(credential);
  assert.ok(
    !["localhost", "127.0.0.1", "0.0.0.0", "[::1]"].includes(link.hostname),
    "advertised LAN address",
  );
  // A curl-compatible wrapper can issue these requests from another network namespace.
  const curl = process.env.T3GO_TEST_LAN_CURL || "curl";
  const args = [
    "-q",
    "--noproxy",
    "*",
    "--max-time",
    "4",
    "--silent",
    "--show-error",
  ];
  const login = exec(curl, [
    ...args,
    "--dump-header",
    "-",
    "--header",
    "content-type: application/json",
    "--data-binary",
    "@-",
    link.origin + "/api/auth/browser-session",
  ]);
  login.child.stdin.end(JSON.stringify({ credential }));
  const { stdout } = await login;
  assert.match(
    stdout.split("\r\n", 1)[0],
    / 200 /,
    "LAN client exchanged a pairing code",
  );
  const cookie = stdout.match(/^set-cookie:\s*([^;\r\n]+)/im)?.[1];
  assert.ok(cookie, "LAN client received a session");
  const session = exec(curl, [
    ...args,
    "--header",
    "@-",
    link.origin + "/api/auth/session",
  ]);
  session.child.stdin.end("Cookie: " + cookie + "\n");
  assert.equal(JSON.parse((await session).stdout).authenticated, true);
  const disabled = await up("--no-lan", "--yes");
  assert.match(disabled, /Restarting T3 Code/);
  assert.notEqual(await waitForAccess(url, base, false), active);
  await assert.rejects(
    exec(curl, [...args, link.origin + "/.well-known/t3/environment"]),
    (err) => [7, 28].includes(err.code),
  );
  const history = await firstFrame(
    { base: url, cookie: localCookie },
    "orchestration.getThreadProjection",
    { threadId },
  );
  assert.ok(
    JSON.stringify(history).includes("Review complete."),
    "original local session reads the conversation after LAN is disabled",
  );
  assert.equal(JSON.parse(await cli("status", "--json")).lan.enabled, false);
  await cli("service", "uninstall");
  return transcript;
}

async function exercise(binary, official) {
  const home = await mkdtemp(join(tmpdir(), "t3-boot-"));
  const base = join(home, "data");
  const { version } = binaryRelease(binary);
  const unit = join(home, "Library/LaunchAgents", label + ".plist");
  const log = join(base, "userdata/logs/boot-service.log");
  const provider = await peerProvider(home);
  const manager = join(home, "bin/launchctl");
  await writeFile(
    manager,
    `#!/bin/sh\nexec "$T3GO_FIXTURE_NODE" "$T3GO_FIXTURE_MANAGER" --launchctl "$@"\n`,
    { mode: 0o755 },
  );
  const env = {
    ...process.env,
    ...provider,
    HOME: home,
    T3CODE_HOME: base,
    T3CODE_CLI_PATH: "",
    T3GO_FIXTURE_NODE: process.execPath,
    T3GO_FIXTURE_MANAGER: fileURLToPath(import.meta.url),
    DO_NOT_TRACK: "1",
    T3CODE_TELEMETRY_ENABLED: "false",
    T3CODE_OTEL_SDK_DISABLED: "true",
  };
  const server = net.createServer().listen(0, "127.0.0.1");
  await once(server, "listening");
  const { port } = server.address();
  await new Promise((done) => server.close(done));
  const url = "http://127.0.0.1:" + port;
  const cli = async (...args) =>
    (
      await exec(
        binary,
        [...args, "--base-dir", base, "--log-level", "error"],
        { env, cwd: home, timeout: 60000 },
      )
    ).stdout.trim();
  try {
    await mkdir(base);
    if (official) {
      // Supply the already downloaded release in this home, as an existing user's installation would.
      await cp(dirname(binary), join(base, "runtime/versions", version), {
        recursive: true,
      });
    }
    await writeFile(
      join(base, "service.env"),
      `T3CODE_PORT=${port}\nT3GO_FIXTURE_REPORT=report\n`,
    );
    await writeFile(provider.T3GO_FIXTURE_GATE, "ok");
    assert.equal(
      await cli("service", "restart"),
      "T3 Code service is not installed.",
    );
    assert.ok(
      (await cli("service", "install")).includes(
        "Service installed · t3@" + version,
      ),
    );
    assert.match(
      await readFile(join(base, "service.env"), "utf8"),
      /T3CODE_LAN=false/,
    );
    assert.ok(
      (await cli("service", "status")).includes(
        "Status: installed · t3@" + version,
      ),
    );
    assert.match(await cli("service", "install"), /already installed with/);
    let ready = false;
    for (let i = 0; i < 300 && !ready; i++) {
      ready = (await readFile(log, "utf8").catch(() => "")).includes(
        "T3 Code server is ready.",
      );
      if (!ready) await delay(100);
    }
    assert.ok(ready, "installed service started");
    const pair = await exec(
      binary,
      ["--log-level", "error", "pair", "--base-dir", base],
      {
        env,
        cwd: home,
        timeout: 15000,
      },
    );
    const credential = pair.stdout.match(/^Token: (.+)$/m)?.[1];
    assert.ok(credential, "pairing CLI issued a credential");
    const login = await fetch(url + "/api/auth/browser-session", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ credential }),
    });
    assert.equal(login.status, 200);
    const cookie = login.headers.getSetCookie()[0].split(";")[0];
    const auth = { base: url, cookie };
    assert.equal(
      (
        await firstFrame(auth, "projects.mutate", {
          type: "project.create",
          projectId: "p",
          commandId: "p",
          workspaceRoot: home,
          title: "Work",
        })
      )._tag,
      "Success",
    );
    const started = JSON.parse(
      await cli(
        "thread",
        "start",
        "p",
        "first report",
        "--provider",
        "codex",
        "--model",
        "fixture",
        "--wait",
        "--json",
      ),
    );
    assert.equal(started.status, "completed");
    const serverPid = async () =>
      JSON.parse(
        await readFile(join(base, "userdata/server-runtime.json"), "utf8"),
      ).pid;
    const previousPid = await serverPid();
    assert.ok(previousPid > 0);
    assert.equal(
      await cli("service", "restart"),
      "Restarted the T3 Code service on t3@" + version + ".",
    );
    let restarted = false;
    for (let i = 0; i < 300 && !restarted; i++) {
      restarted =
        (await readFile(log, "utf8")).split("T3 Code server is ready.")
          .length >= 3;
      if (!restarted) await delay(100);
    }
    assert.ok(restarted, "server ready after restart");
    assert.notEqual(await serverPid(), previousPid);
    const history = await firstFrame(
      auth,
      "orchestration.getThreadProjection",
      { threadId: started.threadId },
    );
    assert.ok(
      history && JSON.stringify(history).includes("Review complete."),
      "paired client reads pre-restart reply",
    );
    const next = JSON.parse(
      await cli(
        "thread",
        "send",
        started.threadId,
        "second report",
        "--wait",
        "--json",
      ),
    );
    assert.equal(next.status, "completed");
    assert.notEqual(next.runId, started.runId);
    assert.equal(
      await cli("service", "uninstall"),
      "Removed the T3 Code service.",
    );
    assert.equal(existsSync(unit), false);
    await assert.rejects(
      fetch(url + "/api/auth/session", {
        headers: { cookie },
        signal: AbortSignal.timeout(1500),
      }),
    );
    assert.equal(existsSync(join(base, "userdata/statev2.sqlite")), true);
    assert.equal(
      await cli("service", "uninstall"),
      "T3 Code service is not installed.",
    );
    const transcript = await checkLAN({
      official,
      cli,
      base,
      url,
      version,
      threadId: started.threadId,
      localCookie: cookie,
    });
    console.log(
      `t3@${version} installed, paired, completed two turns across restart and uninstalled.`,
    );
    return transcript;
  } catch (error) {
    if (existsSync(log))
      console.error(
        (await readFile(log, "utf8"))
          .slice(-1800)
          .replace(/token=[\w-]+/g, "token=<redacted>"),
      );
    throw error;
  } finally {
    await exec(
      manager,
      ["bootout", "--wait", "gui/" + process.getuid() + "/" + label],
      { env },
    ).catch(() => {});
    await rm(home, { recursive: true, force: true });
  }
}
if (process.argv[2] === "--launchctl") {
  process.exitCode = await launchctl(process.argv.slice(3));
} else {
  assert.equal(process.platform, "darwin");
  const [official, go] = process.argv.slice(2).map((p) => resolve(p));
  const deadline = setTimeout(() => {
    throw Error("service lifecycle timed out");
  }, 180000);
  try {
    const reference = await exercise(official, true);
    assert.deepEqual(await exercise(go, false), reference);
    console.log(
      "LAN setup, pairing, unchanged process, local-only access and CLI output matched.",
    );
  } finally {
    clearTimeout(deadline);
  }
}
