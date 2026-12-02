// Exercise the calling agent's MCP credential, real Git checkout and resumed work directory.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync } from "node:fs";
import { mkdir, mkdtemp, realpath, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";

const binaries = process.argv.slice(2, 4).map((v) => resolve(v));
const root = await realpath(await mkdtemp(join(tmpdir(), "handoff-")));
const tool = "t3_worktree_handoff";

async function exercise(binary, dir, mode) {
  await mkdir(dir);
  const repo = join(dir, "project");
  await mkdir(repo);
  const env = await peerProvider(dir);
  const frames = () =>
    readFileSync(env.T3GO_FIXTURE_LOG, "utf8")
      .trim()
      .split("\n")
      .map(JSON.parse);
  const git = (...args) =>
    execFileSync(
      "git",
      [
        "-c",
        "user.name=Fixture",
        "-c",
        "user.email=t@example.invalid",
        ...args,
      ],
      { cwd: repo, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] },
    ).trim();
  const records = {};
  const restricted = mode === "limited" || mode === "policy";
  await withServer(
    binary,
    dir,
    async (db, _, auth) => {
      const socket = await connect(auth);
      const rpc = async (tag, input) => {
        const res = await socket.call(tag, input);
        assert.equal(res._tag, "Success", JSON.stringify(res));
      };
      try {
        await rpc("projects.mutate", {
          type: "project.create",
          projectId: "p",
          commandId: "p",
          title: "Handoff",
          workspaceRoot: repo,
        });
        await rpc("orchestration.launchThread", {
          threadId: "agent",
          commandId: "launch",
          projectId: "p",
          title: "Handoff",
          modelSelection: { instanceId: "codex", model: "fixture" },
          runtimeMode: restricted ? "auto" : "full-access",
          interactionMode: "default",
          workspaceStrategy: { type: "root" },
          initialMessage: {
            messageId: "first",
            text: "first prompt",
            attachments: [],
          },
        });
        await until(
          () =>
            db
              .prepare(
                "SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE status='running'",
              )
              .get(),
          "live provider",
        );
        if (mode === "policy") {
          // A previously full-access thread may outlive a lower machine limit.
          db.prepare(
            "UPDATE orchestration_v2_projection_threads SET payload_json=json_set(payload_json,'$.runtimeMode','full-access') WHERE thread_id='agent'",
          ).run();
        }
        const config = frames().find(([m]) => m === "thread/start")[1].config[
          "mcp_servers.t3-code"
        ];
        const token = config.http_headers.Authorization.slice(7);
        const call = (args) => outsideCall(auth.base, token, tool, args);
        const expectError = async (name, args, code) => {
          const res = await call(args);
          assert.equal(res.isError, true, JSON.stringify(res));
          const detail = JSON.parse(res.content[0].text);
          assert.equal(detail.code, code);
          records[name] = detail;
        };
        await expectError(
          "nonrepository",
          { branch: "new" },
          "invalid_request",
        );
        if (mode === "folders") {
          const sub = join(repo, "component");
          await mkdir(sub);
          git("-C", sub, "init", "-b", "primary");
          git("-C", sub, "commit", "--allow-empty", "-m", "base");
          const origin = join(dir, "component.git");
          git("init", "--bare", origin);
          git("-C", sub, "remote", "add", "origin", origin);
          git("-C", sub, "push", "-u", "origin", "primary");
          await rpc("projects.mutate", {
            type: "project.update",
            projectId: "p",
            commandId: "folders",
            trackFolders: [{ name: "Component", path: sub }],
          });
          const result = await call({
            branch: "folder",
            startFromOrigin: true,
            runSetupScript: false,
          });
          assert.equal(result.isError, false, result.content[0].text);
          const data = result.structuredContent;
          assert.equal(data.baseRef, "HEAD");
          assert.equal(data.startedFromOrigin, true);
          assert.equal(
            git(
              "-C",
              join(data.worktreePath, "component"),
              "branch",
              "--show-current",
            ),
            "folder",
          );
          records.folders = { ...data, worktreePath: "<tree>" };
          return;
        }
        git("init", "-b", "main");
        git("commit", "--allow-empty", "-m", "base");
        git("branch", "taken");
        await expectError("taken", { branch: "taken" }, "invalid_request");
        await expectError("current", { branch: "main" }, "invalid_request");
        git("checkout", "--detach");
        await rpc("vcs.refreshStatus", { cwd: repo, localOnly: true });
        await expectError("detached", { branch: "new" }, "invalid_request");
        git("checkout", "main");
        await rpc("vcs.refreshStatus", { cwd: repo, localOnly: true });
        await expectError(
          "missing base",
          { branch: "absent-base", baseRef: "missing", startFromOrigin: false },
          "operation_failed",
        );
        assert.equal(git("branch", "--list", "absent-base"), "");

        if (mode === "limited") {
          db.exec(
            "CREATE TRIGGER reject_handoff BEFORE INSERT ON orchestration_events WHEN NEW.command_id LIKE '%:worktree-handoff:%' BEGIN SELECT RAISE(ABORT, 'write rejected'); END;",
          );
          try {
            await expectError(
              "binding rollback",
              { branch: "rolled-back", continuationPrompt: "must not run" },
              "operation_failed",
            );
            assert.equal(git("branch", "--list", "rolled-back"), "");
            assert(
              !db
                .prepare(
                  "SELECT 1 FROM orchestration_events WHERE command_id LIKE '%:worktree-handoff:%'",
                )
                .get(),
            );
          } finally {
            db.exec("DROP TRIGGER reject_handoff");
          }
        }
        const wait =
          mode === "race"
            ? 'while [ ! -f "$T3_PROJECT_ROOT/proceed" ]; do sleep 0.1; done; '
            : "";
        const layout =
          'printf ran > "$T3_PROJECT_ROOT/layout-ran"; ' +
          wait +
          'git -C "$T3_PROJECT_ROOT" worktree add -b "$T3_WORKTREE_BRANCH" "$T3_WORKTREE_PROJECT_PATH" HEAD';
        if (["layout", "limited", "policy", "race"].includes(mode)) {
          await writeFile(
            join(repo, "t3.json"),
            JSON.stringify({ worktreeLayout: { create: layout } }),
          );
          await expectError(
            "unapproved layout",
            { branch: "before" },
            "operation_failed",
          );
          await rpc("workspace.approveLayoutCommands", {
            projectId: "p",
            approvals: [{ kind: "create", command: layout }],
          });
          if (restricted) {
            await expectError(
              "limited layout",
              { branch: "before" },
              "operation_failed",
            );
            assert.equal(existsSync(join(repo, "layout-ran")), false);
            await rm(join(repo, "t3.json"));
          }
        }
        if (mode === "race") {
          const pending = call({ branch: "lost" });
          try {
            await until(
              () => existsSync(join(repo, "layout-ran")),
              "layout running",
            );
            await expectError(
              "concurrent",
              { branch: "other" },
              "handoff_in_progress",
            );
            db.prepare(
              "UPDATE orchestration_v2_projection_threads SET payload_json=json_set(payload_json,'$.worktreePath',?) WHERE thread_id='agent'",
            ).run(join(repo, "ui"));
          } finally {
            await writeFile(join(repo, "proceed"), "finish");
          }
          const failed = await pending;
          const detail = JSON.parse(failed.content[0].text);
          assert.equal(detail.code, "already_in_worktree");
          assert.equal(git("branch", "--list", "lost"), "");
          records.race = detail;
          return;
        }
        if (mode === "layout" || restricted) {
          const script = {
            id: "install",
            name: "Install",
            icon: "play",
            async: false,
            runOnWorktreeCreate: true,
            command: "printf ok > setup-ran",
          };
          await rpc("server.updateSettings", {
            patch: {
              projectSettingsOverrides: {
                p: { defaultProjectScripts: [script] },
              },
            },
          });
        }
        git("remote", "add", "origin", join(repo, "unavailable.git"));
        await expectError(
          "inaccessible remote",
          { branch: "fetch-error", startFromOrigin: true },
          "operation_failed",
        );
        assert.equal(git("branch", "--list", "fetch-error"), "");
        git("remote", "remove", "origin");
        let expected = git("rev-parse", "HEAD");
        if (mode === "remote") {
          const remote = join(dir, "origin.git");
          git("init", "--bare", remote);
          git("remote", "add", "origin", remote);
          git("commit", "--allow-empty", "-m", "remote base");
          expected = git("rev-parse", "HEAD");
          git("push", "-u", "origin", "main");
          git("reset", "--hard", "HEAD~1");
        }
        const resume = mode === "limited" || mode === "remote";
        const args = {
          branch: "handoff",
          ...(resume && { continuationPrompt: " follow up " }),
          ...(mode === "remote" && { startFromOrigin: true }),
        };
        const result = await call(args);
        assert.equal(result.isError, false, result.content[0].text);
        const data = result.structuredContent;
        assert.deepEqual(data, JSON.parse(result.content[0].text));
        assert.equal(data.branch, "handoff");
        assert.equal(data.startedFromOrigin, mode === "remote");
        assert.equal(
          git("-C", data.worktreePath, "rev-parse", "HEAD"),
          expected,
        );
        assert.equal(
          git("-C", data.worktreePath, "branch", "--show-current"),
          "handoff",
        );
        assert.equal(existsSync(join(repo, "layout-ran")), mode === "layout");
        if (mode === "layout") {
          assert.equal(data.setupScript.status, "started");
          await until(
            () => existsSync(join(data.worktreePath, "setup-ran")),
            "setup script in worktree",
          );
        } else if (restricted) {
          assert.equal(data.setupScript.status, "skipped");
          assert.equal(existsSync(join(data.worktreePath, "setup-ran")), false);
        }
        records.result = { ...data, worktreePath: "<tree>" };
        const events = db
          .prepare(
            "SELECT event_type AS kind, payload_json FROM orchestration_events WHERE command_id LIKE '%:worktree-handoff:%' ORDER BY sequence",
          )
          .all();
        records.events = events.map((v) => v.kind);
        assert.equal(
          JSON.parse(
            events.find((v) => v.kind === "provider-session.detached")
              .payload_json,
          ).reason,
          "Workspace changed.",
        );
        assert.equal(
          events.some((v) => v.kind === "message.updated"),
          resume,
        );
        await writeFile(env.T3GO_FIXTURE_GATE, "finish");
        if (resume) {
          await until(
            () =>
              frames().some(
                ([method, p]) =>
                  method === "turn/start" &&
                  p.input?.some((i) => i.text?.includes("follow up")),
              ),
            "continuation delivered",
          );
          const resumed = frames().find(
            ([method, p]) =>
              method === "turn/start" &&
              p.input?.some((i) => i.text?.includes("follow up")),
          )[1];
          assert.equal(resumed.cwd, data.worktreePath);
        }
      } finally {
        await writeFile(env.T3GO_FIXTURE_GATE, "finish");
        socket.close();
      }
    },
    env,
  );
  return JSON.parse(
    JSON.stringify(records)
      .replaceAll(repo, "<project>")
      .replace(
        /command:mcp:[a-f0-9-]{36}:worktree-handoff:[a-f0-9-]{36}/g,
        "<command>",
      ),
  );
}

try {
  let count = 0;
  const policy = process.argv[4] === "policy";
  if (policy)
    assert.equal(
      JSON.parse(readFileSync("/etc/t3code/policy.json", "utf8")).limits
        .maxRuntimeMode,
      "auto",
    );
  for (const mode of policy
    ? ["policy"]
    : ["limited", "remote", "layout", "race", "folders"]) {
    const a = await exercise(binaries[0], join(root, "official-" + mode), mode);
    const b = await exercise(binaries[1], join(root, "native-" + mode), mode);
    assert.deepEqual(b, a);
    count += Object.keys(a).length;
  }
  console.log(count + " matching worktree handoff results and event batches.");
} finally {
  await rm(root, { recursive: true, force: true });
}
