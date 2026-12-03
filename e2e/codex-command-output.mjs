// Drive the provider through its normal app-server protocol and observe the owner RPC.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rename, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { withServer, connect, until } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";

async function checkFileChanges(db, threadId, emit, call) {
  const start = 1782622445000;
  const change = (type, path, diff, to = null) => ({
    path,
    kind: type === "update" ? { type, move_path: to } : { type },
    diff,
  });
  const cases = [
    ["none", "completed", []],
    ["single", "completed", [change("add", "single.txt", "a single line")]],
    [
      "multiple",
      "completed",
      [
        change("add", 'quote".txt', "<one>\n&two\n"),
        change("delete", "empty.txt", ""),
        change("update", "old name", "@@ -1 +1 @@\n-a\n+b", "new name"),
        change("update", "headers", "--- a/headers\n+++ b/headers\n@@ -1 +1 @@\n-a\n+b"),
        change("update", "ready", "diff --git a/ready b/ready\n--- a/ready\n+++ b/ready\n"),
      ],
    ],
    ["refused", "declined", [change("update", "doc", "--- a/doc\n+++ b/doc\n")]],
    ["error", "failed", [change("delete", "file", "some text")]],
  ];
  const batch = [];
  for (const [id, status, changes] of cases) {
    const item = { id, type: "fileChange", changes };
    batch.push(
      {
        method: "item/started",
        params: { startedAtMs: start, item: { ...item, status: "inProgress" } },
      },
      { method: "item/completed", params: { completedAtMs: start + 1, item: { ...item, status } } },
    );
  }
  await emit(...batch);
  const key = (id) => "turn-item:provider:codex:native-item:" + id;
  await until(
    () =>
      db
        .prepare("SELECT 1 FROM orchestration_v2_projection_turn_items WHERE turn_item_id=?")
        .get(key("error")),
    "file change batch",
  );
  const observed = [];
  for (const [id] of cases) {
    const itemId = key(id);
    const { item } = await call("orchestration.getTurnItem", { threadId, itemId });
    if (id === "none") {
      assert.equal(item, null);
      continue;
    }
    assert.equal(item.type, "file_change");
    assert.equal(item.startedAt, new Date(start).toISOString());
    const events = db
      .prepare(
        "SELECT event_type FROM orchestration_events WHERE stream_id=? AND json_extract(payload_json,'$.id') IN (?,?) ORDER BY sequence",
      )
      .all(threadId, itemId, item.nodeId)
      .map((v) => v.event_type);
    assert.deepEqual(events, ["node.updated", "turn-item.updated"]);
    if (id === "multiple") assert.ok(item.diffStr.includes("No newline at end of file"));
    observed.push([item.fileName, item.diffStr, item.changes, item.status, item.ordinal]);
  }
  return observed;
}

