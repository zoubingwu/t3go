// Exercise paired-environment discovery using a descriptor server on loopback.
import assert from "node:assert/strict";
import { once } from "node:events";
import { access, mkdtemp, realpath, rm, writeFile } from "node:fs/promises";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { withServer, firstFrame } from "./server-fixture.mjs";

async function exercise(binary) {
  const home = await realpath(await mkdtemp(join(tmpdir(), "t3go-peer-links-")));
  try {
    return await withServer(binary, home, async (db, get, auth) => {
      const descriptor = await (await get("/.well-known/t3/environment")).json();
      const requests = [];
      let revocations = 0;
      const http = createServer(async (req, res) => {
        requests.push(req.url);
        assert.equal(req.headers.authorization, undefined);
        if (req.method === "POST") {
          assert.equal(req.url, "/oauth/mcp/revoke");
          let body = "";
          for await (const part of req) body += part;
          assert.equal(new URLSearchParams(body).get("token"), "test-peer-token");
          revocations++;
          res.end();
          return;
        }
        res.setHeader("content-type", "application/json");
        res.end(JSON.stringify({ ...descriptor, environmentId: "reachable", label: "New label" }));
      }).listen(0, "127.0.0.1");
      await once(http, "listening");
      const origin = "http://127.0.0.1:" + http.address().port;
      const records = {};
      const sample = async (name, tag, expected = "Success") => {
        const r = await firstFrame(auth, "peerLinks." + tag, {});
        assert.equal(r._tag, expected, JSON.stringify(r));
        return records[name] = JSON.parse(JSON.stringify(r).replaceAll(origin, "<peer>"));
      };
      try {
        await sample("empty list", "list");
        await sample("empty names", "names");
        const when = "2024-01-01T00:00:00.000Z", future = "2099-01-01T00:00:00.000Z";
        const add = (id, label, urls, expires = future, fenced = 1) =>
          db.prepare(`INSERT INTO peer_environment_links(environment_id,secret_name,label,urls_json,access,linked_at,expires_at,last_reached_at,last_error,fenced)
            VALUES(?,?,?,?,'read-only',?,?,?,?,?)`).run(id, "unused-" + id, label, JSON.stringify(urls), when, expires, null, null, fenced);
        add("reachable", "A", [origin]);
        add("wrong-id", "A", [origin]);
        add("no-address", "B", []);
        add("expired", "C", [origin], when);
        add("unfenced", "D", [origin], future, 0);
        const names = await sample("names before probe", "names");
        assert.deepEqual(names.value.links.map((v) => v.environmentId), ["reachable", "wrong-id", "no-address"]);
        assert.equal(requests.length, 0);
        const listed = await sample("address and expiry", "list");
        assert.deepEqual(listed.value.links.map((v) => v.status), ["reachable", "unreachable", "unreachable", "expired", "expired"]);
        assert(requests.every((v) => v === "/.well-known/t3/environment"));
        assert.equal(listed.value.links[0].label, "New label");
        await sample("renamed and reordered", "names");
        const grant = (scopes) => db.prepare("UPDATE auth_sessions SET scopes=?").run(JSON.stringify(scopes));
        grant(["orchestration:read"]);
        await sample("names for thread reader", "names");
        await sample("addresses require access read", "list", "Failure");
        grant(["access:read"]);
        await sample("list for access reader", "list");
        await sample("names require orchestration read", "names", "Failure");
        db.prepare("UPDATE peer_environment_links SET urls_json='broken' WHERE environment_id='no-address'").run();
        await sample("invalid stored addresses", "list", "Failure");
        for (const [name, field, val] of [
          ["addresses array required", "urls_json", "{}"],
          ["each address must be text", "urls_json", "[null]"],
          ["unknown access", "access", "owner"],
          ["invalid date", "expires_at", "tomorrow-ish"],
        ]) {
          db.prepare("UPDATE peer_environment_links SET urls_json='[]', access='read-only', expires_at=? WHERE environment_id='no-address'").run(future);
          db.prepare("UPDATE peer_environment_links SET " + field + "=? WHERE environment_id='no-address'").run(val);
          await sample(name, "list", "Failure");
        }
        db.exec("DELETE FROM peer_environment_links");
        let tries = 0;
        const alternate = createServer((req, res) => {
          tries++;
          const reply = tries === 1 ? null : { ...descriptor, environmentId: "retry", label: "Online" };
          res.writeHead(reply ? 200 : 503, { "content-type": "application/json" });
          res.end(JSON.stringify(reply));
        }).listen(0, "127.0.0.1");
        await once(alternate, "listening");
        try {
          const address = "http://127.0.0.1:" + alternate.address().port;
          add("retry", "Retry", [origin, address]);
          const probe = await firstFrame(auth, "peerLinks.list", {});
          assert.equal(probe._tag, "Success");
          assert.equal(probe.value.links[0].status, "reachable");
          assert.equal(tries, 2);
          records["retry on alternate address"] = probe.value.links[0].label;
          alternate.removeAllListeners("request");
          alternate.on("request", (_, res) => {
            res.writeHead(302, { location: origin + "/redirected" });
            res.end();
          });
          db.prepare("UPDATE peer_environment_links SET urls_json=?").run(JSON.stringify([address]));
          const denied = await firstFrame(auth, "peerLinks.list", {});
          assert.equal(denied.value.links[0].status, "unreachable");
          assert(!requests.includes("/redirected"));
          records["redirect"] = denied.value.links[0].status;
        } finally {
          alternate.closeAllConnections();
          await new Promise((done) => alternate.close(done));
        }
        const remove = async (label, p) => records[label] = await firstFrame(auth, "peerLinks.unlink", p);
        add("reachable", "Saved", [origin]);
        const key = join(home, "userdata", "secrets", "unused-reachable.bin");
        await writeFile(key, "test-peer-token", { mode: 0o600 });
        assert.equal((await remove("removal requires write", {environmentId:"reachable"}))._tag, "Failure");
        grant(["access:write"]);
        assert.equal((await remove("missing identifier", {}))._tag, "Failure");
        assert.deepEqual((await remove("end peer session", {environmentId:"reachable"})).value, {removed:true, endedThere:true});
        await assert.rejects(access(key), {code:"ENOENT"});
        assert.deepEqual((await remove("repeat removal", {environmentId:"reachable"})).value, {removed:false, endedThere:false});
        add("foreign", "Foreign", [origin]);
        await writeFile(join(home,"userdata/secrets/unused-foreign.bin"),"test-peer-token");
        assert.deepEqual((await remove("mismatched identity", {environmentId:"foreign"})).value, {removed:true, endedThere:false});
        assert.equal(revocations, 1);
        add("lost", "Lost credential", [origin]);
        assert.deepEqual((await remove("missing credential", {environmentId:"lost"})).value, {removed:true, endedThere:false});
        add("corrupt","Bad name",[]);
        db.prepare("UPDATE peer_environment_links SET secret_name='bad/name' WHERE environment_id='corrupt'").run();
        assert.equal((await remove("invalid stored secret name", {environmentId:"corrupt"}))._tag, "Failure");
        assert.equal(db.prepare("SELECT 1 FROM peer_environment_links WHERE environment_id='corrupt'").get(), undefined);
        return records;
      } finally {
        http.closeAllConnections();
        await new Promise((done) => http.close(done));
      }
    });
  } finally {
    await rm(home, { recursive: true, force: true });
  }
}
const [official, native] = process.argv.slice(2).map((p) => resolve(p));
const reference = await exercise(official);
assert.deepEqual(await exercise(native), reference);
console.log(Object.keys(reference).length + " linked-environment RPC observations matched.");
