// Add --download to install and verify the pinned GitHub release in an isolated home.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { withServer, connect } from "./server-fixture.mjs";

const payload = { instanceId: "managed" };
async function snapshot(stream, predicate, ms = 20000) {
  const end = Date.now() + ms;
  do {
    const match = stream.list.find(predicate);
    if (match) return match;
    const failure = stream.list.find((v) => v.phase === "failed");
    assert.ok(!failure, failure?.message);
    assert.ok(!stream.exit(), JSON.stringify(stream.exit()));
    await delay(50);
  } while (Date.now() < end);
  throw Error(
    "Timed out waiting for install state: " +
      JSON.stringify(stream.list.at(-1)),
  );
}

async function exercise(binary, download) {
  const dir = await mkdtemp(join(tmpdir(), "t3-install-"));
  const bin = join(dir, "bin");
  const env = { PATH: bin + ":" + process.env.PATH };
  try {
    await mkdir(bin);
    await writeFile(
      join(bin, "codex"),
      download
        ? "#!/bin/sh\nexit 1\n"
        : '#!/bin/sh\ncase "$1" in --version) echo \'codex-cli 0.156.1\';; app-server) test "$2" = --help;; *) exit 1;; esac\n',
      { mode: 0o755 },
    );
    const run = (visit) =>
      withServer(
        binary,
        dir,
        async (_base, _get, browser) => {
          const c = await connect(browser);
          try {
            await visit(c);
          } finally {
            c.close();
          }
        },
        env,
      );
    await run(async (c) => {
      const created = await c.call("server.updateSettings", {
        patch: { enableProviderUpdateChecks: false },
        providerInstanceMutation: {
          operation: "create",
          instanceId: payload.instanceId,
          instance: {
            driver: "codex",
            enabled: true,
            config: { setupMode: "managed" },
          },
        },
      });
      assert.equal(created._tag, "Success", JSON.stringify(created));
      const stream = c.stream("provider.install.subscribe", payload);
      const first = await snapshot(stream, () => true);
      assert.equal(first.driver, "codex");
      if (download) {
        assert.equal(first.phase, "idle");
        assert.equal(first.installedVersion, null);
      } else {
        assert.equal(first.source, "local");
        assert.equal(first.installedVersion, "0.156.1");
      }
      if (download) {
        const started = await c.call("provider.install.start", payload);
        assert.equal(started._tag, "Success");
        const cancelled = await c.call("provider.install.cancel", {
          ...payload,
          operationId: started.value.operationId,
        });
        assert.equal(cancelled._tag, "Success", JSON.stringify(cancelled));
        assert.equal(cancelled.value.phase, "cancelled");
      }
      const reply = await c.call("provider.install.start", payload, 20000);
      assert.equal(reply._tag, "Success", JSON.stringify(reply));
      if (!download) {
        assert.equal(reply.value.phase, "succeeded");
        assert.equal(reply.value.executablePath, join(bin, "codex"));
        assert.equal(reply.value.canRemove, false);
        return;
      }
      assert.equal(reply.value.phase, "downloading");
      const id = reply.value.operationId;
      const done = await snapshot(
        stream,
        (v) => v.phase === "succeeded" && v.operationId === id,
        300000,
      );
      for (const phase of ["downloading", "extracting", "verifying"])
        assert.ok(
          stream.list.some((v) => v.phase === phase),
          phase,
        );
      assert.equal(done.source, "managed");
      assert.equal(done.installedVersion, "0.166.0");
      assert.equal(done.canRemove, true);
      assert.equal(
        execFileSync(done.executablePath, ["--version"], {
          encoding: "utf8",
        }).trim(),
        "codex-cli " + done.installedVersion,
      );
      const active = JSON.parse(
        await readFile(join(dir, "tools", "codex", "active.json"), "utf8"),
      );
      assert.equal(active.version, done.installedVersion);
    });
    if (download)
      await run(async (c) => {
        const first = await snapshot(
          c.stream("provider.install.subscribe", payload),
          () => true,
        );
        assert.equal(first.source, "managed");
        assert.equal(first.installedVersion, "0.166.0");
        const reply = await c.call("server.refreshProviders", payload, 20000);
        assert.equal(reply._tag, "Success", JSON.stringify(reply));
        const row = reply.value.providers.find(
          (v) => v.instanceId === payload.instanceId,
        );
        assert.equal(row.installed, true);
        assert.equal(row.message, "Sign in with ChatGPT to use Codex.");
        const removed = await c.call("provider.install.remove", payload, 20000);
        assert.equal(removed._tag, "Success", JSON.stringify(removed));
        assert.equal(removed.value.phase, "idle");
        assert.equal(removed.value.canRemove, false);
        await assert.rejects(readFile(first.executablePath), {
          code: "ENOENT",
        });
      });
    console.log(
      binary,
      download
        ? "cancel, download, verify, activate, restart, prompt for sign-in and remove passed"
        : "local Codex setup passed",
    );
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const binaries = process.argv.slice(2).filter((x) => x !== "--download");
assert.ok(binaries.length, "pass a server binary");
for (const binary of binaries) {
  await exercise(resolve(binary), false);
  if (process.argv.includes("--download"))
    await exercise(resolve(binary), true);
}
