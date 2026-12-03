// The owner's composer sends a pending guest message through the ordinary dispatch RPC.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, writeFile, rm } from "node:fs/promises";
import { readFileSync, existsSync } from "node:fs";
import { tmpdir } from "node:os";
import { delimiter, join } from "node:path";
import { withServer, connect, until } from "./server-fixture.mjs";
import { at, thread } from "./thread-fixture.mjs";
import { seedActive, set } from "./queue-fixture.mjs";

async function run(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-guest-send-"));
  const observations = [];
  try {
    const bin = join(dir, "bin"),
      log = join(dir, "provider.ndjson");
    await mkdir(bin);
    await writeFile(
      join(bin, "codex"),
      "#!" +
        process.execPath +
        "\n" +
        (await readFile(new URL("./fixtures/codex-attachments.mjs", import.meta.url), "utf8")),
      { mode: 0o755 },
    );
    await withServer(
      binary,
      dir,
      async (db, get, auth) => {
        const c = await connect(auth);
        try {
          assert.equal(
            (
              await c.call("projects.mutate", {
                type: "project.create",
                commandId: "create",
                projectId: "p",
                title: "Fixture",
                workspaceRoot: dir,
              })
            )._tag,
            "Success",
          );
          seedActive(db, "shared", "running");
          const file = {
            type: "file",
            id: "shared-11111111-1111-4111-8111-111111111111",
            name: "sample.txt",
            mimeType: "text/plain",
            sizeBytes: 12,
          };
          const share = {
            id: "link",
            host: "fixture",
            guestName: "\u6797",
            createdAt: at,
            expiresAt: at,
            messages: [
              {
                id: "guest",
                text: "/logout",
                status: "pending",
                submittedAt: at,
                attachments: [file],
              },
              { id: "second", text: "", status: "pending", submittedAt: at, attachments: [file] },
            ],
          };
          const readShare = () =>
            JSON.parse(
              db
                .prepare(
                  "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='shared'",
                )
                .get().payload_json,
            ).guestShare;
          const send = (id, extra) =>
            c.call("orchestration.dispatchCommand", {
              type: "message.dispatch",
              commandId: id,
              messageId: "msg-" + id,
              threadId: "shared",
              createdBy: "user",
              creationSource: "web",
              text: "owner input",
              attachments: [],
              dispatchMode: { type: "queue_after_active" },
              ...extra,
            });
          const note = async (label, v) => observations.push([label, await v]);
          await note(
            "absent thread",
            send("missing", { threadId: "absent", guestMessageId: "guest" }),
          );
          await note("no link", send("empty", { guestMessageId: "guest" }));
          set(db, "threads", "thread_id", "shared", { guestShare: share });
          await note(
            "missing guest message",
            send("missing-message", { guestMessageId: "unknown" }),
          );
          const ctx = {
            version: 1,
            records: [],
            guest: { guestMessageId: "fake", name: "fake", text: "fake", shareId: "fake" },
          };
          const input = {
            guestMessageId: "guest",
            context: ctx,
            attachments: [{ ...file, id: "owner-supplied" }],
          };
          const pair = await Promise.all([send("send", input), send("send", input)]);
          assert.equal(pair[0]._tag, "Success");
          assert.deepEqual(pair[0], pair[1]);
          await note("concurrent send", pair);
          await note("replay", send("send", input));
          await note("consumed", send("again", input));
          await note(
            "invalid delivery",
            send("reject", {
              guestMessageId: "second",
              createdBy: "user",
              sourcePlanRef: { threadId: "shared", planId: "absent" },
            }),
          );
          assert.equal(readShare().messages[1].status, "pending");
          await note("state after rejection", readShare());
          await note("empty text with file", send("file", { guestMessageId: "second" }));
          await note("ordinary owner context", send("owner", { context: ctx }));
          const records = db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_messages WHERE message_id IN ('msg-send','msg-file','msg-owner') ORDER BY message_id",
            )
            .all()
            .map((row) => JSON.parse(row.payload_json))
            .map(({ id, text, context, attachments }) => ({ id, text, context, attachments }));
          assert.equal(records.length, 3);
          assert.deepEqual(records.find((v) => v.id === "msg-send").attachments, [file]);
          assert.equal(
            records.find((v) => v.id === "msg-send").text,
            "Message from guest \u6797, sent by the owner:\n\n/logout",
          );
          await note("records", records);
          await note(
            "event order",
            db
              .prepare(
                "SELECT command_id,event_type FROM orchestration_events WHERE command_id IN ('send','reject','file') ORDER BY sequence",
              )
              .all(),
          );
          await note("statuses", readShare());
          await note(
            "receipts",
            db
              .prepare(
                "SELECT command_id,status,error,result_sequence FROM orchestration_command_receipts WHERE command_id <> 'create' ORDER BY rowid",
              )
              .all(),
          );
          thread(db, "idle");
          set(db, "threads", "thread_id", "idle", {
            guestShare: {
              ...share,
              guestName: null,
              messages: [{ ...share.messages[0], attachments: [] }],
            },
          });
          const now = await send("immediate", {
            threadId: "idle",
            guestMessageId: "guest",
            dispatchMode: { type: "start_immediately" },
          });
          assert.equal(now._tag, "Success", JSON.stringify(now));
          await note("immediate receipt", now);
          const inputText = await until(() => {
            if (!existsSync(log)) return;
            const rows = readFileSync(log, "utf8")
              .trim()
              .split("\n")
              .filter(Boolean)
              .map(JSON.parse);
            return rows
              .find(([kind]) => kind === "turn/start")?.[1]
              .filter((x) => x.type === "text")
              .map((x) => x.text);
          }, "guest message at provider");
          assert.ok(
            inputText.some((t) =>
              t.includes("Message from guest Guest, sent by the owner:\n\n/logout"),
            ),
          );
          await note("provider text", inputText);
          await note(
            "immediate attribution",
            JSON.parse(
              db
                .prepare(
                  "SELECT payload_json FROM orchestration_v2_projection_messages WHERE message_id='msg-immediate'",
                )
                .get().payload_json,
            ).context,
          );
        } finally {
          c.close();
        }
      },
      { PATH: bin + delimiter + process.env.PATH, T3GO_FIXTURE_LOG: log },
    );
    return observations;
  } finally {
    await rm(dir, { recursive: true, force: true, maxRetries: 5 });
  }
}
const [ref, binary] = process.argv.slice(2);
const expected = await run(ref);
const actual = await run(binary);
for (const [i, row] of expected.entries()) assert.deepEqual(actual[i], row, row[0]);
console.log(expected.length + " guest message dispatch observations matched.");
