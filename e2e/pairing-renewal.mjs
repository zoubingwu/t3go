// Exercise device-bound pairing against t3go and the pinned official release.
import assert from "node:assert/strict";
import { createHash, createHmac, generateKeyPairSync, randomBytes, randomUUID, sign } from "node:crypto";
import { once } from "node:events";
import { mkdir, mkdtemp, readdir, rm, writeFile } from "node:fs/promises";
import { setTimeout as delay } from "node:timers/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { binaryRelease, withServer } from "./server-fixture.mjs";

const accessType = "urn:ietf:params:oauth:token-type:access_token";
const bootstrapType = "urn:t3:params:oauth:token-type:environment-bootstrap";
const day = 86400000;
const encode = (value) => Buffer.from(JSON.stringify(value)).toString("base64url");

function device() {
  const { privateKey, publicKey } = generateKeyPairSync("ec", { namedCurve: "P-256" });
  const header = encode({ alg: "ES256", typ: "dpop+jwt", jwk: publicKey.export({ format: "jwk" }) });
  return (htm, htu, token) => {
    const ath = token && createHash("sha256").update(token).digest("base64url");
    const payload = encode({ htm, htu, iat: Math.floor(Date.now() / 1000), jti: randomUUID(), ath });
    const input = header + "." + payload;
    const signature = sign("sha256", Buffer.from(input), { key: privateKey, dsaEncoding: "ieee-p1363" });
    return input + "." + signature.toString("base64url");
  };
}