async function run(binary, terminalStatus) {
  const dir = await mkdtemp(join(tmpdir(), "t3-command-stream-"));
  try {
    const env = await peerProvider(dir);
    const gate = env.T3GO_FIXTURE_GATE;
    const emit = async (...messages) => {
      await writeFile(gate + "-tmp", JSON.stringify(messages));
      await rename(gate + "-tmp", gate + "-notifications");
    };
    return await withServer(
      binary,
      dir,
      async (db, get, auth) => {
        const c = await connect(auth);
        try {
          const threadId = "cmd-out",
            workspaceRoot = join(dir, "work");
          await mkdir(workspaceRoot);
          const call = async (tag, payload) => {
            const res = await c.call(tag, payload);
            assert.equal(res._tag, "Success", JSON.stringify(res));
            return res.value;
          };
          await call("projects.mutate", {
            type: "project.create",
            projectId: "p",
            commandId: "project",
            title: "project",
            workspaceRoot,
          });
          await call("orchestration.launchThread", {
            threadId,
            commandId: "launch",
            projectId: "p",
            title: "commands",
            modelSelection: { instanceId: "codex", model: "fixture" },
            runtimeMode: "auto",
            interactionMode: "default",
            workspaceStrategy: { type: "root" },
            initialMessage: { messageId: "first", text: "trace stdout", attachments: [] },
          });
          const providerTurn = await until(
            () =>
              db
                .prepare(
                  "SELECT provider_turn_id FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND status='running'",
                )
                .get(threadId),
            "native turn accepted",
          );
          const native = "cmd/α",
            itemId = "turn-item:provider:codex:native-item:" + encodeURIComponent(native);
          const item = {
            type: "commandExecution",
            id: native,
            command: "pwd",
            cwd: workspaceRoot,
            processId: "42",
            source: "unifiedExecStartup",
            status: "inProgress",
            commandActions: [{ type: "unknown", command: "pwd" }],
            aggregatedOutput: null,
            exitCode: null,
            durationMs: null,
          };
          const read = () =>
            JSON.parse(
              db
                .prepare(
                  "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='command_execution' AND json_extract(payload_json,'$.input')='pwd'",
                )
                .get(threadId)?.payload_json ?? "null",
            );
          const providerStart = 1782622445000;
          await emit({ method: "item/started", params: { startedAtMs: providerStart, item } });
          const first = await until(read, "command item started");
          assert.equal(first.id, itemId);
          assert.equal(first.startedAt, new Date(providerStart).toISOString());
          assert.equal(first.providerTurnId, providerTurn.provider_turn_id);
          const project = (v) => ({
            id: v.id,
            nodeId: v.nodeId,
            type: v.type,
            status: v.status,
            ordinal: v.ordinal,
            title: v.title,
            ref: v.nativeItemRef,
            started: !!v.startedAt,
            completed: !!v.completedAt,
            completionWake: v.completionWake,
            input: v.input,
            output: v.output,
            exitCode: v.exitCode,
          });
          const rows = [project(first)];
          const subscribe = () =>
            c.stream("orchestration.subscribeCommandOutput", { threadId, itemId });
          const early = subscribe();
          await until(() => early.list.length, "initial output");
          const delta = (delta) => ({
            method: "item/commandExecution/outputDelta",
            params: { itemId: native, delta },
          });
          const pendingSearch = {
            type: "webSearch",
            id: "search-pending",
            query: " term ",
            action: { type: "search", queries: [" term ", "other", ""], query: "term" },
          };
          await emit({
            method: "item/started",
            params: { startedAtMs: providerStart, item: pendingSearch },
          });
          const searchStatus = (id) =>
            db
              .prepare(
                "SELECT status FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND turn_item_id=?",
              )
              .get(threadId, "turn-item:provider:codex:native-item:" + id)?.status;
          const searchDetail = async (id) =>
            (
              await call("orchestration.getTurnItem", {
                threadId,
                itemId: "turn-item:provider:codex:native-item:" + id,
              })
            ).item;
          await until(() => searchStatus("search-pending") === "running", "running search");
          assert.deepEqual((await searchDetail("search-pending")).patterns, ["term", "other"]);
          if (terminalStatus) {
            await emit(delta("still running"));
            await until(() => early.list.length === 2, "open command has output");
            const nativeTurn = JSON.parse(
              db
                .prepare(
                  "SELECT payload_json FROM orchestration_v2_projection_provider_turns WHERE provider_turn_id=?",
                )
                .get(first.providerTurnId).payload_json,
            ).nativeTurnRef.nativeId;
            const turn = {
              id: nativeTurn,
              items: [],
              status: terminalStatus,
              error:
                terminalStatus === "failed"
                  ? { message: "fixture failed", codexErrorInfo: null, additionalDetails: null }
                  : null,
            };
            await emit({ method: "turn/completed", params: { turn } });
            await until(() => early.exit(), "unfinished command terminalized on " + terminalStatus);
            const last = read();
            assert.equal(last.status, terminalStatus);
            const replay = subscribe();
            await until(() => replay.exit(), "terminalized command replayed");
            await until(
              () => searchStatus("search-pending") === terminalStatus,
              "unfinished search " + terminalStatus,
            );
            return {
              item: project(last),
              frames: early.list,
              replay: replay.list,
              exit: early.exit(),
            };
          }
          await emit(delta("old text\r\x1b[31mfirst \x1b7\x1b["));
          await until(() => early.list.length === 2, "first live output");
          const late = subscribe();
          await until(() => late.list.length, "cached tail");
          await emit(delta("0mline\n"));
          await until(
            () => late.list.length === 2 && early.list.length === 3,
            "second live output",
          );
          await emit({
            method: "item/completed",
            params: {
              completedAtMs: Date.now(),
              item: {
                ...item,
                status: "completed",
                aggregatedOutput: "final result\n",
                exitCode: 0,
                durationMs: 100,
              },
            },
          });
          await until(() => early.exit() && late.exit(), "both subscribers finished");
          const last = read();
          assert.equal(last.startedAt, first.startedAt);
          rows.push(project(last));
          const node = JSON.parse(
            db
              .prepare("SELECT payload_json FROM orchestration_v2_projection_nodes WHERE node_id=?")
              .get(last.nodeId).payload_json,
          );
          assert.equal(node.rootNodeId, node.parentNodeId);
          const replay = subscribe();
          await until(() => replay.exit(), "settled history");
          const nextNative = "cmd-other",
            nextId = "turn-item:provider:codex:native-item:" + nextNative;
          const next = { ...item, id: nextNative };
          await emit({ method: "item/started", params: { startedAtMs: Date.now(), item: next } });
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_projection_turn_items WHERE turn_item_id=?",
                )
                .get(nextId),
            "second command",
          );
          const slow = c.stream("orchestration.subscribeCommandOutput", {
            threadId,
            itemId: nextId,
          });
          await until(() => slow.list.length, "second running frame");
          const burst = "a".repeat(18 * 1024) + "\n";
          await emit({
            method: "item/commandExecution/outputDelta",
            params: { itemId: nextNative, delta: burst },
          });
          await until(() => slow.list.length === 2, "overflow replaces pending appends");
          assert.deepEqual(slow.list[1], {
            kind: "replace",
            text: burst,
            truncated: false,
            running: true,
          });
          await emit({
            method: "item/completed",
            params: { completedAtMs: Date.now(), item: { ...next, status: "failed", exitCode: 1 } },
          });
          await until(() => slow.exit(), "finish without aggregate");
          assert.equal(slow.list.at(-1).text, burst);
          const after = c.stream("orchestration.subscribeCommandOutput", {
            threadId,
            itemId: nextId,
          });
          await until(() => after.exit(), "retained result");
          assert.deepEqual(after.list, [slow.list.at(-1)]);
          const eventRows = db
            .prepare(
              "SELECT event_type,metadata_json FROM orchestration_events WHERE stream_id=? AND json_extract(payload_json,'$.id') IN (?,?) ORDER BY sequence",
            )
            .all(threadId, itemId, last.nodeId);
          const events = eventRows.map((e) => [
            e.event_type,
            ...Object.keys(JSON.parse(e.metadata_json)).sort(),
          ]);
          const searches = [];
          for (const [index, action] of [
            { type: "other" },
            { type: "openPage", url: "https://example.com/" },
            { type: "findInPage", url: "https://example.com/", pattern: " needle " },
            null,
          ].entries()) {
            const id = "search-" + index;
            await emit({
              method: "item/completed",
              params: {
                completedAtMs: Date.now(),
                item: { type: "webSearch", id, query: index === 3 ? "  " : "needle", action },
              },
            });
            await until(() => searchStatus(id) === "completed", "completed search " + index);
            const result = await searchDetail(id);
            searches.push([result.type, result.status, result.patterns ?? null]);
          }
          const fileChanges = await checkFileChanges(db, threadId, emit, call);
          const display = [];
          const samples = [
            "old progress\r\x1b[2Knew progress\n",
            "\x1b[1;31mred\nsecond\x1b[22;39m default",
            "abc\nxyz\x1b[1A\rA\x1b[2C!\x1b[1B\x1b[1Gend",
            "\u754c\u5bbd\r\x1b[2G?e\u0301",
            "before\x1b]0;window title\x07after\x1bPignored\x1b\\!",
            "a\x1b[38:2::125:5:200mb\x1b[48;5;123mc\x1b[0md",
            "one\nsecond\x1b[2Jafter",
            "start\x1b[38;2:255:0:0;1mRGB\x1b[22;39mend",
            "a\nwide\x1b[1:2A?\x1b[1$K!\x1b[2Gz",
            "ab\x1b7\ncd\x1b8X",
            "a".repeat(68000) + "\n" + "b".repeat(4000),
            "\x1b[31m" + "\u754c".repeat(65550) + " tail\x1b[0m",
          ];
          for (const [index, output] of samples.entries()) {
            const nativeID = "display-" + index,
              id = "turn-item:provider:codex:native-item:" + nativeID;
            await emit({
              method: "item/completed",
              params: {
                completedAtMs: Date.now(),
                item: {
                  ...item,
                  id: nativeID,
                  status: "completed",
                  aggregatedOutput: output,
                  exitCode: 0,
                },
              },
            });
            await until(
              () =>
                db
                  .prepare(
                    "SELECT 1 FROM orchestration_v2_projection_turn_items WHERE turn_item_id=?",
                  )
                  .get(id),
              "display fixture " + index,
            );
            const r = c.stream("orchestration.subscribeCommandOutput", { threadId, itemId: id });
            await until(() => r.exit(), "display completion");
            assert.equal(r.list.length, 1);
            display.push(r.list[0].text);
          }
          await writeFile(gate, "1");
          await until(
            () => searchStatus("search-pending") === "cancelled",
            "successful turn closed its unfinished search",
          );
          assert.ok(early.list.some((f) => f.kind === "append" && f.text === "0mline\n"));
          assert.equal(replay.list[0].text, "final result\n");
          return {
            searches,
            fileChanges,
            display,
            rows,
            events,
            overflow: slow.list.map((f) => ({ ...f, text: f.text.length })),
            node: [node.kind, node.status, node.countsForRun, node.nativeItemRef],
            early: early.list,
            late: late.list,
            replay: replay.list,
            exit: early.exit(),
          };
        } finally {
          c.close();
        }
      },
      env,
    );
  } finally {
    await rm(dir, { recursive: true, force: true, maxRetries: 5 });
  }
}
const [ref, go] = process.argv.slice(2);
for (const status of [undefined, "interrupted", "failed"]) {
  const expected = await run(ref, status);
  const actual = await run(go, status);
  assert.deepEqual(actual, expected);
}
console.log(
  "Codex tool cards, live command output, terminal rendering and turn settlement matched.",
);
