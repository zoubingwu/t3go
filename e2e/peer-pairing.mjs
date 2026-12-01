// Compare both directions of a real pairing, renewal and revocation on loopback.
import assert from "node:assert/strict";
import { mkdtemp, stat, rm, mkdir, readFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { once } from "node:events";
import { createServer } from "node:http";
import { withServer, firstFrame } from "./server-fixture.mjs";

const [official, native] = process.argv.slice(2).map((p) => resolve(p));
async function exercise(client, remote) {
  const dir = await mkdtemp(join(tmpdir(), "t3go-pair-"));
  const clientDir = join(dir, "client"),
    remoteDir = join(dir, "remote");
  const observations = {};
  try {
    await Promise.all([mkdir(clientDir), mkdir(remoteDir)]);
    await withServer(
      remote,
      remoteDir,
      async (remoteDB, get, peer) => {
        const descriptor = await (
          await get("/.well-known/t3/environment")
        ).json();
        async function credential() {
          const res = await fetch(peer.base + "/api/auth/pairing-token", {
            method: "POST",
            headers: {
              cookie: peer.cookie,
              "content-type": "application/json",
            },
            body: JSON.stringify({ purpose: "peer-link", access: "read-only" }),
          });
          assert.equal(res.status, 200);
          return (await res.json()).credential;
        }
        const enable = (auth) =>
          firstFrame(auth, "server.updateSettings", {
            patch: { linkedEnvironmentsEnabled: true },
          });
        assert.equal((await enable(peer))._tag, "Success");
        await withServer(
          client,
          clientDir,
          async (db, _, auth) => {
            const defaults = {
              url: peer.base,
              access: "read-only",
              pairingCode: "unused",
            };
            let mock = "";
            const link = (input) =>
              firstFrame(auth, "peerLinks.link", { ...defaults, ...input });
            const reject = async (name, input, reason) => {
              const reply = await link(input);
              assert.equal(reply._tag, "Failure", name);
              const text = JSON.stringify(reply)
                .replaceAll(peer.base, "<peer>")
                .replaceAll(auth.base, "<self>");
              const normalized = mock ? text.replaceAll(mock, "<mock>") : text;
              assert(
                normalized.includes('"reason":"' + reason + '"'),
                name + " " + normalized,
              );
              observations[name] = JSON.parse(normalized);
            };
            await reject("feature disabled", {}, "disabled");
            assert.equal((await enable(auth))._tag, "Success");
            await reject("local address", { url: auth.base }, "self");
            await reject(
              "invalid protocol",
              { url: "file:///secret" },
              "unreachable",
            );
            await reject(
              "insecure alternate",
              { alternateUrls: ["http://example.org/private"] },
              "unreachable",
            );
            await reject(
              "expected machine",
              {
                expectedEnvironmentId: "other",
                expectedLabel: "Desk",
                alternateUrls: ["http://example.org"],
              },
              "unreachable",
            );
            await reject("invalid code", {}, "pairing_rejected");
            let scenario = "missing fence";
            const fake = createServer((req, res) => {
              res.setHeader("content-type", "application/json");
              if (req.url === "/.well-known/t3/environment") {
                res.end(
                  JSON.stringify({
                    ...descriptor,
                    capabilities: {
                      ...descriptor.capabilities,
                      linkFence: scenario !== "missing fence",
                    },
                  }),
                );
              } else if (scenario === "registration refused") {
                res.writeHead(400);
                res.end(
                  JSON.stringify({
                    error: "invalid_client_metadata",
                    error_description: "Refused registration",
                  }),
                );
              } else if (scenario === "dropped connection") {
                req.socket.destroy();
              } else if (scenario === "invalid JSON") {
                res.writeHead(201);
                res.end("not json");
              } else if (scenario === "malformed refusal") {
                res.writeHead(400);
                res.end("{}");
              } else if (scenario === "unexpected status") {
                res.writeHead(503);
                res.end("{}");
              } else if (scenario === "malformed registration") {
                res.writeHead(201);
                res.end("{}");
              } else if (req.url === "/oauth/mcp/register") {
                res.writeHead(201);
                res.end(
                  JSON.stringify({
                    client_id: "fake",
                    client_name: "Fake",
                    redirect_uris: [],
                    grant_types: ["authorization_code"],
                    response_types: ["code"],
                    token_endpoint_auth_method: "none",
                  }),
                );
              } else {
                res.end(
                  JSON.stringify({
                    redirectTo:
                      scenario === "malformed redirect"
                        ? "invalid"
                        : "http://localhost/?error_description=Denied",
                  }),
                );
              }
            }).listen(0, "127.0.0.1");
            await once(fake, "listening");
            mock = "http://127.0.0.1:" + fake.address().port;
            try {
              for (const [name, reason] of [
                ["missing fence", "incompatible"],
                ["registration refused", "pairing_rejected"],
                ["malformed registration", "incompatible"],
                ["unexpected status", "unreachable"],
                ["dropped connection", "unreachable"],
                ["invalid JSON", "incompatible"],
                ["malformed refusal", "unreachable"],
                ["malformed redirect", "incompatible"],
                ["declined redirect", "pairing_rejected"],
              ]) {
                scenario = name;
                await reject(name, { url: mock }, reason);
              }
            } finally {
              fake.closeAllConnections();
              await new Promise((done) => fake.close(done));
            }
            const stored = () =>
              db.prepare("SELECT * FROM peer_environment_links").get();
            assert.equal(stored(), undefined);
            async function paired(name) {
              const code = await credential();
              const reply = await link({
                url: peer.base + "/some/path?secret=ignored",
                alternateUrls: [peer.base + "/other"],
                pairingCode: code,
              });
              assert.equal(
                reply._tag,
                "Success",
                name + " " + JSON.stringify(reply),
              );
              const record = stored(),
                value = reply.value;
              assert.deepEqual(value.urls, [peer.base, peer.base]);
              assert.equal(value.environmentId, descriptor.environmentId);
              assert.equal(value.label, "Peer");
              assert.equal(value.lastError, null);
              assert.equal(value.linkedAt, value.lastReachedAt);
              assert.equal(value.linkedAt, record.linked_at);
              assert.equal(value.expiresAt, record.expires_at);
              assert.equal(record.fenced, 1);
              assert.match(record.secret_name, /^peer-link-[a-f0-9]{32}$/);
              const key = join(
                clientDir,
                "userdata/secrets",
                record.secret_name + ".bin",
              );
              assert.equal((await stat(key)).mode & 0o777, 0o600);
              const claims = JSON.parse(
                Buffer.from(
                  (await readFile(key, "utf8")).split(".")[0],
                  "base64url",
                ),
              );
              const session = () =>
                remoteDB
                  .prepare(
                    "SELECT revoked_at FROM auth_sessions WHERE session_id=?",
                  )
                  .get(claims.sid);
              assert.equal(session().revoked_at, null);
              observations[name] = {
                fields: Object.keys(value).sort(),
                access: value.access,
                ttl: Date.parse(value.expiresAt) - Date.parse(value.linkedAt),
              };
              await reject(
                name + " code consumed",
                { pairingCode: code },
                "pairing_rejected",
              );
              assert.equal(stored().secret_name, record.secret_name);
              return { key, session };
            }
            const first = await paired("initial pairing");
            db.prepare(
              "UPDATE peer_environment_links SET urls_json='[]'",
            ).run();
            await reject("moved address", {}, "pairing_rejected");
            db.prepare("UPDATE peer_environment_links SET urls_json=?").run(
              JSON.stringify([peer.base]),
            );
            const renewed = await paired("renewed pairing");
            assert.notEqual(first.key, renewed.key);
            await assert.rejects(stat(first.key), { code: "ENOENT" });
            const removed = await firstFrame(auth, "peerLinks.unlink", {
              environmentId: descriptor.environmentId,
            });
            assert.deepEqual(removed.value, {
              removed: true,
              endedThere: true,
            });
            assert(renewed.session().revoked_at);
            assert.equal(stored(), undefined);
            await assert.rejects(stat(renewed.key), { code: "ENOENT" });
            observations["remote revocation"] = removed.value;
          },
          { T3CODE_ENVIRONMENT_LABEL: "Client" },
        );
      },
      { T3CODE_ENVIRONMENT_LABEL: "Peer" },
    );
    return observations;
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const baseline = await exercise(official, official);
for (const [client, remote] of [
  [native, official],
  [official, native],
  [native, native],
]) {
  assert.deepEqual(await exercise(client, remote), baseline);
}
console.log(
  Object.keys(baseline).length +
    " pairing observations matched across all four official/Go server combinations.",
);