async function exercise(db, { base, cookie }, signingKey, markerDir) {
  const signer = device();
  const tokenURL = base + "/oauth/token";
  function exchange(subject_token, subject_token_type, dpop = signer("POST", tokenURL), scope) {
    const body = new URLSearchParams({
      grant_type: "urn:ietf:params:oauth:grant-type:token-exchange",
      requested_token_type: accessType, subject_token_type, subject_token,
    });
    if (scope) body.set("scope", scope);
    return fetch(tokenURL, { method: "POST", headers: { dpop }, body });
  }
  function pairedRequest(path, method, token) {
    return fetch(base + path, {
      method, headers: { authorization: "DPoP " + token, dpop: signer(method, base + path, token) },
    });
  }

  const descriptor = await (await fetch(base + "/.well-known/t3/environment")).json();
  assert.equal(descriptor.capabilities.accessTokenRenewal, true);
  const issue = await fetch(base + "/api/auth/pairing-token", {
    method: "POST", headers: { cookie, "content-type": "application/json" }, body: "{}",
  });
  assert.equal(issue.status, 200);
  const { credential } = await issue.json();
  const bootstrapProof = signer("POST", tokenURL);
  const paired = await exchange(credential, bootstrapType, bootstrapProof, "orchestration:read");
  assert.equal(paired.status, 200);
  const { access_token: token, token_type, expires_in } = await paired.json();
  assert.equal(token_type, "DPoP");
  assert.ok(expires_in > 3590 && expires_in <= 3600);
  assert.equal((await exchange(credential, bootstrapType)).status, 401);
  const claims = JSON.parse(Buffer.from(token.split(".")[0], "base64url"));
  if (markerDir) {
    // t3go records the successful bootstrap proof. The rejected grant adds no marker.
    const markers = (await readdir(markerDir)).filter(name => name.startsWith("dpop-proof-") && name.endsWith(".bin"));
    const { jti } = JSON.parse(Buffer.from(bootstrapProof.split(".")[1], "base64url"));
    const digest = createHash("sha256").update(claims.jkt + ":" + jti).digest("base64url");
    assert.deepEqual(markers, [`dpop-proof-${digest}.bin`]);
  }
  const state = await (await pairedRequest("/api/auth/session", "GET", token)).json();
  assert.equal(state.sessionMethod, "dpop-access-token");
  const id = state.sessionId;
  const expiry = () => Date.parse(db.prepare("SELECT expires_at FROM auth_sessions WHERE session_id=?").get(id).expires_at);
  const setExpiry = (time) => db.prepare("UPDATE auth_sessions SET expires_at=? WHERE session_id=?").run(new Date(time).toISOString(), id);
  assert.ok(Math.abs(expiry() - Date.now() - 30 * day) < 10000);

  const ticketPath = "/api/auth/websocket-ticket/rpc";
  const ticketRes = await pairedRequest(ticketPath, "POST", token);
  assert.equal(ticketRes.status, 200);
  const { ticket } = await ticketRes.json();
  const wsURL = new URL("/ws?orchestrationProtocol=2", base.replace("http:", "ws:"));
  wsURL.searchParams.set("wsTicket", ticket);
  wsURL.searchParams.set("dpop", signer("GET", base + "/ws", ticket));
  const firstDeadline = Date.now() + 4000;
  setExpiry(firstDeadline);
  const ws = new WebSocket(wsURL);
  try {
    await once(ws, "open", { signal: AbortSignal.timeout(5000) });
    const pong = once(ws, "message", { signal: AbortSignal.timeout(5000) });
    ws.send(JSON.stringify({ _tag: "Ping" }));
    assert.equal(JSON.parse((await pong)[0].data)._tag, "Pong");

    // Advance the token's age inside this fixture without changing the host clock.
    const past = encode({ ...claims, iat: claims.iat - day, exp: claims.exp - day });
    const expiredToken = past + "." + createHmac("sha256", signingKey).update(past).digest("base64url");
    assert.equal((await pairedRequest(ticketPath, "POST", expiredToken)).status, 401);
    assert.equal((await exchange(expiredToken, accessType, device()("POST", tokenURL))).status, 401);
    const proof = signer("POST", tokenURL);
    const renewed = await exchange(expiredToken, accessType, proof);
    assert.equal(renewed.status, 200);
    const fresh = await renewed.json();
    assert.equal(fresh.scope, "orchestration:read");
    assert.equal(fresh.token_type, "DPoP");
    assert.equal((await (await pairedRequest("/api/auth/session", "GET", fresh.access_token)).json()).sessionId, id);
    assert.ok(Math.abs(expiry() - Date.now() - 30 * day) < 10000);
    assert.equal((await exchange(expiredToken, accessType, proof)).status, 401);

    await delay(Math.max(0, firstDeadline - Date.now()) + 100);
    const stillOpen = once(ws, "message", { signal: AbortSignal.timeout(5000) });
    ws.send(JSON.stringify({ _tag: "Ping" }));
    assert.equal(JSON.parse((await stillOpen)[0].data)._tag, "Pong");

    setExpiry(Date.now() - day);
    assert.equal((await exchange(fresh.access_token, accessType)).status, 401);
    setExpiry(Date.now() + day);
    const revoke = await fetch(base + "/api/auth/clients/revoke", {
      method: "POST", headers: { cookie, "content-type": "application/json" }, body: JSON.stringify({ sessionId: id }),
    });
    assert.equal((await revoke.json()).revoked, true);
    assert.equal((await exchange(fresh.access_token, accessType)).status, 401);
  } finally {
    ws.close();
  }
}

for (const binary of process.argv.slice(2)) {
  const dir = await mkdtemp(join(tmpdir(), "t3-pairing-renewal-"));
  try {
    const secrets = join(dir, "userdata", "secrets");
    const signingKey = randomBytes(32);
    await mkdir(secrets, { recursive: true });
    await writeFile(join(secrets, "server-signing-key.bin"), signingKey, { mode: 0o600 });
    const executable = resolve(binary);
    const markerDir = binaryRelease(executable).banner.startsWith("t3go ") ? secrets : undefined;
    await withServer(executable, dir, (db, _, server) => exercise(db, server, signingKey, markerDir));
    console.log("Device pairing and renewal passed:", binary);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
