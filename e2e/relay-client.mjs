// Query the relay executable through a paired client, using local executables with controlled version output.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, chmod, writeFile, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, dirname, delimiter } from "node:path";
import { connect, firstFrame, withServer } from "./server-fixture.mjs";

async function run(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-relay-")),
    results = [];
  const logs = join(dir, "calls");
  const local = join(dir, "first"),
    second = join(dir, "second"),
    filename = "cloudflared";
  const managed = (version) =>
    join(dir, "tools", "cloudflared", version, process.platform + "-" + process.arch, filename);
  const executable = async (path, version, exit = 0) => {
    await mkdir(dirname(path), { recursive: true });
    await writeFile(
      path,
      '#!/bin/sh\n[ "$1" = version ] || exit 1\necho probe >> "' +
        logs +
        '"\necho "cloudflared version ' +
        version +
        '"\nexit ' +
        exit +
        "\n",
      { mode: 0o755 },
    );
  };
  const first = join(local, filename),
    fallback = join(second, filename),
    override = join(dir, "custom");
  const options = {
    PATH: [local, '"' + second + '"'].join(delimiter),
    T3CODE_CLOUDFLARED_PATH: "",
  };
  const probe = async (c, label, source, version) => {
    const result = await c.call("cloud.getRelayClientStatus", {});
    assert.equal(result._tag, "Success", label + JSON.stringify(result));
    assert.equal(result.value.status, source ? "available" : "missing", label);
    if (source) assert.equal(result.value.source, source, label);
    if (version) assert.equal(result.value.version, version, label);
    results.push([label, JSON.parse(JSON.stringify(result).replaceAll(dir, "<base>"))]);
  };
  try {
    await withServer(
      binary,
      dir,
      async (db, get, auth) => {
        const c = await connect(auth);
        try {
          await probe(c, "missing");
          await executable(first, "2026.10.2");
          await executable(fallback, "2027.01.005");
          await probe(c, "skip old PATH client", "path", "2027.1.5");
          const before = await readFile(logs, "utf8");
          await probe(c, "cached", "path");
          assert.equal(await readFile(logs, "utf8"), before);
          await executable(first, "2026.10.30");
          await probe(c, "replaced", "path", "2026.10.30");
          await executable(managed("2027.1.0"), "2027.1.0");
          await probe(c, "newer managed folder belongs to another release", "path");
          await executable(managed("2026.10.2"), "2026.10.2");
          await executable(managed("2026.10.1"), "2026.10.3");
          await probe(c, "older compatible managed file", "managed", "2026.10.3");
          await executable(managed("2026.10.4"), "2027.5.0");
          await probe(c, "updated managed binary", "managed", "2027.5.0");
          await chmod(managed("2026.10.4"), 0o600);
          await probe(c, "non-executable skipped", "managed", "2026.10.3");
          db.exec(`UPDATE auth_sessions SET scopes='["orchestration:read"]'`);
          const denied = await firstFrame(auth, "cloud.getRelayClientStatus", {});
          assert.equal(denied.cause[0].error.requiredPermission, "relay:read");
          results.push(["missing permission", denied]);
        } finally {
          c.close();
        }
      },
      options,
    );
    await withServer(
      binary,
      dir,
      async (db, get, auth) => {
        const c = await connect(auth);
        try {
          await probe(c, "missing override blocks fallback");
          await executable(override, "2026.10.2");
          await probe(c, "old override blocks fallback");
          await executable(override, "2026.10.4 (built for fixture)");
          await probe(c, "override wins", "override", "2026.10.4");
          await executable(override, "2026.10.7", 1);
          const nonzero = await c.call("cloud.getRelayClientStatus", {});
          results.push([
            "version command exit",
            JSON.parse(JSON.stringify(nonzero).replaceAll(dir, "<base>")),
          ]);
        } finally {
          c.close();
        }
      },
      { ...options, T3CODE_CLOUDFLARED_PATH: " " + override + " " },
    );
    return results;
  } finally {
    await rm(dir, { recursive: true, force: true, maxRetries: 5 });
  }
}
const [ref, go] = process.argv.slice(2);
const expected = await run(ref),
  actual = await run(go);
assert.deepEqual(actual, expected);
console.log(expected.length + " relay client status observations matched.");
