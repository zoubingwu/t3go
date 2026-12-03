// Switch a native CLI's launcher to its next installed release using the settings RPC.
import assert from "node:assert/strict";
import {
  mkdir,
  mkdtemp,
  realpath,
  readFile,
  rm,
  symlink,
  writeFile,
} from "node:fs/promises";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { releaseProxy } from "./fixtures/release-proxy.mjs";
import { connect, until, withServer } from "./server-fixture.mjs";

async function exercise(binary, driver) {
  const dir = await realpath(
    await mkdtemp(join(tmpdir(), "t3-native-update-")),
  );
  const claude = driver === "claudeAgent";
  const host = claude ? "downloads.claude.ai" : "releases.openai.com";
  const endpoint = claude
    ? "/claude-code-releases/stable"
    : "/codex/channels/latest";
  const [oldVersion, version] = claude
    ? ["2.1.289", "2.1.290"]
    : ["0.165.0", "0.166.0"];
  const name = claude ? "claude" : "codex";
  const link = join(dir, "bin", name),
    owner = join(dir, "install");
  const versions = join(
    owner,
    claude ? "claude/versions" : "packages/standalone",
  );
  const hits = [];
  const proxy = await releaseProxy(dir, host, (req, res) => {
    hits.push(req.url);
    if (req.url !== endpoint) return res.writeHead(404).end();
    res.end(
      claude
        ? version + "\n"
        : JSON.stringify({ tag_name: "rust-v" + version }),
    );
  });
  try {
    const home = join(dir, "account");
    const env = {
      ...proxy.env,
      PATH: dirname(link) + ":/usr/bin:/bin",
      CLAUDE_CONFIG_DIR: join(dir, "config"),
      CODEX_HOME: home,
      T3GO_FIXTURE_REPORT: "marker-new",
      T3GO_FIXTURE_GATE: join(dir, "gate"),
      T3GO_FIXTURE_LOG: join(dir, "model.log"),
    };
    for (const path of [
      versions,
      dirname(link),
      home,
      env.CLAUDE_CONFIG_DIR,
      join(dir, "userdata"),
    ])
      await mkdir(path, { recursive: true });
    await writeFile(env.T3GO_FIXTURE_GATE, "ready");
    await writeFile(
      join(env.CLAUDE_CONFIG_DIR, "settings.json"),
      JSON.stringify({ autoUpdatesChannel: "stable" }),
    );
    const fixture = new URL(
      claude
        ? "./fixtures/claude-conversation.mjs"
        : "./fixtures/codex-attachments.mjs",
      import.meta.url,
    ).href;
    const log = join(dir, "actions");
    for (const v of [oldVersion, version]) {
      await writeFile(
        join(versions, v + ".mjs"),
        `#!${process.execPath}
import { appendFileSync, symlinkSync, renameSync } from "node:fs";
const version=${JSON.stringify(v)};
if(process.argv[2]==="update"){
  appendFileSync(${JSON.stringify(log)},JSON.stringify({args:process.argv.slice(2),home:process.env.CODEX_HOME})+"\\n");
  symlinkSync(${JSON.stringify(join(versions, version + ".mjs"))},${JSON.stringify(link + ".new")});
  renameSync(${JSON.stringify(link + ".new")},${JSON.stringify(link)});
  console.log("Updated native CLI"); process.exit(0);
}
if(process.argv.includes("--version")) { console.log(${claude ? 'version+" (Claude Code)"' : '"codex-cli "+version'});process.exit(0); }
process.env.T3GO_FIXTURE_VERSION=version;
await import(${JSON.stringify(fixture)});
`,
        { mode: 0o755 },
      );
    }
    await symlink(join(versions, oldVersion + ".mjs"), link);
    await writeFile(
      join(dir, "userdata/settings.json"),
      JSON.stringify({
        enableProviderUpdateChecks: true,
        providerInstances: {
          [driver]: {
            enabled: true,
            driver,
            config: { binaryPath: link, homePath: home },
          },
        },
      }),
    );
    await withServer(
      binary,
      dir,
      async (db, _, auth) => {
        const socket = await connect(auth);
        try {
          const rpc = async (tag, payload) => {
            const r = await socket.call(tag, payload, 45000);
            assert.equal(r._tag, "Success", JSON.stringify(r.cause));
            return r.value;
          };
          const row = (r) => r.providers.find((p) => p.instanceId === driver);
          const stream = socket.stream("subscribeServerConfig", {});
          const advisory = (status) =>
            until(
              () =>
                stream.list
                  .flatMap((e) => (e.config ?? e.payload)?.providers ?? [])
                  .findLast(
                    (p) =>
                      p.instanceId === driver &&
                      p.versionAdvisory?.status === status,
                  )?.versionAdvisory,
              status + " native version advisory",
            );
          await rpc("projects.mutate", {
            type: "project.create",
            projectId: "p",
            commandId: "project",
            workspaceRoot: dir,
            title: "Native CLI",
          });
          await rpc("orchestration.launchThread", {
            threadId: "chat",
            commandId: "launch",
            projectId: "p",
            title: "Chat",
            modelSelection: {
              instanceId: driver,
              model: claude ? "sonnet" : "fixture",
            },
            runtimeMode: "full-access",
            interactionMode: "default",
            workspaceStrategy: { type: "root" },
            initialMessage: {
              messageId: "one",
              text: "marker-first",
              attachments: [],
            },
          });
          const wait = (ordinal) =>
            until(() => {
              const run = db
                .prepare(
                  "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id='chat' AND ordinal=?",
                )
                .get(ordinal);
              if (!run) return false;
              const state = JSON.parse(run.payload_json);
              assert.notEqual(
                state.status,
                "failed",
                JSON.stringify(state.error ?? state.failure ?? state.status),
              );
              return state.status === "completed";
            }, "completed turn " + ordinal);
          await wait(1);
          const before = await advisory("behind_latest");
          assert.equal(before.latestVersion, version);
          assert.equal(before.canUpdate, true);
          assert.equal(before.canInstallVersion, false);
          assert.equal(before.updateCommand, link + " update");
          const result = row(
            await rpc("server.updateProvider", { provider: driver }),
          );
          assert.equal(result.version, version);
          assert.equal((await advisory("current")).currentVersion, version);
          assert.equal(result.updateState.message, "Provider updated.");
          assert.equal(result.updateState.output, "Updated native CLI");
          assert.equal(
            row(await rpc("server.updateProvider", { provider: driver }))
              .updateState.message,
            "Already up to date.",
          );
          const action = JSON.parse((await readFile(log, "utf8")).trim());
          assert.deepEqual(action.args, ["update"]);
          if (!claude) assert.equal(action.home, owner);
          assert.ok(hits.length > 0 && hits.every((p) => p === endpoint));
          await rpc("orchestration.dispatchCommand", {
            type: "message.dispatch",
            threadId: "chat",
            commandId: "send",
            messageId: "two",
            text: "marker-new",
            createdBy: "user",
            creationSource: "web",
            attachments: [],
            dispatchMode: { type: "start_immediately" },
          });
          await wait(2);
          const history = await rpc("orchestration.getThreadProjection", {
            threadId: "chat",
          });
          assert.equal(
            history.messages.at(-1).text,
            claude ? "marker-first / marker-new" : "Review complete.",
          );
        } finally {
          socket.close();
        }
      },
      env,
    );
    console.log("Native update and resumed conversation passed:", name, binary);
  } finally {
    proxy.close();
    await rm(dir, { recursive: true, force: true });
  }
}
for (const arg of process.argv.slice(2))
  for (const driver of ["claudeAgent", "codex"])
    await exercise(resolve(arg), driver);
