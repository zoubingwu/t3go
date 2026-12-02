// Compare both directions of a real pairing, renewal and revocation on loopback.
import { peerMcpChecks, peerProvider } from "./peer-mcp-checks.mjs";
import { answerAfterRestart } from "./peer-link-request-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { peerThreadChecks } from "./peer-thread-checks.mjs";
import assert from "node:assert/strict";
import { mkdtemp, stat, rm, mkdir, readFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { once } from "node:events";
import { createServer } from "node:http";
import { withServer, firstFrame, connect, until } from "./server-fixture.mjs";

const [official, native] = process.argv.slice(2).map((p) => resolve(p));
async function exercise(client, remote) {
  const dir = await mkdtemp(join(tmpdir(), "t3go-pair-"));
  const clientDir = join(dir, "client"),
    remoteDir = join(dir, "remote");
  const observations = {};
  try {
    await Promise.all([mkdir(clientDir), mkdir(remoteDir)]);
    const remoteEnv = {
      ...(await peerProvider(remoteDir)),
      T3CODE_ENVIRONMENT_LABEL: "Peer",
    };
    await withServer(
      remote,
      remoteDir,
      async (remoteDB, get, peer) => {
        const descriptor = await (
          await get("/.well-known/t3/environment")
        ).json();
        async function credential(access = "read-only") {
          const res = await fetch(peer.base + "/api/auth/pairing-token", {
            method: "POST",
            headers: {
              cookie: peer.cookie,
              "content-type": "application/json",
            },
            body: JSON.stringify({ purpose: "peer-link", access }),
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
            let seenRegistration = false;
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
              } else if (scenario === "stalled registration") {
                seenRegistration = true;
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
              scenario = "stalled registration";
              const socket = await connect(auth);
              try {
                const pending = socket.stream("peerLinks.link", {
                  ...defaults,
                  url: mock,
                });
                await until(() => seenRegistration, "pending peer request");
                const other = await socket.call("peerLinks.names", {});
                assert.deepEqual(other.value, { links: [] });
                pending.stop();
                const exit = await until(pending.exit, "pairing interrupt");
                assert.equal(exit.cause[0]._tag, "Interrupt");
                observations["concurrent request and cancel"] =
                  exit.cause[0]._tag;
              } finally {
                socket.close();
              }
            } finally {
              fake.closeAllConnections();
              await new Promise((done) => fake.close(done));
            }
            const stored = () =>
              db.prepare("SELECT * FROM peer_environment_links").get();
            assert.equal(stored(), undefined);
            async function paired(name, access = "read-only") {
              const code = await credential(access);
              const reply = await link({
                url: peer.base + "/some/path?secret=ignored",
                alternateUrls: [peer.base + "/other"],
                pairingCode: code,
                access,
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
            const id = descriptor.environmentId;
            const pair = (method, extra = {}) =>
              firstFrame(auth, "peerLinks." + method, {
                environmentId: id,
                ...extra,
              });
            const direct = async (name, headers, body, status) => {
              const res = await fetch(
                peer.base + "/api/peer-link/client-pairing",
                {
                  method: "POST",
                  headers: { "content-type": "application/json", ...headers },
                  body: JSON.stringify(body),
                },
              );
              assert.equal(res.status, status, name);
              const text = await res.text();
              observations[name] = [
                res.status,
                res.headers.get("cache-control"),
                res.headers.get("pragma"),
                text ? JSON.parse(text) : null,
              ];
            };
            const limited = await pair("pairClient");
            assert.equal(limited.value.reason, "link_access");
            observations["insufficient link access"] = limited.value.reason;
            const body = {
              scopes: ["orchestration:read"],
              clientLabel: "Client",
            };
            const limitedHeader = {
              authorization: "Bearer " + (await readFile(first.key, "utf8")),
            };
            await peerThreadChecks(
              remoteDB,
              peer,
              limitedHeader,
              observations,
              db,
              auth,
              id,
            );
            await direct("read-only session", limitedHeader, body, 403);
            await direct("cookie only", { cookie: peer.cookie }, body, 401);
            await direct(
              "browser origin",
              { ...limitedHeader, origin: peer.base },
              body,
              403,
            );
            await direct("malformed body", limitedHeader, {}, 400);
            const missing = await pair("pairClient", {
              environmentId: "missing",
            });
            observations["missing saved peer"] = missing;
            assert.equal(missing.cause[0].error.reason, "unknown_link");
            const constrained = await paired("limited writer pairing", "auto");
            const constrainedToken = await readFile(constrained.key, "utf8");
            for (const [action, name, args] of [
              ["create", "schedule_task", {}],
              ["edit", "schedule_task", { scheduledTaskId: "absent" }],
              ["delete", "delete_scheduled_task", { scheduledTaskId: "absent" }],
              ["run", "run_scheduled_task_now", { taskId: "absent" }],
            ]) {
              const refused = await outsideCall(peer.base, constrainedToken, name, args);
              assert.equal(refused.isError, true);
              const detail = JSON.parse(refused.content[0].text);
              assert.equal(detail.code, "capability_denied");
              observations["limited writer cannot " + action + " scheduled tasks"] = detail;
            }
            const renewed = await paired("renewed pairing", "full-access");
            const managingClient = await peerMcpChecks(
              auth,
              peer,
              db,
              remoteDB,
              id,
              await readFile(renewed.key, "utf8"),
              observations,
            );
            const header = {
              authorization: "Bearer " + (await readFile(renewed.key, "utf8")),
            };
            await direct(
              "no permitted scope",
              header,
              { ...body, scopes: [] },
              403,
            );
            const saved = stored();
            db.prepare(
              "UPDATE peer_environment_links SET expires_at=linked_at",
            ).run();
            const expired = await pair("pairClient");
            assert.equal(expired.cause[0].error.reason, "expired");
            observations["expired link"] = expired;
            db.prepare(
              "UPDATE peer_environment_links SET expires_at=?,secret_name='missing-key'",
            ).run(saved.expires_at);
            observations["lost link credential"] = (
              await pair("pairClient")
            ).value.reason;
            assert.equal(observations["lost link credential"], "unreachable");
            db.prepare(
              "UPDATE peer_environment_links SET secret_name=?, urls_json='[]'",
            ).run(saved.secret_name);
            observations["no live address"] = (
              await pair("pairLink", { access: "auto" })
            ).value.reason;
            assert.equal(observations["no live address"], "unreachable");
            db.prepare("UPDATE peer_environment_links SET urls_json=?").run(
              saved.urls_json,
            );
            for (const [method, extra] of [
              ["pairClient", {}],
              ["pairLink", { access: "auto" }],
            ]) {
              const reply = await pair(method, extra);
              assert.equal(
                reply.value?.type,
                "credential",
                method +
                  " did not issue a credential: " +
                  (reply.value?.reason ?? reply._tag),
              );
              const { credential, expiresAt, label, urls, environmentId } =
                reply.value;
              assert.equal(environmentId, id);
              assert.equal(label, "Peer");
              assert.deepEqual(urls, [peer.base, peer.base]);
              const entry = remoteDB
                .prepare(
                  "SELECT expires_at,created_at,subject,scopes,label FROM auth_pairing_links WHERE credential=?",
                )
                .get(credential);
              assert.equal(entry.expires_at, expiresAt);
              observations[method + " grant"] = {
                ttl: Date.parse(expiresAt) - Date.parse(entry.created_at),
                subject: entry.subject,
                scopes: JSON.parse(entry.scopes),
                label: entry.label,
              };
              if (method === "pairClient") {
                const login = await fetch(
                  peer.base + "/api/auth/browser-session",
                  {
                    method: "POST",
                    headers: { "content-type": "application/json" },
                    body: JSON.stringify({ credential }),
                  },
                );
                assert.equal(login.status, 200);
              }
            }
            const settings = async (which, enabled) =>
              assert.equal(
                (
                  await firstFrame(which, "server.updateSettings", {
                    patch: { linkedEnvironmentsEnabled: enabled },
                  })
                )._tag,
                "Success",
              );
            await settings(peer, false);
            await direct("remote feature off", header, body, 403);
            observations["remote refused"] = (
              await pair("pairClient")
            ).value.reason;
            assert.equal(observations["remote refused"], "refused");
            await settings(peer, true);
            await settings(auth, false);
            observations["local feature off"] = await pair("pairLink", {
              access: "auto",
            });
            assert.equal(
              observations["local feature off"].cause[0].error.reason,
              "disabled",
            );
            await settings(auth, true);
            const originalScopes = db
              .prepare(
                "SELECT scopes FROM auth_sessions WHERE method='browser-session-cookie'",
              )
              .get().scopes;
            db.prepare(
              "UPDATE auth_sessions SET scopes=? WHERE method='browser-session-cookie'",
            ).run(JSON.stringify(["access:write"]));
            const denied = await pair("pairLink", { access: "read-only" });
            observations["may only grant held scopes"] = denied;
            assert.equal(
              denied.cause[0].error.requiredPermission,
              "orchestration:read",
            );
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
            db.prepare(
              "UPDATE auth_sessions SET scopes=? WHERE method='browser-session-cookie'",
            ).run(originalScopes);
            for (const online of [true, false]) {
              const tag = online ? "reachable" : "unreachable";
              const linked = await paired(
                "MCP forget " + tag + " pairing",
                "read-only",
              );
              if (!online)
                db.prepare(
                  "UPDATE peer_environment_links SET urls_json='[]'",
                ).run();
              const forget = () =>
                outsideCall(
                  auth.base,
                  managingClient,
                  "t3_environment_unlink",
                  { environmentId: id },
                );
              const result = await forget();
              assert.deepEqual(result.structuredContent, {
                environmentId: id,
                removed: true,
                endedThere: online,
              });
              assert.equal(Boolean(linked.session().revoked_at), online);
              assert.equal(stored(), undefined);
              await assert.rejects(stat(linked.key), { code: "ENOENT" });
              const repeat = await forget();
              assert.deepEqual(repeat.structuredContent, {
                environmentId: id,
                removed: false,
                endedThere: false,
              });
              observations["MCP forget " + tag + " and repeat"] = true;
            }
          },
          {
            ...(await peerProvider(clientDir)),
            T3CODE_ENVIRONMENT_LABEL: "Client",
          },
        );
      },
      remoteEnv,
    );
    await withServer(
      client,
      remoteDir,
      (db, _get, auth) => answerAfterRestart(auth, db, observations),
      remoteEnv,
    );
    return observations;
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const runs = await Promise.allSettled(
  [
    [official, official],
    [native, official],
    [official, native],
    [native, native],
  ].map(([client, remote]) => exercise(client, remote)),
);
for (const run of runs) if (run.status === "rejected") throw run.reason;
const [baseline, ...paired] = runs.map((run) => run.value);
for (const result of paired) assert.deepEqual(result, baseline);
console.log(
  Object.keys(baseline).length +
    " pairing observations matched across all four official/Go server combinations.",
);
