// Same populated projection over HTTP and WebSocket on both released protocols.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { firstFrame, withServer } from "./server-fixture.mjs";
import { thread } from "./thread-fixture.mjs";

const dir = await mkdtemp(join(tmpdir(), "t3-shell-wire-"));
try {
  const results = [];
  for (const [index, binary] of process.argv.slice(2).entries()) {
    const base = join(dir, String(index));
    await mkdir(base);
    results.push(await withServer(resolve(binary), base, async (db, http, auth) => {
      thread(db, "first");
      thread(db, "second");
      const observations = [];
      for (const compactShell of [false, true]) {
        for (const compactIds of [false, true]) {
          const flags = { compactShell, compactIds };
          const url = "/api/orchestration/shell?compactShell=" + Number(compactShell) + "&compactIds=" + Number(compactIds);
          const snapshot = await (await http(url)).json();
          const frame = await firstFrame(auth, "orchestration.subscribeShell", flags);
          assert.equal(frame.kind, "snapshot");
          assert.equal(snapshot.compactShell === true, compactShell);
          assert.equal(Array.isArray(snapshot.ids), compactIds);
          assert.equal(frame.compactShell, snapshot.compactShell);
          assert.deepEqual(frame.ids, snapshot.ids);
          assert.deepEqual(frame.snapshot.threads, snapshot.threads);
          observations.push(snapshot);
        }
      }
      return observations;
    }));
  }
  assert.equal(results.length, 2);
  assert.deepEqual(results[1], results[0]);
  console.log("Matched ordinary, compact and ID-interned shell snapshots over HTTP and WebSocket.");
} finally {
  await rm(dir, { recursive: true, force: true });
}
