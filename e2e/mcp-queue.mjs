// Use a client registered and approved through the public MCP OAuth endpoints.
import assert from "node:assert/strict";
import { thread } from "./thread-fixture.mjs";
import { addRun, message } from "./queue-fixture.mjs";

export async function queueChecks({ db, base, token, level }) {
  const name = "t3_queue",
    tid = "mcp:queue-fixture",
    records = [];
  const call = async (label, args, headers = {}) => {
    const method = "tools/call",
      version = "2026-07-28",
      ns = "io.modelcontextprotocol/";
    const r = await fetch(base + "/mcp", {
      method: "POST",
      headers: {
        authorization: "Bearer " + token,
        accept: "application/json, text/event-stream",
        "content-type": "application/json",
        "mcp-protocol-version": version,
        "mcp-method": method,
        "mcp-name": name,
        ...headers,
      },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        method,
        params: {
          name,
          arguments: args,
          _meta: { [ns + "protocolVersion"]: version, [ns + "clientCapabilities"]: {} },
        },
      }),
    });
    assert.equal(r.status, 200);
    const { result } = await r.json();
    delete result._meta;
    if (result.structuredContent?.sequence !== undefined) {
      const seq = result.structuredContent.sequence;
      assert.equal(JSON.parse(result.content[0].text).sequence, seq);
      const row = db
        .prepare("SELECT command_id FROM orchestration_events WHERE sequence=? AND stream_id=?")
        .get(seq, tid);
      assert.match(row.command_id, /^mcp:[\w-]{36}$/);
      const events = db
        .prepare("SELECT event_type FROM orchestration_events WHERE command_id=? ORDER BY sequence")
        .all(row.command_id);
      records.push([label, events.map((e) => e.event_type)]);
    } else records.push([label, result]);
    return result;
  };
  thread(db, tid);
  try {
    for (const [i, id, pos] of [
      [1, "a", 3],
      [2, "b", 1],
      [3, "c", 2],
      [4, "gap", 4],
      [5, "done", 5],
    ]) {
      addRun(db, tid, id, i, id === "done" ? "completed" : "queued", {
        queueHeld: true,
        queuePosition: pos,
      });
      if (id !== "gap")
        message(db, tid, id, { text: id === "c" ? "🤖".repeat(16001) : "queued " + id });
    }
    for (const args of [
      {},
      { action: null },
      { action: "bad" },
      { action: false, threadId: 25 },
      { action: "read", text: "x".repeat(100001) },
      { action: "edit", text: 3 },
      { action: "list", bad: 1 },
      { action: "list", cursor: -1 },
      { action: "list", limit: null, threadId: tid },
      { action: "list" },
      { action: "read", threadId: "missing" },
      { action: "list", threadId: "queue-fixture" },
      { action: "list", environmentId: "other" },
    ])
      await call("queue args " + records.length, args);
    const q = (action, fields = {}, headers) =>
      call("queue " + level + " " + records.length, { threadId: tid, action, ...fields }, headers);
    const listed = await q("list");
    assert.deepEqual(
      listed.structuredContent.items.map((i) => i.queuedRunId),
      ["b", "c", "a"],
    );
    assert.equal(Array.from(listed.structuredContent.items[1].text).length, 1000);
    for (const args of [
      { cursor: 1, limit: 1 },
      { cursor: 3, limit: 1 },
      { cursor: 4 },
      { limit: 101 },
    ])
      await q("list", args);
    const full = await q("read", { queuedRunId: "c" });
    assert.equal(Array.from(full.structuredContent.text).length, 16000);
    for (const id of [null, "gap", "done", "absent"]) await q("read", { queuedRunId: id });
    for (const [action, fields] of [
      ["reorder", {}],
      ["edit", { queuedRunId: "a" }],
      ["promote_to_steer", { queuedRunId: "a" }],
      ["cancel", { queuedRunId: "absent" }],
      ["edit", { queuedRunId: "a", text: "/logout" }],
      ["edit", { queuedRunId: "a", text: "  " }],
      ["edit", { queuedRunId: "a", text: "changed" }],
      ["reorder", { queuedRunId: "a" }],
      ["reorder", { queuedRunId: "a", beforeRunId: null }],
      ["reorder", { queuedRunId: "a", beforeRunId: "b" }],
      ["cancel", { queuedRunId: "b" }],
      ["cancel", { queuedRunId: "b" }],
    ])
      await q(action, fields);
    await q("cancel", { queuedRunId: "a" }, { "t3-mode-limit": "full-access/plan" });
    const final = await q("list");
    if (level === "full-access") {
      assert.equal(final.structuredContent.items[0].text, "changed");
      assert.equal(
        final.structuredContent.items.some((i) => i.queuedRunId === "b"),
        false,
      );
    } else assert.deepEqual(final.structuredContent, listed.structuredContent);
    return records;
  } finally {
    db.prepare("DELETE FROM orchestration_events WHERE stream_id=?").run(tid);
    db.prepare("DELETE FROM orchestration_command_receipts WHERE aggregate_id=?").run(tid);
    for (const table of ["messages", "runs", "threads"])
      db.prepare("DELETE FROM orchestration_v2_projection_" + table + " WHERE thread_id=?").run(
        tid,
      );
  }
}
