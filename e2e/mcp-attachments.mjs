// Exercise MCP upload ownership, HTTP upload URLs and attachment claims through both servers.
import assert from "node:assert/strict";
import {
  mkdir,
  mkdtemp,
  readFile,
  readdir,
  rm,
  writeFile,
} from "node:fs/promises";
import { readFileSync, realpathSync } from "node:fs";
import { tmpdir } from "node:os";
import { delimiter, join, resolve } from "node:path";
import { withServer, firstFrame, until } from "./server-fixture.mjs";
import { set } from "./queue-fixture.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";

const [official, native] = process.argv.slice(2).map((p) => resolve(p));
const root = await mkdtemp(join(tmpdir(), "t3-mcp-files-"));
const prepare = "t3_attachment_prepare_upload",
  discard = "t3_attachment_discard",
  send = "t3_thread_send_attachments";
async function exercise(binary, restart, home) {
  const bin = join(home, "bin"),
    project = join(home, "project");
  await mkdir(bin, { recursive: true });
  await mkdir(project);
  await writeFile(
    join(bin, "codex"),
    "#!" +
      process.execPath +
      "\n" +
      (await readFile(
        new URL("./fixtures/codex-attachments.mjs", import.meta.url),
        "utf8",
      )),
    { mode: 0o755 },
  );
  const env = {
    PATH: bin + delimiter + process.env.PATH,
    CODEX_HOME: join(home, "codex"),
    T3GO_FIXTURE_LOG: join(home, "provider.log"),
    T3GO_FIXTURE_GATE: join(home, "finish"),
    T3GO_FIXTURE_THREAD_GATE: join(home, "open-thread"),
    T3GO_FIXTURE_PARAMS: "1",
  };
  await writeFile(env.T3GO_FIXTURE_THREAD_GATE, "");
  const records = {};
  let owner, pending;
  await withServer(
    binary,
    home,
    async (db, _, auth) => {
      owner = await mcpClient(auth, "full-access");
      const other = await mcpClient(auth, "auto"),
        reader = await mcpClient(auth, "read-only");
      const call = (name, args, token = owner, headers) =>
        outsideCall(auth.base, token, name, args, headers);
      const reject = async (label, name, args, token) => {
        const res = await call(name, args, token);
        assert.equal(res?.isError, true, label + " " + JSON.stringify(res));
        records[label] = res.content[0].text;
      };
      const text = {
        type: "file",
        name: "note.txt",
        mimeType: "text/plain",
        sizeBytes: 5,
      };
      const args = { upload: text };
      const image = {
        type: "image",
        name: "snap.png",
        mimeType: "image/png",
        sizeBytes: 4,
      };
      const fake = { ...text, id: "other-file" };
      for (const [label, tool, p] of [
        ["missing upload", prepare, {}],
        ["unknown field", prepare, { ...args, environmentId: "x" }],
        ["scalar upload", prepare, { upload: 42 }],
        ["null upload", prepare, { upload: null }],
        ["incomplete upload", prepare, { upload: {} }],
        [
          "invalid attachment type",
          send,
          { attachments: [{ ...text, id: "a", type: "bad" }] },
        ],
        ["invalid type", prepare, { upload: { ...text, type: "document" } }],
        ["empty size", prepare, { upload: { ...text, sizeBytes: 0 } }],
        ["large image", prepare, { upload: { ...image, sizeBytes: 10485761 } }],
        ["missing id", discard, {}],
        ["empty list", send, { attachments: [] }],
        ["too many", send, { attachments: Array(9).fill(fake) }],
        ["no target", send, { attachments: [fake] }],
        ["missing thread", send, { threadId: "absent", attachments: [fake] }],
      ])
        await reject(label, tool, p);
      for (const [tool, p] of [
        [prepare, args],
        [discard, { attachmentId: "none" }],
        [send, { attachments: [fake] }],
      ])
        await reject("read only " + tool, tool, p, reader);
      const issue = async (spec, token = owner, headers) => {
        const start = Date.now(),
          res = await call(prepare, { upload: spec }, token, headers);
        assert.equal(res.isError, false, res.content[0].text);
        const v = res.structuredContent;
        assert.deepEqual(JSON.parse(res.content[0].text), v);
        assert.deepEqual(Object.keys(v).sort(), [
          "attachmentId",
          "expiresAt",
          "relativeUrl",
          "uploadUrl",
        ]);
        assert.ok(
          v.expiresAt >= start + 599000 && v.expiresAt <= Date.now() + 601000,
        );
        assert.equal(
          v.uploadUrl,
          (headers ? auth.base.replace("http:", "https:") : auth.base) +
            v.relativeUrl,
        );
        assert.match(v.attachmentId, /^pending-[0-9a-f-]{36}(?:-[a-z0-9]+)?$/);
        return v;
      };
      const { type, ...implicitImage } = image;
      await issue(implicitImage);
      const unused = await issue(image, other, {
        "x-forwarded-proto": "https",
      });
      await reject("different owner", discard, {
        attachmentId: unused.attachmentId,
      });
      assert.deepEqual(
        (await call(discard, { attachmentId: unused.attachmentId }, other))
          .structuredContent,
        {},
      );
      await reject(
        "repeat discard",
        discard,
        { attachmentId: unused.attachmentId },
        other,
      );
      const legacy = {
        authorization: "Bearer " + owner,
        accept: "application/json, text/event-stream",
        "content-type": "application/json",
      };
      async function legacyRPC(method, params) {
        return fetch(auth.base + "/mcp", {
          method: "POST",
          headers: legacy,
          body: JSON.stringify({ jsonrpc: "2.0", id: 1, method, params }),
        });
      }
      const init = await legacyRPC("initialize", {
        protocolVersion: "2025-06-18",
        capabilities: {},
        clientInfo: { name: "attachment fixture", version: "1" },
      });
      legacy["mcp-session-id"] = init.headers.get("mcp-session-id");
      assert.ok(legacy["mcp-session-id"]);
      const staged = (
        await (
          await legacyRPC("tools/call", { name: prepare, arguments: args })
        ).json()
      ).result;
      assert.equal(staged.isError, false);
      const released = await call(discard, {
        attachmentId: staged.structuredContent.attachmentId,
      });
      records["legacy prepare and modern discard"] = [
        released.isError,
        released.content[0].text,
      ];
      const modernUpload = await issue(text);
      const legacyRelease = (
        await (
          await legacyRPC("tools/call", {
            name: discard,
            arguments: { attachmentId: modernUpload.attachmentId },
          })
        ).json()
      ).result;
      records["modern prepare and legacy discard"] = [
        legacyRelease.isError,
        legacyRelease.content[0].text,
      ];
      const uploaded = await issue(text);
      assert.equal(
        (await fetch(uploaded.uploadUrl, { method: "POST", body: "hello" }))
          .status,
        204,
      );
      const attachment = { ...text, id: uploaded.attachmentId };
      const rpc = async (name, p) => {
        const r = await firstFrame(auth, name, p);
        assert.equal(r._tag, "Success", JSON.stringify(r));
      };
      await rpc("projects.mutate", {
        type: "project.create",
        projectId: "p",
        commandId: "project",
        title: "p",
        workspaceRoot: project,
      });
      for (const id of ["here", "other", "archived", "race", "broken"]) {
        await rpc("orchestration.launchThread", {
          commandId: "init-" + id,
          projectId: "p",
          threadId: id,
          title: id,
          modelSelection: { instanceId: "codex", model: "fixture" },
          runtimeMode: "full-access",
          interactionMode: "default",
          workspaceStrategy: { type: "root" },
        });
      }
      await rpc("orchestration.dispatchCommand", {
        type: "thread.archive",
        threadId: "archived",
        commandId: "archive",
      });
      const to = (id, files) => ({ threadId: id, attachments: files });
      await reject("archived", send, to("archived", [fake]));
      await reject("mode limit", send, to("here", [fake]), other);
      await reject("foreign attachment", send, to("here", [fake]));
      await reject(
        "missing pending file",
        send,
        to("here", [
          { ...text, id: "pending-00000000-0000-4000-8000-000000000001-txt" },
        ]),
      );
      await reject(
        "duplicate pending",
        send,
        to("here", [attachment, attachment]),
      );
      const sent = async (label, fields, token) => {
        const res = await call(send, fields, token);
        assert.equal(res.isError, false, label + " " + res.content[0].text);
        const v = res.structuredContent;
        assert.deepEqual(Object.keys(v).sort(), [
          "messageId",
          "runId",
          "status",
          "threadId",
        ]);
        assert.match(v.messageId, /^mcp:[0-9a-f-]{36}$/);
        const row = db
          .prepare(
            "SELECT payload_json FROM orchestration_v2_projection_messages WHERE message_id=? AND thread_id=? AND run_id=?",
          )
          .get(v.messageId, v.threadId, v.runId);
        assert.ok(row, label);
        const message = JSON.parse(row.payload_json);
        records[label] = [
          v.threadId,
          v.status,
          message.text,
          message.attachments.map(({ id, ...meta }) => meta),
        ];
        return message.attachments[0];
      };
      const broken = join(home, "worktrees", "p", "broken");
      set(db, "threads", "thread_id", "broken", {
        worktreePath: broken,
        branch: "missing",
      });
      const disk = () =>
        readdir(join(home, "userdata/attachments")).then((files) =>
          files.sort(),
        );
      const before = await disk();
      await reject(
        "claim before restore",
        send,
        to("broken", [
          { ...text, id: "pending-00000000-0000-4000-8000-000000000001-txt" },
        ]),
      );
      await reject("restore after claim", send, to("broken", [attachment]));
      records["restore after claim"] = records[
        "restore after claim"
      ].replaceAll(broken, "<worktree>");
      assert.equal(
        JSON.parse(records["restore after claim"]).code,
        "thread_not_sendable",
      );
      assert.deepEqual(await disk(), before);
      const stored = await sent("send", {
        ...to("here", [attachment]),
        message: "  read this  ",
      });
      assert.notEqual(stored.id, attachment.id);
      assert.equal(
        (
          await readFile(join(home, "userdata/attachments", stored.id + ".txt"))
        ).toString(),
        "hello",
      );
      await until(
        () =>
          db
            .prepare(
              "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE thread_id='here' AND status='running'",
            )
            .get(),
        "running provider",
      );
      const frames = readFileSync(env.T3GO_FIXTURE_LOG, "utf8")
        .trim()
        .split("\n")
        .map(JSON.parse);
      const providerInput = JSON.stringify(
        frames.find(([method]) => method === "turn/start")[1].input,
      );
      assert.match(providerInput, /note\.txt/);
      records["provider input"] = JSON.parse(
        providerInput
          .replaceAll(realpathSync(home), "<home>")
          .replaceAll(home, "<home>")
          .replaceAll(stored.id, "<file>"),
      );
      const config = frames.find(([method]) => method === "thread/start")[1]
        .config["mcp_servers.t3-code"];
      const token = Object.entries(config.http_headers)
        .find(([k]) => k.toLowerCase() === "authorization")[1]
        .slice(7);
      const mine = await issue(image, token);
      await reject("client cannot discard provider upload", discard, {
        attachmentId: mine.attachmentId,
      });
      assert.deepEqual(
        (await call(discard, { attachmentId: mine.attachmentId }, token))
          .structuredContent,
        {},
      );
      await sent(
        "reuse canonical metadata",
        { attachments: [{ ...stored, name: "forged.txt", sizeBytes: 999 }] },
        token,
      );
      await writeFile(env.T3GO_FIXTURE_GATE, "");
      await until(
        () =>
          db
            .prepare(
              "SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id='here' AND status='completed'",
            )
            .get(),
        "finished provider",
      );
      await reject("inactive caller", prepare, args, token);
      await reject("different thread", send, to("other", [stored]));
      assert.deepEqual(
        (await call(discard, { attachmentId: uploaded.attachmentId }))
          .structuredContent,
        {},
      );
      assert.equal(
        (
          await readFile(join(home, "userdata/attachments", stored.id + ".txt"))
        ).toString(),
        "hello",
      );
      const racers = await issue(text);
      assert.equal(
        (await fetch(racers.uploadUrl, { method: "POST", body: "races" }))
          .status,
        204,
      );
      const file = { ...text, id: racers.attachmentId };
      await rm(env.T3GO_FIXTURE_THREAD_GATE);
      await sent("race starts", { ...to("race", [file]), message: "first" });
      const others = await Promise.all(
        ["second", "third"].map((message) =>
          sent("race " + message, { ...to("race", [file]), message }),
        ),
      );
      assert.notEqual(others[0].id, others[1].id);
      assert.equal(
        db
          .prepare(
            "SELECT count(*) AS n FROM orchestration_v2_projection_runs WHERE thread_id='race' AND status='queued'",
          )
          .get().n,
        2,
      );
      await writeFile(env.T3GO_FIXTURE_THREAD_GATE, "");
      await until(
        () =>
          db
            .prepare(
              "SELECT count(*) AS n FROM orchestration_v2_projection_runs WHERE thread_id='race' AND status='completed'",
            )
            .get().n === 3,
        "drained attachment queue",
      );
      pending = await issue(text);
    },
    env,
  );
  await withServer(
    restart,
    home,
    async (db, _, auth) => {
      const res = await outsideCall(auth.base, owner, discard, {
        attachmentId: pending.attachmentId,
      });
      assert.equal(res.isError, true);
      records["discard after restart"] = res.content[0].text;
      const post = await fetch(auth.base + pending.relativeUrl, {
        method: "POST",
        body: "later",
      });
      assert.equal(post.status, 204);
      const claimed = db
        .prepare(
          "SELECT count(*) AS n FROM orchestration_v2_projection_messages WHERE thread_id='here' AND role='user'",
        )
        .get().n;
      assert.equal(claimed, 2);
    },
    env,
  );
  return records;
}
try {
  const baseline = await exercise(official, official, join(root, "base"));
  for (const [i, [first, second]] of [
    [official, native],
    [native, official],
    [native, native],
  ].entries()) {
    assert.deepEqual(
      await exercise(first, second, join(root, "s" + i)),
      baseline,
    );
  }
  console.log(
    "MCP attachment tool responses, uploaded and claimed files, permissions and mixed restarts matched.",
  );
} finally {
  await rm(root, { force: true, recursive: true });
}
