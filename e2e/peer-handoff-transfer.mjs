// Move a real Git working tree across a linked pair and check the source fence and import replay.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { at, thread } from "./thread-fixture.mjs";

const binaries = process.argv.slice(2).map((b) => path.resolve(b));
assert.equal(binaries.length, 2, "Pass the source and destination binaries.");
const tmp = await mkdtemp(path.join(os.tmpdir(), "t3go-handoff-"));
const git = (cwd, ...args) =>
  execFileSync("git", args, { cwd, encoding: "utf8" }).trim();
async function project(db, repo) {
  db.prepare(
    "INSERT INTO projection_projects(project_id,title,workspace_root,scripts_json,created_at,updated_at) VALUES('p','Project',?,'[]',?,?)",
  ).run(repo, at, at);
}
const enable = (rpc) =>
  rpc.call("server.updateSettings", {
    patch: { linkedEnvironmentsEnabled: true },
  });
try {
  const from = path.join(tmp, "from"),
    to = path.join(tmp, "to"),
    a = path.join(from, "project"),
    b = path.join(to, "project");
  await mkdir(a, { recursive: true });
  await mkdir(to);
  git(a, "init", "-q", "-b", "main");
  git(a, "config", "user.name", "Fixture");
  git(a, "config", "user.email", "fixture@example.com");
  const file = path.join(a, "work.txt");
  await writeFile(file, "base\n");
  git(a, "add", ".");
  git(a, "commit", "-qm", "base");
  git(to, "clone", "-q", a, b);
  git(a, "switch", "-qc", "topic");
  await writeFile(file, "staged\n");
  git(a, "add", ".");
  await writeFile(file, "working\n");
  await writeFile(path.join(a, "new.txt"), "untracked\n");
  await withServer(
    binaries[1],
    to,
    async (db, get, auth) => {
      await project(db, b);
      const remote = await connect(auth);
      try {
        assert.equal((await enable(remote))._tag, "Success");
        const descriptor = await (
          await get("/.well-known/t3/environment")
        ).json();
        const token = await fetch(auth.base + "/api/auth/pairing-token", {
          method: "POST",
          headers: { cookie: auth.cookie, "content-type": "application/json" },
          body: JSON.stringify({ purpose: "peer-link", access: "auto" }),
        });
        assert.equal(token.status, 200);
        const { credential } = await token.json();
        let destination;
        const sourceEnv = await peerProvider(from);
        await withServer(
          binaries[0],
          from,
          async (source, _get, localAuth) => {
            await project(source, a);
            thread(source, "source");
            const local = await connect(localAuth);
            try {
              const check = async (method, args) => {
                const out = await local.call(method, args);
                assert.equal(
                  out._tag,
                  "Success",
                  method + " " + JSON.stringify(out),
                );
                return out.value;
              };
              assert.equal((await enable(local))._tag, "Success");
              await check("peerLinks.link", {
                url: auth.base,
                pairingCode: credential,
                access: "auto",
              });
              const msg = {
                id: "m",
                threadId: "source",
                role: "user",
                createdBy: "user",
                creationSource: "web",
                runId: null,
                nodeId: null,
                text: "Move my work",
                attachments: [],
                streaming: false,
                createdAt: at,
                updatedAt: at,
              };
              source
                .prepare(
                  "INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,streaming,created_at,updated_at,payload_json) VALUES('m','source','user',0,?,?,?)",
                )
                .run(at, at, JSON.stringify(msg));
              const out = await check("threadHandoff.start", {
                threadId: "source",
                environmentId: descriptor.environmentId,
                projectId: "p",
              });
              assert.equal(out.state, "departed", JSON.stringify(out));
              const dest = out.threadId;
              destination = dest;
              const landed = JSON.parse(
                db
                  .prepare(
                    "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?",
                  )
                  .get(dest).payload_json,
              );
              assert.equal(landed.linkOrigin.access, "auto");
              assert.equal(landed.branch, "topic");
              assert.match(dest, /^thread:import:[a-f0-9]{32}$/);
              const work = landed.worktreePath;
              assert.equal(
                await readFile(path.join(work, "work.txt"), "utf8"),
                "working\n",
              );
              assert.equal(
                await readFile(path.join(work, "new.txt"), "utf8"),
                "untracked\n",
              );
              assert.equal(git(work, "show", ":work.txt"), "staged");
              assert.equal(
                git(work, "status", "--porcelain"),
                git(a, "status", "--porcelain"),
              );
              assert.equal(git(b, "status", "--porcelain"), "");
              assert.equal(
                db
                  .prepare(
                    "SELECT count(*) n FROM orchestration_v2_projection_messages WHERE thread_id=? AND json_extract(payload_json,'$.text')='Move my work'",
                  )
                  .get(dest).n,
                1,
              );
              const refused = await local.call("threadHandoff.start", {
                threadId: "source",
                environmentId: descriptor.environmentId,
                projectId: "p",
              });
              assert.equal(refused._tag, "Failure");
              assert.equal(
                (await remote.call("threadHandoff.adopt", { threadId: dest }))
                  ._tag,
                "Success",
              );
              // Restore the durable source checkpoint immediately before the peer reply.
              const event = source
                .prepare(
                  "SELECT payload_json FROM orchestration_events WHERE stream_id='source' AND json_extract(payload_json,'$.handoff.confirmingImport')=1 ORDER BY sequence DESC LIMIT 1",
                )
                .get();
              assert.ok(event);
              source
                .prepare(
                  "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id='source'",
                )
                .run(event.payload_json);
              source
                .prepare(
                  "DELETE FROM orchestration_events WHERE stream_id='source' AND json_extract(payload_json,'$.handoff.state')='departed'",
                )
                .run();
              source
                .prepare(
                  "DELETE FROM orchestration_command_receipts WHERE aggregate_id='source' AND command_id LIKE '%:departed'",
                )
                .run();
            } finally {
              local.close();
            }
          },
          sourceEnv,
        );
        await withServer(
          binaries[0],
          from,
          async (source) => {
            const move = await until(() => {
              const m = JSON.parse(
                source
                  .prepare(
                    "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='source'",
                  )
                  .get().payload_json,
              ).handoff;
              return m.state === "departed" && m;
            }, "recovered transfer");
            assert.equal(move.threadId, destination);
            assert.equal(
              db
                .prepare(
                  "SELECT count(*) n FROM orchestration_v2_projection_threads WHERE thread_id LIKE 'thread:import:%'",
                )
                .get().n,
              1,
            );
            assert.equal(
              db
                .prepare(
                  "SELECT count(*) n FROM orchestration_v2_projection_messages WHERE message_id=?",
                )
                .get(destination + ":continue").n,
              1,
            );
          },
          sourceEnv,
        );
      } finally {
        remote.close();
      }
    },
    await peerProvider(to),
  );
  console.log(
    "Linked thread moved with conversation, staged, working and untracked files; source fence, adoption and idempotent recovery verified.",
  );
} finally {
  await rm(tmp, { recursive: true, force: true });
}
