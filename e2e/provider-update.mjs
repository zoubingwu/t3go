// Exercise the settings update against a private global npm prefix.
import assert from "node:assert/strict";
import {
  mkdtemp,
  mkdir,
  readFile,
  realpath,
  rename,
  rm,
  symlink,
  writeFile,
} from "node:fs/promises";
import { join, resolve } from "node:path";
import { tmpdir } from "node:os";
import { connect, until, withServer } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";

async function exercise(binary) {
  const dir = await realpath(await mkdtemp(join(tmpdir(), "t3-npm-update-")));
  try {
    const env = await peerProvider(dir);
    const bin = join(dir, "bin"),
      pkg = join(dir, "lib/node_modules/@openai/codex");
    await mkdir(pkg, { recursive: true });
    await rename(join(bin, "codex"), join(pkg, "codex.mjs"));
    await symlink(join(pkg, "codex.mjs"), join(bin, "codex"));
    await writeFile(
      join(pkg, "package.json"),
      JSON.stringify({ name: "@openai/codex", version: "0.165.0" }),
    );
    env.T3GO_FIXTURE_REPORT = "Review this project";
    env.PATH = bin + ":/usr/bin:/bin";
    env.T3GO_FIXTURE_VERSION_FILE = join(dir, "version");
    await writeFile(env.T3GO_FIXTURE_VERSION_FILE, "0.165.0");
    const log = join(dir, "npm.log");
    await writeFile(
      join(bin, "npm"),
      `#!${process.execPath}
import { appendFileSync, readFileSync, writeFileSync } from "node:fs";
const args = process.argv.slice(2);
const current = readFileSync(process.env.T3GO_FIXTURE_VERSION_FILE,"utf8");
appendFileSync(${JSON.stringify(log)},JSON.stringify(args)+"\\n");
switch(args[0]) {
  case "outdated": console.log(JSON.stringify(current === "0.166.0" ? {} : {"@openai/codex":{current,latest:"0.166.0"}})); break;
  case "ls": console.log(JSON.stringify({dependencies:{"@openai/codex":{version:current}}})); break;
  case "install": writeFileSync(process.env.T3GO_FIXTURE_VERSION_FILE,"0.166.0"); console.log("Installed fixture Codex"); break;
  default: process.exitCode = 1;
}`,
      { mode: 0o755 },
    );
    await withServer(
      binary,
      dir,
      async (db, _, auth) => {
        const c = await connect(auth);
        try {
          const call = async (tag, payload) => {
            const reply = await c.call(tag, payload);
            assert.equal(reply._tag, "Success", JSON.stringify(reply.cause));
            return reply.value;
          };
          const stream = c.stream("subscribeServerConfig", {});
          const target = { provider: "codex", instanceId: "codex" };
          const row = (reply) =>
            reply.providers.find((p) => p.instanceId === "codex");
          const before = row(
            await call("server.refreshProviders", {
              instanceId: "codex",
              fresh: true,
            }),
          );
          assert.equal(before.version, "0.165.0");
          await call("projects.mutate", {
            type: "project.create",
            projectId: "p",
            commandId: "project",
            workspaceRoot: dir,
            title: "Update",
          });
          await call("orchestration.launchThread", {
            threadId: "chat",
            commandId: "launch",
            projectId: "p",
            title: "After update",
            modelSelection: { instanceId: "codex", model: "fixture" },
            runtimeMode: "full-access",
            interactionMode: "default",
            workspaceStrategy: { type: "root" },
            initialMessage: {
              messageId: "first",
              text: "Review this project",
              attachments: [],
            },
          });
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE thread_id='chat' AND status='running'",
                )
                .get(),
            "active conversation",
          );
          const result = row(await call("server.updateProvider", target));
          assert.equal(
            db
              .prepare(
                "SELECT status FROM orchestration_v2_projection_provider_turns WHERE thread_id='chat'",
              )
              .get().status,
            "running",
          );
          await writeFile(env.T3GO_FIXTURE_GATE, "done");
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id='chat' AND ordinal=1 AND status='completed'",
                )
                .get(),
            "original turn to finish",
          );
          assert.equal(result.versionAdvisory.status, "current");
          assert.equal(result.versionAdvisory.latestVersion, "0.166.0");
          assert.equal(result.versionAdvisory.canUpdate, true);
          assert.equal(result.updateState.status, "succeeded");
          assert.equal(result.updateState.message, "Provider updated.");
          assert.equal(result.version, "0.166.0");
          assert.match(result.updateState.output, /Installed fixture Codex/);
          const again = row(await call("server.updateProvider", target));

          assert.equal(again.updateState.message, "Already up to date.");
          const commands = (await readFile(log, "utf8"))
            .trim()
            .split("\n")
            .map(JSON.parse);
          assert.deepEqual(
            commands.filter((args) => args[0] === "install"),
            [
              [
                "install",
                "-g",
                "--prefix",
                dir,
                "--allow-scripts=@openai/codex",
                "@openai/codex@latest",
              ],
            ],
          );
          await call("orchestration.dispatchCommand", {
            type: "message.dispatch",
            threadId: "chat",
            commandId: "send",
            messageId: "second",
            text: "Review this project",
            createdBy: "user",
            creationSource: "web",
            attachments: [],
            dispatchMode: { type: "start_immediately" },
          });
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id='chat' AND ordinal=2 AND status='completed'",
                )
                .get(),
            "reply after upgrade",
          );
          const history = await call("orchestration.getThreadProjection", {
            threadId: "chat",
          });
          assert.deepEqual(
            history.messages
              .filter((m) => m.role === "assistant")
              .map((m) => m.text),
            ["Review complete.", "Review complete."],
          );
          assert.ok(
            stream.list.some(
              (v) =>
                v.type === "providerStatuses" &&
                row(v.payload)?.updateState?.status === "running",
            ),
          );
        } finally {
          c.close();
        }
      },
      env,
    );
    console.log("Codex update, repeat update and conversation passed:", binary);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
for (const arg of process.argv.slice(2)) await exercise(resolve(arg));
