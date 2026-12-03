// Compare machine access settings in an isolated home, without installing a service.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { promisify } from "node:util";

const [official, go] = process.argv.slice(2).map((arg) => resolve(arg));
assert.ok(official && go, "pass the official and Go executables");
assert.ok(["darwin", "linux"].includes(process.platform), "this fixture uses a Unix service manager");
const goVersion = (await readFile(new URL("../VERSION", import.meta.url), "utf8")).trim();
const exec = promisify(execFile);
const home = await mkdtemp(join(tmpdir(), "t3-setup-"));
const base = join(home, "T3 home");
const tools = join(home, "bin");
const settings = join(base, "service.env");
const secrets = join(base, "userdata", "secrets");
const unit = process.platform === "darwin"
  ? join(home, "Library/LaunchAgents/com.t3tools.t3code.service.plist")
  : join(home, ".config/systemd/user/t3code.service");
const env = { ...process.env, HOME: home, T3CODE_HOME: base, XDG_CONFIG_HOME: join(home, ".config"), PATH: tools + ":" + process.env.PATH, T3CODE_CLI_PATH: "" };

async function check() {
  const read = async (bin, flags) => {
    const { stdout, stderr } = await exec(bin, ["status", "--base-dir", base, ...flags], { env });
    assert.equal(stderr, "");
    return stdout;
  };
  const [json, text, goJSON, goText] = await Promise.all([
    read(official, ["--json"]), read(official, []), read(go, ["--json"]), read(go, []),
  ]);
  assert.equal(goJSON, json);
  assert.equal(goText, text.replaceAll("`t3 ", "`t3go ").replace(/^  T3 Connect +.*\n/gm, ""));
  return JSON.parse(json);
}

async function serviceStatus(binary) {
  const { stdout, stderr } = await exec(binary, ["service", "status", "--base-dir", base], { env });
  assert.equal(stderr, "");
  return stdout;
}

async function checkService(expected) {
  const [ref, actual] = await Promise.all([serviceStatus(official), serviceStatus(go)]);
  assert.match(ref, expected);
  assert.equal(actual, ref.replaceAll("`t3 ", "`t3go ").replace(/`t3go update --base-dir '[^']+' /g, "`t3go update ").replace("this t3@0.1.13 CLI", `this t3@${goVersion} CLI`));
}

try {
  await mkdir(tools);
  await writeFile(join(tools, "busctl"), "#!/bin/sh\nexit 1\n", { mode: 0o755 });
  for (const tool of ["systemctl", "loginctl", "launchctl"]) {
    await writeFile(join(tools, tool), "#!/bin/sh\nexit 1\n", { mode: 0o755 });
  }
  await mkdir(secrets, { recursive: true });
  await checkService(/Status: not installed/);
  const initial = await check();
  assert.equal(initial.service.installed, false);
  assert.equal(initial.lan.enabled, false);
  await writeFile(settings, "T3CODE_LAN=yes\nT3CODE_HOST='127.0.0.1'\n");
  await writeFile(join(secrets, "cloud-cli-desired-link.bin"), "managed");
  const configured = await check();
  assert.equal(configured.connect.enabled, true);
  assert.equal(configured.lan.hostOverride, "127.0.0.1");
  await writeFile(join(secrets, "cloud-link-revoked.bin"), "1");
  assert.equal((await check()).connect.revoked, true);
  await rm(settings);
  await mkdir(dirname(unit), { recursive: true });
  const configure = (target) => writeFile(unit, process.platform === "darwin"
    ? `<dict><key>T3CODE_HOME</key><string>${target}</string></dict>`
    : `[Service]\nEnvironment=T3CODE_HOME="${target}"\n`);
  await configure(base);
  await mkdir(join(base, "runtime"), { recursive: true });
  await writeFile(join(base, "runtime/service-state.json"), '{"activeVersion":"0.1.13"}');
  const installed = await check();
  assert.equal(installed.service.installedVersion, "0.1.13");
  assert.equal(installed.lan.inheritedDefault, true);
  const state = join(base, "runtime/service-state.json");
  await writeFile(state, '{"activeVersion":"0.0.9"}');
  await checkService(/Status: needs an update or repair/);
  await writeFile(state, '{"activeVersion":"0.2.0"}');
  await checkService(/Status: installed · t3@0.2.0/);
  if (process.platform === "darwin") {
    await writeFile(join(tools, "launchctl"), "#!/bin/sh\nexit 0\n", { mode: 0o755 });
    const template = await readFile(new URL("../internal/server/service_units/darwin.unit", import.meta.url), "utf8");
    for (const [binary, version, executable] of [[official, "0.1.13", "t3"], [go, goVersion, "t3go"]]) {
      const runtime = join(base, "runtime/versions", version);
      await mkdir(runtime, { recursive: true });
      await writeFile(join(runtime, ".install-complete"), version);
      await writeFile(join(runtime, executable), "");
      await writeFile(state, JSON.stringify({ protocol: 4, activeVersion: version }));
      await writeFile(unit, template.replaceAll("@ENTRY@", join(runtime, executable)).replaceAll("@BASE@", base)
        .replaceAll("@HOME@", home).replaceAll("@PATH@", tools).replaceAll("@BIN@", tools)
        .replaceAll("@LOG@", join(base, "userdata/logs/boot-service.log")));
      const result = await serviceStatus(binary);
      assert.ok(result.includes("  Status: installed · t3@" + version + "\n"), result);
      assert.ok(!result.includes("  Next:"), result);
    }
  }
  await configure(join(home, "other"));
  await checkService(/Status: installed for another T3 home/);
  assert.equal((await check()).service.otherBaseDir, join(home, "other"));
  console.log("Machine access settings and service status matched the release in an isolated home.");
} finally {
  await rm(home, { recursive: true, force: true });
}
