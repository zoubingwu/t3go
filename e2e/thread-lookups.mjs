// Run with absolute paths to the released t3 executable and the t3go build.
import assert from "node:assert/strict";
import { at, thread } from "./thread-fixture.mjs";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtemp, rm } from "node:fs/promises";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { setTimeout as delay } from "node:timers/promises";

const methods = [
  "orchestration.getThreadTitles",
  "orchestration.getThreadLinkMetadata",
];
const [official, ported] = process.argv.slice(2);
assert.ok(official && ported, "provide the official and Go binary paths");
const validCases = [
  [],
  ["absent"],
  ["active"],
  ["archived", "deleted", "absent"],
  ["active", "active", "archived"],
  ["  active\t"],
  Array(4096).fill("archived"),
];

const invalidCases = [undefined, null, 9, [""], [3], ["valid", "  "]];
const cases = [...validCases, ...invalidCases];

async function availablePort() {
  const listener = net.createServer();
  listener.listen(0, "127.0.0.1");
  await once(listener, "listening");
  const port = listener.address().port;
  await new Promise((resolve) => listener.close(resolve));
  return port;
}

function seed(dir) {
  const db = new DatabaseSync(path.join(dir, "userdata/statev2.sqlite"));
  try {
    db.exec("PRAGMA busy_timeout=5000");
    const insert = db.prepare(`INSERT INTO orchestration_v2_projection_threads
      (thread_id,project_id,title,default_provider,runtime_mode,interaction_mode,
       created_at,updated_at,archived_at,deleted_at,payload_json)
      VALUES (?, 'p1', ?, 'codex', 'approval-required', 'default', ?, ?, ?, ?, ?)`);
    const at = "2026-11-15T12:00:00.000Z";
    for (const id of ["active", "archived", "deleted"]) {
      const title = "\u6807\u9898 " + id;
      insert.run(
        id,
        title,
        at,
        at,
        id === "archived" ? at : null,
        id === "deleted" ? at : null,
        JSON.stringify({ id, title, projectId: "p1" }),
      );
    }
    const patch =
      db.prepare(`UPDATE orchestration_v2_projection_threads SET archived_at=?,deleted_at=?,
      payload_json=json_set(payload_json,'$.worktreePath',?,'$.lineage',json(?),'$.archivedAt',?,'$.deletedAt',?) WHERE thread_id=?`);
    for (const [id, worktree, root, parent, relationship] of [
      ["a", "/Work/X/", "a", null, null],
      ["b", "/work/X", "a", "a", "fork"],
      ["nested", "/Work/X", "a", "b", "subagent"],
      ["old", "/Work/X", "a", "a", "fork"],
      ["removed", "/Work/X", "a", "a", "fork"],
      ["win", "C:/WORK/app/", "win", null, null],
      ["unc", String.raw`\\server\Share\APP`, "unc", null, null],
      ["other", "/Work/X", "other", null, null],
      ["drive", "C:/", "drive", null, null],
      ["bare", "C:", "bare", null, null],
    ]) {
      thread(db, id);
      const archived = id === "old" ? at : null,
        deleted = id === "removed" ? at : null;
      patch.run(
        archived,
        deleted,
        worktree,
        JSON.stringify({
          rootThreadId: root,
          parentThreadId: parent,
          relationshipToParent: relationship,
        }),
        archived,
        deleted,
        id,
      );
    }
  } finally {
    db.close();
  }
}

