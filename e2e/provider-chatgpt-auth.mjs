// Exercise managed Codex authorization through the released server and an isolated TLS issuer.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash, generateKeyPairSync, sign } from "node:crypto";
import { once } from "node:events";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import http from "node:http";
import https from "node:https";
import net from "node:net";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { connect, until, withServer } from "./server-fixture.mjs";

const issuer = "https://auth.openai.com";
const clientId = "oaiapp_fixture";
const instanceId = "managed-chat";
const who = "fixture@example.invalid";
async function exercise(
  binary,
  restartBinary = binary,
  callbackMode = "client",
) {
  const dir = await mkdtemp(join(tmpdir(), "t3-auth-"));
  const cert = join(dir, "cert.pem"),
    key = join(dir, "key.pem");
  const { publicKey, privateKey } = generateKeyPairSync("rsa", {
    modulusLength: 2048,
  });
  let auth;
  const requests = [];
  let oauth, proxy;
  const sockets = new Set();
  try {
    execFileSync(
      "openssl",
      [
        "req",
        "-x509",
        "-newkey",
        "rsa:2048",
        "-nodes",
        "-days",
        "1",
        "-subj",
        "/CN=auth.openai.com",
        "-addext",
        "subjectAltName=DNS:auth.openai.com,DNS:api.openai.com",
        "-keyout",
        key,
        "-out",
        cert,
      ],
      { stdio: "ignore" },
    );
    oauth = https.createServer(
      { key: await readFile(key), cert: await readFile(cert) },
      async (req, res) => {
        requests.push(req.url);
        res.setHeader("content-type", "application/json");
        if (req.url === "/.well-known/openid-configuration")
          return res.end(
            JSON.stringify({
              issuer,
              authorization_endpoint: issuer + "/authorize",
              token_endpoint: issuer + "/token",
              jwks_uri: issuer + "/keys",
              revocation_endpoint: issuer + "/revoke",
            }),
          );
        if (req.url === "/v1/models" && req.headers.host === "api.openai.com") {
          assert.equal(req.headers.authorization, "Bearer fixture-access");
          return res.end(
            JSON.stringify({
              models: [
                {
                  slug: "gpt-5",
                  display_name: "Connected model",
                  visibility: "list",
                },
                { slug: "hidden", display_name: "Hidden", visibility: "hide" },
              ],
            }),
          );
        }
        if (req.url === "/revoke") {
          const chunks = [];
          for await (const chunk of req) chunks.push(chunk);
          const form = new URLSearchParams(Buffer.concat(chunks).toString());
          assert.equal(req.method, "POST");
          assert.deepEqual(Object.fromEntries(form), {
            client_id: clientId,
            token: "fixture-refresh",
            token_type_hint: "refresh_token",
          });
          res.statusCode = callbackMode === "server" ? 403 : 200;
          return res.end();
        }
        if (req.url === "/keys")
          return res.end(
            JSON.stringify({
              keys: [
                {
                  ...publicKey.export({ format: "jwk" }),
                  alg: "RS256",
                  use: "sig",
                  kid: "fixture",
                },
              ],
            }),
          );
        if (req.url === "/token") {
          const chunks = [];
          for await (const chunk of req) chunks.push(chunk);
          const body = new URLSearchParams(Buffer.concat(chunks).toString());
          assert.equal(body.get("code"), "fixture-code");
          assert.equal(body.get("client_id"), clientId);
          assert.equal(body.get("redirect_uri"), auth.get("redirect_uri"));
          assert.equal(
            createHash("sha256")
              .update(body.get("code_verifier"))
              .digest("base64url"),
            auth.get("code_challenge"),
          );
          const encode = (v) =>
            Buffer.from(JSON.stringify(v)).toString("base64url");
          const signed =
            encode({ alg: "RS256", kid: "fixture" }) +
            "." +
            encode({
              iss: issuer,
              aud: clientId,
              sub: "test-sub",
              email: who,
              nonce: auth.get("nonce"),
              exp: Math.floor(Date.now() / 1000) + 3600,
            });
          return res.end(
            JSON.stringify({
              access_token: "fixture-access",
              refresh_token: "fixture-refresh",
              token_type: "Bearer",
              scope: auth.get("scope"),
              expires_in: 3600,
              id_token:
                signed +
                "." +
                sign("sha256", Buffer.from(signed), privateKey).toString(
                  "base64url",
                ),
            }),
          );
        }
        res.writeHead(404).end();
      },
    );
    oauth.listen(0, "127.0.0.1");
    await once(oauth, "listening");
    proxy = http.createServer((_, res) => res.writeHead(403).end());
    proxy.on("connect", (req, socket, head) => {
      if (!["auth.openai.com:443", "api.openai.com:443"].includes(req.url)) {
        socket.destroy();
        return;
      }
      const upstream = net.connect(oauth.address().port, "127.0.0.1", () => {
        socket.write("HTTP/1.1 200 Connection Established\r\n\r\n");
        if (head.length) upstream.write(head);
        upstream.pipe(socket).pipe(upstream);
      });
      for (const s of [socket, upstream]) {
        sockets.add(s);
        s.on("error", () => s.destroy());
        s.on("close", () => sockets.delete(s));
      }
    });
    proxy.listen(0, "127.0.0.1");
    await once(proxy, "listening");
    const endpoint = "http://127.0.0.1:" + proxy.address().port;
    const provider = await peerProvider(dir);
    await writeFile(
      join(dir, "bin", "codex-code-mode-host"),
      "#!/bin/sh\nexit 0\n",
      { mode: 0o755 },
    );
    await writeFile(provider.T3GO_FIXTURE_GATE, "");
    const work = join(dir, "workspace");
    await mkdir(work);
    const env = {
      ...provider,
      T3GO_FIXTURE_REPORT: "Which account?",
      T3GO_FIXTURE_MANAGED_TOKEN: "1",
      NODE_USE_ENV_PROXY: "1",
      HTTPS_PROXY: endpoint,
      https_proxy: endpoint,
      HTTP_PROXY: endpoint,
      http_proxy: endpoint,
      NO_PROXY: "127.0.0.1,localhost",
      no_proxy: "127.0.0.1,localhost",
      SSL_CERT_FILE: cert,
      NODE_EXTRA_CA_CERTS: cert,
    };
    for (const stage of ["initial", "connected", "reconnect"])
      await withServer(
        stage === "connected" ? restartBinary : binary,
        dir,
        async (_, get, browser) => {
          const c = await connect(browser);
          try {
            if (stage === "initial") {
              const added = await c.call("server.updateSettings", {
                patch: { enableProviderUpdateChecks: false },
                providerInstanceMutation: {
                  operation: "create",
                  instanceId,
                  instance: {
                    driver: "codex",
                    enabled: true,
                    config: { setupMode: "managed" },
                  },
                },
              });
              assert.equal(added._tag, "Success", JSON.stringify(added));
              const setup = await c.call("provider.install.start", {
                instanceId,
              });
              assert.equal(setup._tag, "Success", JSON.stringify(setup));
              assert.equal(setup.value.source, "local");
              assert.equal(setup.value.phase, "succeeded");
            }
            const stream = c.stream("provider.auth.subscribe", { instanceId });
            const phase = (name) =>
              until(() => {
                const err = stream.list.find((s) => s.phase === "failed");
                assert.ok(!err, err?.message);
                assert.ok(!stream.exit(), JSON.stringify(stream.exit()));
                return stream.list.find((s) => s.phase === name);
              }, name);
            const idle = await phase("idle");
            assert.equal(idle.credentialOwner, "t3");
            if (stage === "connected") {
              assert.equal(idle.methods[0].accountEmail, who);
              const refreshed = await c.call(
                "server.refreshProviders",
                { instanceId },
                25000,
              );
              assert.equal(
                refreshed._tag,
                "Success",
                JSON.stringify(refreshed),
              );
              const row = refreshed.value.providers.find(
                (p) => p.instanceId === instanceId,
              );
              assert.equal(row.auth.email, who, JSON.stringify(row.auth));
              assert.equal(row.auth.subscriptionSharing, true);
              assert.equal(row.auth.profileId, clientId);
              const selected = row.models.find((m) => m.slug === "gpt-5");
              assert.equal(
                selected?.name,
                "Connected model",
                JSON.stringify({
                  message: row.message,
                  models: row.models,
                  requests,
                }),
              );
              assert.ok(!row.models.some((m) => m.slug === "hidden"));
              const project = await c.call("projects.mutate", {
                type: "project.create",
                projectId: "managed-project",
                commandId: "create",
                workspaceRoot: work,
                title: "Example",
              });
              assert.equal(project._tag, "Success", JSON.stringify(project));
              const launched = await c.call("orchestration.launchThread", {
                threadId: "managed-thread",
                projectId: "managed-project",
                commandId: "launch",
                title: "Managed chat",
                runtimeMode: "auto",
                interactionMode: "default",
                modelSelection: { instanceId, model: selected.slug },
                workspaceStrategy: { type: "root" },
                initialMessage: {
                  messageId: "first",
                  text: "Which account?",
                  attachments: [],
                },
              });
              assert.equal(launched._tag, "Success", JSON.stringify(launched));
              const live = c.stream("orchestration.subscribeThread", {
                threadId: "managed-thread",
                requestCompletionMarker: true,
              });
              await until(() => {
                const runs = live.list.flatMap((v) =>
                  v.event?.type === "run.updated"
                    ? [v.event.payload]
                    : (v.projection?.runs ?? []),
                );
                assert.ok(
                  !runs.some((r) => r.status === "failed"),
                  JSON.stringify(
                    runs
                      .filter((r) => r.status === "failed")
                      .map((r) => r.failure),
                  ),
                );
                return runs.some((r) => r.status === "completed");
              }, "managed Codex reply");
              const projection = await c.call(
                "orchestration.getThreadProjection",
                { threadId: "managed-thread" },
              );
              assert.equal(
                projection.value.messages.at(-1).text,
                "Review complete.",
              );
              assert.equal(
                await readFile(join(dir, "used-credential"), "utf8"),
                "verified",
              );

              const logout = await c.call("provider.auth.logout", {
                instanceId,
              });
              assert.equal(logout._tag, "Success", JSON.stringify(logout));
              const logoutMessage =
                callbackMode === "server"
                  ? "Signed out locally. Remote revocation could not be confirmed. Disconnect the app in ChatGPT Settings."
                  : "Signed out.";
              assert.equal(logout.value.message, logoutMessage);
              assert.equal(logout.value.phase, "idle");
              assert.equal(logout.value.flowId, null);
              const signedOutThread = await c.call(
                "orchestration.getThreadProjection",
                { threadId: "managed-thread" },
              );
              assert.equal(signedOutThread._tag, "Success");
              assert.equal(
                signedOutThread.value.providerSessions.at(-1).status,
                "stopped",
              );
              assert.equal(logout.value.methods[0].accountEmail, who);
              await until(
                () => stream.list.some((s) => s.message === logoutMessage),
                "logout visible to client",
              );
              assert.equal(
                requests.filter((path) => path === "/revoke").length,
                1,
              );
              return;
            }
            if (stage === "reconnect") {
              const config = await c.call(
                "server.refreshProviders",
                { instanceId },
                25000,
              );
              assert.equal(config._tag, "Success");
              const row = config.value.providers.find(
                (p) => p.instanceId === instanceId,
              );
              assert.deepEqual(row.auth, { status: "unauthenticated" });
              assert.equal(idle.methods[0].accountEmail, who);
            }
            const result = await c.call("provider.auth.start", {
              instanceId,
              methodId: "chatgpt",
              callbackMode,
            });
            assert.equal(result._tag, "Success", JSON.stringify(result));
            assert.equal(result.value.phase, "starting");
            const waiting = await phase("waiting");
            const url = new URL(waiting.authorizationUrl);
            assert.equal(url.origin, issuer);
            assert.equal(
              url.pathname,
              "/authorize",
              "expected isolated issuer, observed requests " +
                requests.join(","),
            );
            auth = url.searchParams;
            assert.equal(
              auth.get("client_id"),
              stage === "initial" ? "dynamic_agent_client" : clientId,
            );
            if (stage === "reconnect") {
              assert.equal(auth.get("login_hint"), who);
              assert.equal(auth.get("id_token_hint"), null);
            }
            const redirect = new URL(auth.get("redirect_uri"));
            redirect.search = new URLSearchParams({
              state: auth.get("state"),
              code: "fixture-code",
              client_id: clientId,
            });
            if (callbackMode === "server") {
              const page = await fetch(redirect);
              assert.equal(page.status, 200);
              const html = await page.text();
              assert.match(html, /signed in/i);
              assert.match(html, /Return to T3 Code/);
            } else {
              const done = await c.call("provider.auth.complete", {
                instanceId,
                flowId: waiting.flowId,
                callbackUrl: redirect.href,
              });
              assert.equal(done._tag, "Success", JSON.stringify(done));
            }
            const success = await phase("succeeded");
            assert.equal(success.methods[0].accountEmail, who);
            assert.ok(
              success.methods.some(
                (m) => m.id === "chatgpt-profile:" + clientId,
              ),
            );
            if (stage === "reconnect") {
              const watch = c.stream("orchestration.subscribeThread", {
                threadId: "managed-thread",
                requestCompletionMarker: true,
              });
              const sent = await c.call("orchestration.dispatchCommand", {
                type: "message.dispatch",
                threadId: "managed-thread",
                commandId: "after-login",
                messageId: "again",
                createdBy: "user",
                creationSource: "web",
                text: "Which account?",
                attachments: [],
                dispatchMode: { type: "start_immediately" },
              });
              assert.equal(sent._tag, "Success", JSON.stringify(sent));
              await until(
                () =>
                  watch.list.some(
                    (v) =>
                      v.event?.type === "run.updated" &&
                      v.event.payload.userMessageId === "again" &&
                      v.event.payload.status === "completed",
                  ),
                "resumed conversation after new sign-in",
              );
              const end = await c.call("orchestration.getThreadProjection", {
                threadId: "managed-thread",
              });
              assert.deepEqual(
                end.value.messages.map((m) => m.text),
                [
                  "Which account?",
                  "Review complete.",
                  "Which account?",
                  "Review complete.",
                ],
              );
            }
          } finally {
            c.close();
          }
        },
        env,
      );
    assert.ok(requests.includes("/keys"));
    console.log(
      "Managed Codex sign-in, logout, restart and reconnected conversation passed",
      { binary, restartBinary, callbackMode },
    );
  } finally {
    for (const s of sockets) s.destroy();
    proxy?.close();
    oauth?.close();
    await rm(dir, { recursive: true, force: true });
  }
}
const binaries = process.argv.slice(2).map((bin) => resolve(bin));
assert.ok(binaries.length, "pass a server binary");
for (const bin of binaries) await exercise(bin);
if (binaries.length === 2) {
  await exercise(binaries[0], binaries[1], "server");
  await exercise(binaries[1], binaries[0], "server");
}
