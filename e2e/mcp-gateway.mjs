// Exercise the gateway sign-in lifecycle with a local resource and authorization server.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { createServer } from "node:http";
import { once } from "node:events";
import { mkdtemp, mkdir, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { readFile } from "node:fs/promises";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { connect, until, withServer } from "./server-fixture.mjs";
const root = await mkdtemp(path.join(os.tmpdir(), "t3-gateway-"));
let base, challenge;
const auth = createServer(async (req, res) => {
  const send = (status, body) => {
    res.writeHead(status, { "content-type": "application/json" });
    res.end(JSON.stringify(body));
  };
  switch (req.url) {
    case "/.well-known/oauth-protected-resource/mcp":
      return send(200, {
        resource: base + "/mcp",
        authorization_servers: [base],
        scopes_supported: ["tools"],
      });
    case "/.well-known/oauth-authorization-server":
      return send(200, {
        issuer: base,
        authorization_endpoint: base + "/authorize",
        token_endpoint: base + "/token",
        registration_endpoint: base + "/register",
        token_endpoint_auth_methods_supported: ["none"],
      });
    case "/favicon.ico":
      res.writeHead(200, { "content-type": "image/x-icon" });
      res.end(Buffer.from([0, 0, 1, 0]));
      return;
    case "/mcp": {
      if (req.headers.authorization !== "Bearer fixture-access")
        return send(401, {});
      if (req.method === "DELETE") return send(200, {});
      let text = "";
      for await (const chunk of req) text += chunk;
      let m;
      try {
        m = JSON.parse(text);
      } catch {
        return send(405, {});
      }
      if (m.method === "initialize") {
        res.setHeader("mcp-session-id", "fixture-session");
        return send(200, {
          jsonrpc: "2.0",
          id: m.id,
          result: {
            protocolVersion: "2025-11-25",
            serverInfo: { name: "fixture", version: "1" },
            capabilities: { tools: {} },
          },
        });
      }
      return send(200, { jsonrpc: "2.0", id: m.id, result: { tools: [] } });
    }
    case "/token": {
      let body = "";
      for await (const chunk of req) body += chunk;
      const q = new URLSearchParams(body);
      assert.equal(q.get("resource"), base + "/mcp");
      assert.equal(q.get("client_id"), "fixture-client");
      assert.equal(
        createHash("sha256").update(q.get("code_verifier")).digest("base64url"),
        challenge,
      );
      return send(200, {
        access_token: "fixture-access",
        refresh_token: "fixture-refresh",
        token_type: "Bearer",
        expires_in: 3600,
      });
    }
    default:
      return send(404, {});
  }
}).listen(0, "127.0.0.1");
await once(auth, "listening");
base = "http://127.0.0.1:" + auth.address().port;
async function exercise(bin, i) {
  const dir = path.join(root, String(i));
  await mkdir(dir);
  const found = [];
  const env = await peerProvider(dir);
  for (const stage of ["login", "restart"])
    await withServer(
      path.resolve(bin),
      dir,
      async (db, _, peer) => {
        const rpc = await connect(peer);
        const call = async (tag, p = {}, ok = true) => {
          const x = await rpc.call(tag, p, 30000);
          assert.equal(x._tag, ok ? "Success" : "Failure", JSON.stringify(x));
          return x.value ?? x.cause;
        };
        try {
          const server = { server: "fixture" };
          const list = async () => found.push(await call("mcpGateway.servers"));
          if (stage === "login") {
            await call("server.updateSettings", {
              patch: {
                mcpServers: {
                  fixture: {
                    enabled: true,
                    transport: {
                      type: "http",
                      url: base + "/mcp",
                      headers: [],
                      oauth: { clientId: "fixture-client" },
                    },
                  },
                  local: {
                    enabled: true,
                    transport: {
                      type: "stdio",
                      command: "echo",
                      args: ["ok"],
                      env: [],
                    },
                  },
                },
              },
            });
            await list();
            found.push(await call("mcpGateway.serverIcons"));
            assert.ok(found.at(-1).icons.fixture.startsWith("data:image/"));
            found.push(await call("mcpGateway.signIn.start", server, false));
            await call("server.updateSettings", {
              patch: { mcpGatewayEnabled: true },
            });
            await list();
            const { authorizationUrl } = await call(
              "mcpGateway.signIn.start",
              server,
            );
            const u = new URL(authorizationUrl);
            assert.equal(u.origin, base);
            assert.equal(u.searchParams.get("code_challenge_method"), "S256");
            assert.equal(u.searchParams.get("client_id"), "fixture-client");
            challenge = u.searchParams.get("code_challenge");
            const cb = new URL(u.searchParams.get("redirect_uri"));
            cb.searchParams.set("state", "wrong");
            cb.searchParams.set("code", "fixture-code");
            found.push(
              await call(
                "mcpGateway.signIn.complete",
                { ...server, callbackUrl: cb.href },
                false,
              ),
            );
            cb.searchParams.set("state", u.searchParams.get("state"));
            const { signedInAt } = await call("mcpGateway.signIn.complete", {
              ...server,
              callbackUrl: cb.href,
            });
            assert.ok(Date.parse(signedInAt));
            await list();
          } else {
            await list();
            await call("projects.mutate", {
              type: "project.create",
              projectId: "p",
              commandId: "p",
              title: "Gateway",
              workspaceRoot: dir,
            });
            await call("orchestration.launchThread", {
              threadId: "agent",
              commandId: "launch",
              projectId: "p",
              title: "Gateway",
              modelSelection: { instanceId: "codex", model: "fixture" },
              runtimeMode: "full-access",
              interactionMode: "default",
              workspaceStrategy: { type: "root" },
              initialMessage: {
                messageId: "first",
                text: "first prompt",
                attachments: [],
              },
            });
            await until(
              () =>
                db
                  .prepare(
                    "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE status='running'",
                  )
                  .get(),
              "live provider",
            );
            const frames = (await readFile(env.T3GO_FIXTURE_LOG, "utf8"))
              .trim()
              .split("\n")
              .map(JSON.parse);
            const config = frames.find(([m]) => m === "thread/start")[1].config;
            const route = config["mcp_servers.fixture"];
            assert.equal(new URL(route.url).pathname, "/mcp/up/fixture");
            assert.ok(
              route.http_headers.Authorization !== "Bearer fixture-access",
            );
            const send = async (method, headers = {}) =>
              fetch(route.url, {
                method: "POST",
                headers: {
                  ...route.http_headers,
                  "content-type": "application/json",
                  ...headers,
                },
                body: JSON.stringify({ jsonrpc: "2.0", id: 1, method }),
              });
            const start = await send("initialize");
            assert.equal(start.status, 200);
            assert.equal(
              start.headers.get("mcp-session-id"),
              "fixture-session",
            );
            await start.text();
            for (const [headers, status] of [
              [{ "mcp-session-id": "fixture-session" }, 200],
              [{ "mcp-session-id": "other" }, 404],
              [{ origin: "http://example.invalid" }, 403],
              [{ Authorization: "Bearer invalid" }, 401],
            ]) {
              const reply = await send("tools/list", headers);
              assert.equal(reply.status, status);
              await reply.text();
            }
            await call("server.updateSettings", {
              patch: { mcpGatewayEnabled: false },
            });
            assert.equal((await send("tools/list")).status, 404);
            await call("mcpGateway.signOut", server);
            await list();
            assert.equal(found.at(-1).servers[0].signIn, "signed-out");
          }
        } finally {
          rpc.close();
        }
      },
      env,
    );
  return found;
}
try {
  const [ref, go] = process.argv.slice(2);
  assert.deepEqual(await exercise(go, 1), await exercise(ref, 0));
  console.log(
    "Gateway server inventory, PKCE callback, restart and sign-out matched.",
  );
} finally {
  auth.closeAllConnections();
  auth.close();
  await rm(root, { recursive: true, force: true });
}
