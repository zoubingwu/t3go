// Ask both servers to resolve the same local Antigravity trajectory and detached-agent files.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import {
  mkdir,
  mkdtemp,
  realpath,
  rm,
  symlink,
  writeFile,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { pathToFileURL } from "node:url";
import { connect, firstFrame, withServer } from "./server-fixture.mjs";
import { seedActive, set } from "./queue-fixture.mjs";
import { at, thread } from "./thread-fixture.mjs";
import { childTask } from "./native-stop-fixture.mjs";

const session = "session-1",
  child = "native-one",
  instance = "antigravity-private";
const ref = (nativeId) => ({
  driver: "antigravity",
  nativeId,
  strength: "strong",
});
const tag = "orchestration.getNativeChildWork";
function varint(n) {
  const out = [];
  while (n >= 128) {
    out.push(128 + (n % 128));
    n = Math.floor(n / 128);
  }
  return Buffer.from([...out, n]);
}
function field(n, bytes) {
  bytes = Buffer.from(bytes);
  return Buffer.concat([varint(n * 8 + 2), varint(bytes.length), bytes]);
}
function invoke(id, uri, role = "Reader", prompt = "read") {
  return Buffer.concat([
    field(5, field(4, field(1, id))),
    field(
      143,
      Buffer.concat([
        field(9, Buffer.concat([field(2, role), field(3, prompt)])),
        field(10, Buffer.concat([field(1, child), field(2, uri)])),
      ]),
    ),
  ]);
}
async function exercise(bin) {
  const dir = await realpath(
    await mkdtemp(path.join(os.tmpdir(), "t3-native-work-")),
  );
  try {
    return await withServer(bin, dir, async (db, _, auth) => {
      const client = await connect(auth);
      const values = {};
      const call = async (label, p = { threadId: "child" }) =>
        (values[label] = await client.call(tag, p));
      const target = (patch) =>
        set(db, "subagents", "subagent_id", "task", patch);
      const empty = async (label, p) =>
        assert.deepEqual((await call(label, p)).value, { children: [] }, label);
      try {
        for (const [i, p] of [
          {},
          { threadId: 1 },
          { threadId: "  " },
          { threadId: "missing" },
        ].entries())
          await call("invalid " + i, p);
        seedActive(db, "parent", "completed");
        thread(db, "child");
        const lineage = {
          parentThreadId: "parent",
          rootThreadId: "parent",
          relationshipToParent: "subagent",
        };
        await empty("root", { threadId: " parent " });
        set(db, "threads", "thread_id", "child", {
          lineage,
          creationSource: "provider",
          forkedFrom: { type: "node", nodeId: "task" },
        });
        await empty("no parent task");
        childTask(
          db,
          "parent",
          "active-parent",
          "task",
          "child",
          "completed",
          false,
          "provider_native",
        );
        await empty("other driver");
        target({
          driver: "antigravity",
          providerInstanceId: instance,
          nativeTaskRef: ref(session + ":1"),
          title: "Reader",
          prompt: "read",
        });
        const provider = (patch) =>
          set(db, "provider_threads", "provider_thread_id", "pt-parent", patch);
        provider({
          driver: "antigravity",
          providerInstanceId: instance,
          nativeThreadRef: ref(session),
        });
        await empty("no files");
        const profile = path.join(
          dir,
          "userdata",
          "providers",
          "antigravity",
          createHash("sha256").update(instance).digest("hex"),
          "antigravity-acp",
        );
        const system = (id) =>
          path.join(profile, "brain", id, ".system_generated");
        const logs = path.join(system(child), "logs");
        const conversations = path.join(profile, "conversations");
        await mkdir(logs, { recursive: true });
        await mkdir(conversations, { recursive: true });
        const log = path.join(logs, "transcript.jsonl"),
          uri = pathToFileURL(log).href;
        const data = [
          { step_index: 0, type: "SYSTEM_MESSAGE", content: "message: read" },
          {
            step_index: 1,
            type: "PLANNER_RESPONSE",
            status: "DONE",
            tool_calls: [
              {
                name: "read",
                args: { z: '"note"', a: "5", b: '{"z":0,"a":"\u4e2d"}' },
              },
              { name: "empty" },
            ],
          },
          { step_index: 2, type: "VIEW_FILE", content: "result" },
          { step_index: 3, type: "ERROR", error: "error" },
          { step_index: -1, type: "bad" },
          { step_index: 4, type: "dropped", thinking: 12 },
        ]
          .map((step) => JSON.stringify(step))
          .join("\n");
        await writeFile(log, data);
        const file = path.join(conversations, session + ".db");
        const trajectory = new DatabaseSync(file);
        try {
          trajectory.exec(
            "CREATE TABLE steps(idx INTEGER PRIMARY KEY,step_type INTEGER,step_format INTEGER DEFAULT 0,step_payload BLOB)",
          );
          const put = (i, type, payload) =>
            trajectory
              .prepare(
                "INSERT OR REPLACE INTO steps(idx,step_type,step_payload) VALUES(?,?,?)",
              )
              .run(i, type, payload);
          put(
            1,
            15,
            field(
              20,
              field(
                7,
                Buffer.concat([
                  field(1, "call-x"),
                  field(2, "invoke_subagent"),
                ]),
              ),
            ),
          );
          put(2, 127, invoke("call-x", uri));
          const result = await call("planner call");
          assert.equal(
            result.value?.children?.[0]?.steps?.length,
            3,
            JSON.stringify(result),
          );
          target({ nativeTaskRef: ref("permission-id") });
          assert.deepEqual(await call("permission launch"), result);
          childTask(
            db,
            "parent",
            "active-parent",
            "sibling-task",
            "sibling",
            "completed",
            false,
            "provider_native",
          );
          const sibling = (patch) =>
            set(db, "subagents", "subagent_id", "sibling-task", patch);
          sibling({
            driver: "antigravity",
            providerInstanceId: instance,
            nativeTaskRef: ref(session + ":1"),
            title: "Other",
            prompt: "another",
          });
          await empty("sibling claimed planner");
          sibling({
            nativeTaskRef: ref("sibling-permission"),
            title: "Reader",
            prompt: "read",
          });
          await empty("sibling with identical text");
          sibling({ providerInstanceId: "another-instance" });
          assert.deepEqual(await call("sibling in other instance"), result);
          const attempt = {
            id: "original-attempt",
            runId: "active-parent",
            attemptOrdinal: 1,
            rootNodeId: "root-parent",
            providerInstanceId: instance,
            providerThreadId: "pt-parent",
            providerTurnId: null,
            reason: "initial",
            status: "completed",
            startedAt: at,
            completedAt: at,
            nativeThreadId: session,
          };
          db.prepare(
            "INSERT INTO orchestration_v2_projection_run_attempts(attempt_id,thread_id,run_id,attempt_ordinal,root_node_id,provider,provider_instance_id,provider_thread_id,status,payload_json) VALUES(?,'parent',?,1,?,'antigravity',?,?,'completed',?)",
          ).run(
            attempt.id,
            attempt.runId,
            attempt.rootNodeId,
            instance,
            attempt.providerThreadId,
            JSON.stringify(attempt),
          );
          set(db, "runs", "run_id", "active-parent", {
            activeAttemptId: attempt.id,
          });
          provider({ nativeThreadRef: ref("replacement-session") });
          assert.deepEqual(
            await call("rollback retained original records"),
            result,
          );
          provider({ providerInstanceId: "another-instance" });
          await empty("provider instance mismatch");
          provider({ providerInstanceId: instance });
          put(3, 127, invoke("other", uri));
          await empty("ambiguous launch");
          trajectory.exec("DELETE FROM steps WHERE idx=3");
          put(3, 127, Buffer.from([128]));
          await empty("malformed sibling");
          target({ nativeTaskRef: ref(session + ":1") });
          assert.deepEqual(
            await call("known planner before malformed sibling"),
            result,
          );
          put(
            2,
            127,
            invoke("call-x", pathToFileURL(path.join(dir, "unrelated")).href),
          );
          assert.equal(
            (await call("unrelated log")).value.children[0].steps,
            null,
          );
          put(2, 127, invoke("call-x", uri));
          await rm(log);
          await symlink(path.join(dir, "other"), log);
          await writeFile(path.join(dir, "other"), data);
          assert.equal(
            (await call("linked log")).value.children[0].steps,
            null,
          );
          await rm(log);
          await writeFile(log, "x".repeat(270000) + "\n" + data);
          assert.equal(
            (await call("bounded tail")).value.children[0].truncated,
            true,
          );
          await writeFile(log, data);
          put(2, 127, Buffer.alloc(1024 * 1024 + 1));
          await empty("oversized step");
          put(2, 127, invoke("call-x", uri));
          trajectory.exec("DELETE FROM steps WHERE idx=3");
        } finally {
          trajectory.close();
        }
        target({ nativeTaskRef: ref("detached") });
        const subdir = path.join(system(session), "subagents");
        await mkdir(subdir, { recursive: true });
        const note = async (id, call) => {
          const inbox = path.join(system(id), "messages");
          await mkdir(inbox, { recursive: true });
          await writeFile(
            path.join(subdir, id + ".json"),
            JSON.stringify({
              conversationId: id,
              subagentDescriptor: { role: "Swarm Worker (" + id + ")" },
            }),
          );
          await writeFile(
            path.join(inbox, "note.json"),
            JSON.stringify({
              sender: session,
              content: "launch note",
              sourceMetadata: {
                tool: { conversationId: session, toolCall: call },
              },
            }),
          );
        };
        const swarm = {
          id: "detached",
          name: "swarm",
          argumentsJson: JSON.stringify({
            action: "add",
            name: "worker",
            n: 12,
            brief: "check",
            role: "reviewer",
          }),
        };
        await note("worker-12", swarm);
        await note("worker-2", swarm);
        const agents = (await call("detached swarm")).value.children;
        assert.deepEqual(
          agents.map((x) => x.conversationId),
          ["worker-2", "worker-12"],
        );
        await note("worker-2", { id: "detached", name: "invoke_subagent" });
        // Detached ownership is ambiguous. The older SQLite record can still prove a text match.
        assert.equal(
          (await call("mixed detached")).value.children[0].conversationId,
          child,
        );
        await note("worker-12", { id: "other", name: "swarm" });
        assert.equal(
          (await call("detached without transcript")).value.children[0].steps,
          null,
        );
        target({ nativeTaskRef: ref(session + ":1") });
        await writeFile(file, Buffer.from("not a sqlite database"));
        assert.equal(
          (await call("database error")).cause[0].error._tag,
          "OrchestrationV2GetNativeChildWorkError",
        );
        set(db, "threads", "thread_id", "child", {
          lineage: { ...lineage, parentThreadId: "absent" },
        });
        await call("missing parent");
        db.prepare("UPDATE auth_sessions SET scopes='[]'").run();
        values.unauthorized = await firstFrame(auth, tag, {
          threadId: "child",
        });
        assert.equal(
          values.unauthorized.cause[0].error.requiredPermission,
          "orchestration:read",
        );
        return values;
      } finally {
        client.close();
      }
    });
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const [official, go] = await Promise.all(process.argv.slice(2).map(exercise));
for (const [key, value] of Object.entries(official))
  assert.deepEqual(go[key], value, key);
console.log(
  Object.keys(official).length + " native child work observations matched",
);