async function run(binary) {
  const dir = await mkdtemp(path.join(os.tmpdir(), "t3go-thread-lookup-"));
  const port = await availablePort();
  const base = "http://127.0.0.1:" + port;
  const child = spawn(
    binary,
    ["serve", "--base-dir", dir, "--port", String(port), "--host", "127.0.0.1"],
    {
      cwd: dir,
      stdio: ["ignore", "pipe", "pipe"],
      env: {
        ...process.env,
        T3CODE_HOME: dir,
        T3CODE_TELEMETRY_ENABLED: "false",
        DO_NOT_TRACK: "1",
      },
    },
  );
  const exited = once(child, "exit");
  let output = "";
  for (const stream of [child.stdout, child.stderr]) {
    stream.on("data", (data) => {
      output = (output + data).slice(-65536);
    });
  }
  let socket;
  try {
    let credential;
    for (let i = 0; i < 300; i++) {
      credential = output.match(/\/pair#token=([a-zA-Z0-9_-]+)/)?.[1];
      if (credential) break;
      assert.equal(child.exitCode, null, "server exited before pairing");
      await delay(50);
    }
    assert.ok(credential, "server did not issue pairing URL");
    const login = await fetch(base + "/api/auth/browser-session", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ credential }),
    });
    assert.equal(login.status, 200);
    const cookie = login.headers.getSetCookie()[0].split(";")[0];
    const ticketResponse = await fetch(
      base + "/api/auth/websocket-ticket/rpc",
      {
        method: "POST",
        headers: { cookie },
      },
    );
    assert.equal(ticketResponse.status, 200);
    const { ticket } = await ticketResponse.json();
    socket = new WebSocket(
      base.replace("http:", "ws:") +
        "/ws?orchestrationProtocol=2&wsTicket=" +
        encodeURIComponent(ticket),
    );
    await once(socket, "open", { signal: AbortSignal.timeout(10000) });
    seed(dir);
    const results = [];
    async function request(tag, payload, select = (exit) => exit) {
      const id = results.length + 1;
      const event = once(socket, "message", {
        signal: AbortSignal.timeout(10000),
      });
      socket.send(
        JSON.stringify({ _tag: "Request", id, tag, payload, headers: [] }),
      );
      const [message] = await event;
      const frame = JSON.parse(message.data);
      assert.equal(frame.requestId, id);
      results.push(select(frame.exit));
      return frame.exit;
    }
    for (const method of methods) {
      for (const threadIds of cases) {
        const response = await request(method, { threadIds });
        assert.equal(
          response._tag,
          validCases.includes(threadIds) ? "Success" : "Failure",
          method,
        );
      }
    }
    for (const [tag, field, values] of [
      [
        "orchestration.getThreadFamily",
        "threadId",
        [
          "a",
          "nested",
          "old",
          "removed",
          "missing",
          "  b ",
          null,
          "  ",
          7,
          undefined,
        ],
      ],
      [
        "orchestration.getWorktreeThreadIds",
        "worktreePath",
        [
          "/Work/X/",
          "/work/X",
          "/work/x",
          " c:\\work\\app ",
          String.raw`\\SERVER\share\app`,
          "C:///",
          "C:",
          "??",
          null,
          "",
          4,
          undefined,
        ],
      ],
    ]) {
      for (const value of values) {
        const response = await request(tag, { [field]: value });
        assert.equal(
          response._tag,
          typeof value === "string" && value.trim() ? "Success" : "Failure",
          tag + " " + value,
        );
        if (field === "threadId" && response.value) {
          assert.deepEqual(
            response.value.threads.map((t) => t.id),
            value === "missing" ? [] : ["a", "b", "nested"],
          );
        }
        if (field === "worktreePath" && value === "/Work/X/")
          assert.deepEqual(response.value.threadIds, ["a", "nested", "other"]);
      }
    }
    await request("server.getConfig", {}, ({ value }) => {
      const { capabilities } = value.environment;
      const flags = [
        value.shellThreadFamilies,
        value.shellOlderSettled,
        value.threadLinkMetadata,
        capabilities.shellThreadFamilies,
        capabilities.shellOlderSettled,
      ];
      assert.deepEqual(flags, [true, true, true, true, true]);
      return flags;
    });
    return results;
  } finally {
    socket?.close();
    if (child.exitCode === null && child.signalCode === null) {
      child.kill("SIGTERM");
      const timeout = setTimeout(() => child.kill("SIGKILL"), 10000);
      try {
        await exited;
      } finally {
        clearTimeout(timeout);
      }
    }
    await rm(dir, { recursive: true, force: true });
  }
}
const reference = await run(official);
assert.deepEqual(reference[3].value, { archived: "\u6807\u9898 archived" });
assert.deepEqual(reference[cases.length + 2].value, {
  active: { title: "\u6807\u9898 active", projectId: "p1" },
});
assert.deepEqual(await run(ported), reference);
console.log(
  "Passed " +
    reference.length +
    " paired RPC comparisons against the official server.",
);
