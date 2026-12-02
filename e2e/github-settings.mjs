// Compare the settings editor's public RPC and its files across real restarts.
import assert from "node:assert/strict";
import {
  chmod,
  symlink,
  mkdtemp,
  mkdir,
  readdir,
  readFile,
  writeFile,
  stat,
  rename,
  rm,
} from "node:fs/promises";
import path from "node:path";
import os from "node:os";
import { connect, firstFrame, withServer, until } from "./server-fixture.mjs";
const marker = "••••••",
  ref = { provider: "vault", reference: "fixture/item" };
const encode = (x) => Buffer.from(x).toString("base64url");
const file = (host) =>
  "source-control-" + ["github", "tokens", host].map(encode).join("-") + ".bin";
async function exercise(binary) {
  const root = await mkdtemp(path.join(os.tmpdir(), "t3-host-settings-")),
    state = path.join(root, "userdata");
  const store = path.join(state, "secrets"),
    config = path.join(state, "settings.json");
  const seen = {};
  async function disk() {
    const hosts = JSON.parse(await readFile(config)).sourceControlHosts ?? {};
    const slots = {};
    for (const name of (await readdir(store))
      .sort()
      .filter(
        (x) => x.startsWith("source-control-") || x.startsWith("github-token-"),
      )) {
      const entry = path.join(store, name);
      slots[name] = [
        (await stat(entry)).mode & 0o777,
        await readFile(entry, "utf8"),
      ];
    }
    return { hosts, slots };
  }
  const shape = (exit) =>
    exit._tag === "Success" ? exit.value.sourceControlHosts : exit;
  try {
    await mkdir(store, { recursive: true });
    const old = "github-token-" + encode("old.invalid") + ".bin";
    await writeFile(path.join(store, old), "fixture-old", { mode: 0o600 });
    await writeFile(
      config,
      JSON.stringify({
        github: {
          tokens: { "old.invalid": marker, "inline.invalid": "fixture-inline" },
          hosts: { "old.invalid": { enabled: false } },
        },
      }),
    );
    await withServer(binary, root, async (db, get, auth) => {
      const c = await connect(auth),
        modern = await connect(auth, ["settingsSecretReferences"]);
      const put = async (fields) =>
        shape(
          await c.call("server.updateSettings", {
            patch: { sourceControlHosts: { github: fields } },
          }),
        );
      try {
        seen.legacyRead = shape(await c.call("server.getSettings", {}));
        seen.legacyDisk = await disk();
        seen.save = await put({
          tokens: { " GITHUB.COM ": " foo ", "other.invalid": "fixture-two" },
          hosts: { "github.com": { enabled: true, account: "user" } },
        });
        seen.savedDisk = await disk();
        seen.partial = await put({
          tokens: { "GITHUB.COM": marker, "third.invalid": "fixture-three" },
          hosts: { "github.com": { enabled: false } },
        });
        seen.partialDisk = await disk();
        seen.saveSession = await put({
          signIns: {
            "GITHUB.COM": "fixture-app-session",
            "other.invalid": "fixture-app-other",
          },
        });
        seen.replaceSessions = await put({ signIns: { "github.com": marker } });
        seen.sessionDisk = await disk();
        assert(!JSON.stringify(seen.saveSession).includes("fixture-app"));
        seen.clearSession = await put({ signIns: { "github.com": "" } });
        // Both spellings address the same slot. The last JSON entry wins in either order.
        for (const [label, tokens] of [
          [
            "lowerFirst",
            {
              "other.invalid": "fixture-first",
              "OTHER.INVALID": "fixture-second",
            },
          ],
          [
            "upperFirst",
            {
              "OTHER.INVALID": "fixture-first",
              "other.invalid": "fixture-second",
            },
          ],
        ]) {
          await put({ tokens });
          seen[label] = (await disk()).slots[file("other.invalid")];
          assert.equal(seen[label][1], "fixture-second");
        }
        seen.replace = await put({
          tokens: { "github.com": "fixture-replaced", "other.invalid": "" },
        });
        const streams = [c, modern].map((x) =>
          x.stream("subscribeServerConfig", {}),
        );
        await until(
          () => streams.every((x) => x.list.some((v) => v.type === "snapshot")),
          "config snapshots",
        );
        seen.reference = await put({ tokens: { "third.invalid": ref } });
        const refFromStream = (stream) =>
          stream.list.find(
            (e) =>
              e.type === "settingsUpdated" &&
              e.payload.settings.sourceControlHosts?.github?.tokens?.[
                "third.invalid"
              ] &&
              e.payload.settings.sourceControlHosts.github.tokens[
                "other.invalid"
              ] === "",
          );
        // The referenced session follows the previous token. Echo both snapshots after the change.
        await until(
          () =>
            streams[1].list.some(
              (e) =>
                e.type === "settingsUpdated" && e.payload.settings.sourceControlHosts?.github?.tokens?.[
                  "third.invalid"
                ]?.provider === "vault",
            ),
          "modern reference update",
        );
        await until(() => refFromStream(streams[0]), "legacy reference update");
        seen.streamOld = refFromStream(
          streams[0],
        ).payload.settings.sourceControlHosts;
        seen.streamNew = streams[1].list.find(
          (e) =>
            e.type === "settingsUpdated" && e.payload.settings.sourceControlHosts?.github?.tokens?.[
              "third.invalid"
            ]?.provider === "vault",
        ).payload.settings.sourceControlHosts;
        for (const stream of streams) stream.stop();
        seen.modernRef = shape(await modern.call("server.getSettings", {}));
        seen.configRef = (
          await modern.call("server.getConfig", {})
        ).value.settings.sourceControlHosts;
        seen.echoLegacy = await put({ tokens: { "third.invalid": marker } });
        seen.afterEcho = await disk();
        const pendingMarker = c.stream("subscribeServerConfig", {});
        await until(
          () => pendingMarker.list.some((e) => e.type === "snapshot"),
          "config before marker",
        );
        seen.unknownMarker = await put({
          tokens: { "missing.invalid": marker },
        });
        const changedMarker = () =>
          pendingMarker.list.find(
            (e) =>
              "missing.invalid" in
              (e.payload?.settings?.sourceControlHosts?.github?.tokens ?? {}),
          );
        await until(changedMarker, "missing secret event");
        seen.missingMarkerEvent =
          changedMarker().payload.settings.sourceControlHosts.github.tokens[
            "missing.invalid"
          ];
        pendingMarker.stop();
        seen.empty = await put({ tokens: {} });
        seen.emptyDisk = await disk();
        seen.badType = await firstFrame(auth, "server.updateSettings", {
          patch: { sourceControlHosts: { github: null } },
        });
        seen.nullPatch = shape(
          await c.call("server.updateSettings", {
            patch: { sourceControlHosts: null },
          }),
        );
        const results = await Promise.all(
          ["one", "two"].map((k) =>
            put({ tokens: { [k + ".invalid"]: "fixture-" + k } }),
          ),
        );
        assert(results.every((r) => r.github));
        seen.concurrent = await disk();
        const name = path.join(store, file("broken.invalid"));
        await mkdir(name);
        try {
          seen.writeError = await put({
            tokens: {
              "aaa.invalid": "fixture-new",
              "broken.invalid": "fixture-failed",
            },
          });
        } finally {
          await rm(name, { recursive: true });
        }
        seen.rolledBack = await disk();
        const locked = path.join(root, "locked");
        await mkdir(locked);
        const moved = path.join(locked, "settings.json");
        await rename(config, moved);
        await symlink(moved, config);
        await chmod(moved, 0o640);
        try {
          await chmod(locked, 0o555);
          const denied = await put({
            tokens: {
              "one.invalid": "wrong",
              "two.invalid": "",
              "new.invalid": "fixture-new",
            },
          });
          assert.equal(denied._tag, "Failure");
          const error = denied.cause[0].error;
          seen.configWriteError = JSON.parse(
            JSON.stringify(error).replace(
              /t3-write-[A-Za-z0-9]{6}/g,
              "t3-write-RANDOM",
            ),
          );
          seen.configRollback = await disk();
          assert.deepEqual(seen.configRollback, seen.rolledBack);
        } finally {
          await chmod(locked, 0o755);
        }
        seen.retryAfterRollback = await put({
          tokens: { "one.invalid": "fixture-final" },
        });
        seen.configMode = (await stat(moved)).mode & 0o777;
        const scopes = db
          .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
          .get().scopes;
        try {
          for (const [k, sc] of [
            ["denied", []],
            ["deniedReference", ["settings:write"]],
          ]) {
            db.prepare("UPDATE auth_sessions SET scopes=?").run(
              JSON.stringify(sc),
            );
            seen[k] = await firstFrame(auth, "server.updateSettings", {
              patch: {
                sourceControlHosts: {
                  github: {
                    tokens: {
                      "github.com": k === "denied" ? "fixture-deny" : ref,
                    },
                  },
                },
              },
            });
          }
        } finally {
          db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
        }
      } finally {
        c.close();
        modern.close();
      }
    });
    await withServer(binary, root, async (db, get, auth) => {
      seen.restart = shape(await firstFrame(auth, "server.getSettings", {}));
      seen.restartDisk = await disk();
    });
    return JSON.parse(JSON.stringify(seen).replaceAll(root, "<root>"));
  } finally {
    await rm(root, { recursive: true, force: true });
  }
}
const [official, native] = process.argv.slice(2).map((x) => path.resolve(x));
const [expected, actual] = await Promise.all([
  exercise(official),
  exercise(native),
]);
for (const k of Object.keys(expected))
  assert.deepEqual(actual[k], expected[k], k);
console.log(
  Object.keys(expected).length +
    " GitHub settings observations matched both servers",
);
