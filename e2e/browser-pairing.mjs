// Run against t3go and optionally the pinned upstream executable.
import assert from "node:assert/strict";
import { once } from "node:events";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { withServer } from "./server-fixture.mjs";

const origin = "http://web.example:3773";
const descriptor = "/.well-known/t3/environment";

async function packaged(_, __, { base, cookie }) {
  async function request(path, options = {}) {
    const res = await fetch(base + path, { ...options, headers: { origin, ...options.headers } });
    assert.equal(res.headers.get("access-control-allow-origin"), "*", path);
    assert.equal(res.headers.get("access-control-allow-credentials"), null, path);
    return res;
  }
  assert.equal((await request(descriptor)).status, 200);
  const preflight = await request("/api/auth/websocket-ticket/rpc", {
    method: "OPTIONS",
    headers: { "access-control-request-method": "POST", "access-control-request-headers": "authorization,x-t3-orchestration-protocol" },
  });
  assert.equal(preflight.status, 204);
  assert.equal(preflight.headers.get("access-control-max-age"), "600");
  assert.equal(preflight.headers.get("access-control-allow-methods"), "GET, POST, OPTIONS");
  assert.equal(preflight.headers.get("access-control-allow-headers"), "authorization,b3,traceparent,content-type,content-encoding,dpop,if-none-match,if-modified-since,x-t3-orchestration-protocol");

  const mcp = await fetch(base + "/mcp", { method: "OPTIONS", headers: { origin } });
  assert.equal(mcp.status, 403);
  assert.equal(mcp.headers.get("access-control-allow-origin"), null);
  const ticketPath = "/api/auth/websocket-ticket/rpc";
  assert.equal((await request(ticketPath, { method: "POST", headers: { cookie } })).status, 401);

  const link = await fetch(base + "/api/auth/pairing-token", {
    method: "POST", headers: { cookie, "content-type": "application/json" }, body: "{}",
  });
  assert.equal(link.status, 200);
  const body = new URLSearchParams({
    grant_type: "urn:ietf:params:oauth:grant-type:token-exchange",
    subject_token_type: "urn:t3:params:oauth:token-type:environment-bootstrap",
    requested_token_type: "urn:ietf:params:oauth:token-type:access_token",
    subject_token: (await link.json()).credential,
  });
  const token = await request("/oauth/token", { method: "POST", body });
  assert.equal(token.status, 200);
  const headers = { authorization: "Bearer " + (await token.json()).access_token };
  const session = await request("/api/auth/session", { headers });
  assert.equal((await session.json()).authenticated, true);
  const ticket = await request(ticketPath, { method: "POST", headers });
  assert.equal(ticket.status, 200);
  const url = new URL("/ws?orchestrationProtocol=2", base.replace("http:", "ws:"));
  url.searchParams.set("wsTicket", (await ticket.json()).ticket);
  const ws = new WebSocket(url, { headers: { origin } });
  try {
    await once(ws, "open", { signal: AbortSignal.timeout(5000) });
    const reply = once(ws, "message", { signal: AbortSignal.timeout(5000) });
    ws.send(JSON.stringify({ _tag: "Request", id: 1, tag: "server.probe", payload: {}, headers: [] }));
    assert.equal(JSON.parse((await reply)[0].data).exit._tag, "Success");
  } finally {
    ws.close();
  }
}

const dev = { VITE_DEV_SERVER_URL: "http://localhost:5300", T3CODE_DEV_ALLOWED_ORIGINS: "https://dev.example" };
async function development(_, __, { base }) {
  for (const [source, allowed] of [[null, "*"], [dev.VITE_DEV_SERVER_URL, dev.VITE_DEV_SERVER_URL], ["t3code://app", "t3code://app"], ["https://dev.example", "https://dev.example"], [origin, null]]) {
    for (const method of ["GET", "OPTIONS"]) {
      const res = await fetch(base + descriptor, { method, headers: source ? { origin: source } : {} });
      assert.equal(res.status, method === "OPTIONS" ? 204 : 200);
      assert.equal(res.headers.get("access-control-allow-origin"), allowed);
      assert.equal(res.headers.get("access-control-allow-credentials"), source ? "true" : null);
      assert.ok(res.headers.get("vary")?.split(/,\s*/).includes("Origin"));
    }
  }
}

for (const binary of process.argv.slice(2)) {
  for (const [check, env] of [[packaged, {}], [development, dev]]) {
    const dir = await mkdtemp(join(tmpdir(), "t3-browser-pairing-"));
    try {
      await withServer(resolve(binary), dir, check, env);
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  }
  console.log("Browser pairing and development CORS passed:", binary);
}
