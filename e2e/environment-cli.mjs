import { supportedHelp } from "./cli-help-fixture.mjs";
// Compare the offline CLI with the released CLI against a real pairing peer.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdir, mkdtemp, rm, stat, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { DatabaseSync } from "node:sqlite";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

const [official, native] = process.argv.slice(2).map((p) => resolve(p));
const dir = await mkdtemp(join(tmpdir(), "t3go-environment-"));
async function exercise(binary, local, peer) {
  const observations = {};
  const { environmentId } = await (await fetch(peer.base + "/.well-known/t3/environment")).json();
  async function run(label, args, expected, stdin = "") {
    const child = spawn(binary, ["environment", ...args], {
      cwd: local,
      env: {
        ...process.env,
        HOME: local,
        T3CODE_HOME: local,
        NO_COLOR: "1",
        DO_NOT_TRACK: "1",
        T3CODE_TELEMETRY_ENABLED: "false",
        T3CODE_ENVIRONMENT_LABEL: "Client",
      },
      stdio: ["pipe", "pipe", "pipe"],
    });
    const chunks = [[], []];
    [child.stdout, child.stderr].forEach((s, i) => s.on("data", (b) => chunks[i].push(b)));
    const exit = once(child, "close");
    child.stdin.end(stdin);
    const [code] = await exit;
    const normalize = (buf) =>
      supportedHelp(Buffer.concat(buf).toString())
        .replaceAll(local, "<home>")
        .replaceAll(peer.base, "<peer>")
        .replaceAll(/\b\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z/g, "<date>")
        .replaceAll(/\[\d\d:\d\d:\d\d\.\d{3}\]/g, "[time]")
        .replaceAll(/\bt3(?:go)? v0\.1\.\d+\b/g, "t3go v0.1.x")
        .replaceAll(/\bt3(?= environment| pair\b)/g, "t3go")
        .replace(/(ERROR \(#2\): [^\n]*\n)[ \t]+at [\s\S]*$/, "$1");
    const [out, err] = chunks.map(normalize);
    assert.equal(code, expected, label + "\n" + out + err);
    observations[label] = { out, err, code };
    return out;
  }
  async function credential() {
    const r = await fetch(peer.base + "/api/auth/pairing-token", {
      method: "POST",
      headers: { cookie: peer.cookie, "content-type": "application/json" },
      body: JSON.stringify({ purpose: "peer-link", access: "auto" }),
    });
    assert.equal(r.status, 200);
    return (await r.json()).credential;
  }
  for (const sub of [[], ["name"], ["list"], ["link"], ["unlink"]])
    await run("help " + sub, [...sub, "--help"], 0);
  await run("machine name", ["name"], 0);
  await run("rename", ["name", "  Build host  "], 0);
  assert.equal(await run("saved name", ["name"], 0), "Build host\n\n");
  await run("empty name", ["name", "  "], 1);
  await run("long name", ["name", "x".repeat(65)], 1);
  await run("conflicting reset", ["name", "host", "--reset"], 1);
  await run("reset name", ["name", "--reset"], 0);
  await run("group default", [], 0);
  await run("unknown subcommand", ["bogus"], 1);
  await run("group version", ["--version"], 0);
  assert.equal(await run("fresh JSON", ["list", "--json"], 0), "[]\n\n");
  for (const name of ["environment-id", "statev2.sqlite"])
    assert.ok((await stat(join(local, "userdata", name))).isFile());
  await assert.rejects(stat(join(local, "userdata/server-signing-key.bin")), { code: "ENOENT" });
  await run("offline empty list", ["list"], 0);
  await run("missing link args", ["link"], 1);
  await run("mixed batch args", ["link", "", "--from", "-"], 1);
  await run("invalid access", ["link", "--access", "bad"], 1);
  await run("missing file", ["link", "--from", "missing"], 1);
  await run("empty batch", ["link", "--from", "-"], 1, "  # comment\r\n");
  await run("disabled", ["link", peer.base, "--pairing-code", "unused"], 1);
  await writeFile(
    join(local, "userdata/settings.json"),
    JSON.stringify({ linkedEnvironmentsEnabled: true }),
  );
  await run("code refused", ["link", peer.base, "--pairing-code", "unused"], 1);
  await run(
    "linked",
    [
      "link",
      peer.base,
      "--url",
      peer.base,
      "--pairing-code",
      await credential(),
      "--access",
      "auto",
    ],
    0,
  );
  await run("human list", ["list"], 0);
  const linked = JSON.parse(await run("JSON list", ["list", "--json"], 0));
  assert.equal(linked[0].environmentId, environmentId);
  assert.equal(linked[0].access, "auto");
  const spare = await credential();
  const file = join(local, "peers");
  await writeFile(file, "# peers\r\n\n" + peer.base + " " + spare + "\r\n");
  await run("skip existing", ["link", "--from", "~/peers"], 0);
  const mixed = await run(
    "ordered mixed stdin",
    ["link", "--from", "-"],
    1,
    "\uFEFF# hi\ninvalid\n" + peer.base + " " + spare + "\nfile:///redacted unused\n",
  );
  assert.ok(!mixed.includes(spare));
  await run("padded id", ["unlink", " " + environmentId + " "], 0);
  await run("revoke peer", ["unlink", environmentId], 0);
  await run("missing unlink", ["unlink", environmentId], 0);
  assert.equal(await run("unlinked list", ["list", "--json"], 0), "[]\n\n");
  await run(
    "batch redeem skipped code",
    ["link", "--from", "-", "--access", "auto"],
    0,
    peer.base + " " + spare,
  );
  const db = new DatabaseSync(join(local, "userdata/statev2.sqlite"));
  try {
    db.prepare("UPDATE peer_environment_links SET urls_json=? WHERE environment_id=?").run(
      JSON.stringify(["http://127.0.0.1:1"]),
      environmentId,
    );
    await run("unreachable list", ["list"], 0);
    db.prepare("UPDATE peer_environment_links SET expires_at=? WHERE environment_id=?").run(
      "2020-02-01T00:00:00.000Z",
      environmentId,
    );
    const expired = JSON.parse(await run("expired list", ["list", "--json"], 0));
    assert.equal(expired[0].status, "expired");
    await run("forget offline", ["unlink", environmentId], 0);
  } finally {
    db.close();
  }
  return observations;
}
try {
  for (const [i, binary] of [official, native].entries()) {
    const home = join(dir, "live-" + i);
    await mkdir(home);
    await withServer(binary, home, async (_db, get, peer) => {
      const rpc = await connect(peer);
      try {
        const config = rpc.stream("subscribeServerConfig", {});
        const label = (name) => config.list.some((e) => e.config?.environment.label === name);
        await until(() => label("Test machine"), "initial environment label");
        const saved = await rpc.call("server.updateSettings", { patch: { environmentName: "Build machine" } });
        assert.equal(saved._tag, "Success");
        await until(() => label("Build machine"), "renamed environment snapshot");
        assert.equal((await (await get("/.well-known/t3/environment")).json()).label, "Build machine");
      } finally {
        rpc.close();
      }
    }, { T3CODE_ENVIRONMENT_LABEL: "Test machine" });
  }
  const peerDir = join(dir, "peer");
  await mkdir(peerDir);
  await withServer(
    official,
    peerDir,
    async (_db, _get, peer) => {
      assert.equal(
        (
          await firstFrame(peer, "server.updateSettings", {
            patch: { linkedEnvironmentsEnabled: true },
          })
        )._tag,
        "Success",
      );
      const results = [];
      for (const [i, binary] of [official, native].entries()) {
        const local = join(dir, "client-" + i);
        await mkdir(local);
        results.push(await exercise(binary, local, peer));
      }
      for (const name of Object.keys(results[0]))
        assert.deepEqual(results[1][name], results[0][name], name);
      console.log(Object.keys(results[0]).length + " environment CLI observations matched.");
    },
    { T3CODE_ENVIRONMENT_LABEL: "Peer" },
  );
} finally {
  await rm(dir, { recursive: true, force: true });
}
