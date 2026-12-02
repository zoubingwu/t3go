// Run each CLI against an isolated launchd substitute which starts the actual pinned executable.
import assert from "node:assert/strict";
import { execFile, execFileSync, spawn } from "node:child_process";
import { cp, mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { closeSync, openSync, existsSync } from "node:fs";
import { once } from "node:events";
import net from "node:net";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { promisify } from "node:util";
import { fileURLToPath } from "node:url";
import { binaryRelease, firstFrame } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";
const exec = promisify(execFile);
const label = "com.t3tools.t3code.service";

async function launchctl([verb, target, file]) {
  const state = join(process.env.HOME, "launch.pid");
  const pid = existsSync(state) ? Number(await readFile(state, "utf8")) : 0;
  const alive = () => {
    if (!pid) return false;
    try {
      return !execFileSync("/bin/ps", ["-p", String(pid), "-o", "stat="], {
        encoding: "utf8",
      })
        .trim()
        .startsWith("Z");
    } catch {
      return false;
    }
  };
  switch (verb) {
    case "print":
      return alive() ? 0 : 1;
    case "enable":
    case "print-disabled":
      return 0;
    case "bootout":
      if (!alive()) return 1;
      process.kill(pid, "SIGTERM");
      for (let i = 0; i < 300 && alive(); i++) await delay(50);
      assert.equal(alive(), false, "launcher stopped");
      await rm(state, { force: true });
      return 0;
    case "bootstrap": {
      assert.ok(!alive(), "only one active launcher");
      const unit = JSON.parse(
        execFileSync("/usr/bin/plutil", ["-convert", "json", "-o", "-", file]),
      );
      assert.equal(unit.Label, label);
      const output = openSync(unit.StandardOutPath, "a");
      try {
        const child = spawn(
          unit.ProgramArguments[0],
          unit.ProgramArguments.slice(1),
          {
            detached: true,
            cwd: unit.WorkingDirectory,
            stdio: ["ignore", output, output],
            env: { ...process.env, ...unit.EnvironmentVariables },
          },
        );
        await once(child, "spawn");
        await writeFile(state, String(child.pid));
        child.unref();
      } finally {
        closeSync(output);
      }
      return 0;
    }
    default:
      throw Error("unexpected launchctl verb " + verb);
  }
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
    const pair = await exec(binary, ["pair", "--base-dir", base], {
      env,
      cwd: home,
      timeout: 15000,
    });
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
    const previousPid = await readFile(join(home, "launch.pid"), "utf8");
    assert.equal(
      await cli("service", "restart"),
      "Restarted the T3 Code service on t3@" + version + ".",
    );
    assert.notEqual(
      await readFile(join(home, "launch.pid"), "utf8"),
      previousPid,
    );
    let restarted = false;
    for (let i = 0; i < 300 && !restarted; i++) {
      restarted =
        (await readFile(log, "utf8")).split("T3 Code server is ready.")
          .length >= 3;
      if (!restarted) await delay(100);
    }
    assert.ok(restarted, "server ready after restart");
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
    console.log(
      `t3@${version} installed, paired, completed two turns across restart and uninstalled.`,
    );
  } catch (error) {
    if (existsSync(log))
      console.error(
        (await readFile(log, "utf8"))
          .slice(-1800)
          .replace(/token=[\w-]+/g, "token=<redacted>"),
      );
    throw error;
  } finally {
    await exec(manager, ["bootout", "--wait", "fixture"], { env }).catch(
      () => {},
    );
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
    await exercise(official, true);
    await exercise(go, false);
  } finally {
    clearTimeout(deadline);
  }
}
