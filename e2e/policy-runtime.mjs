// Run both servers under a machine policy with organization Fixture and maxRuntimeMode auto.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { seedActive, set } from "./queue-fixture.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { mcpClient, peerProvider } from "./peer-mcp-checks.mjs";
import { connect, until, withServer } from "./server-fixture.mjs";
import { at } from "./thread-fixture.mjs";

async function observe(binary, dir) {
  const data = path.join(dir, "userdata");
  await mkdir(data, { recursive: true });
  const file = path.join(data, "settings.json");
  const env = await peerProvider(dir);
  await writeFile(file, JSON.stringify({
    defaultRuntimeMode: "full-access",
    providerInstances: {
      codex: { driver: "codex", config: { binaryPath: "/unused" },
        environment: [{ name: "T3GO_INSTANCE", value: "override", sensitive: false }] },
      custom: {
        driver: "codex", enabled: true,
        config: { binaryPath: "/unused", homePath: "/unused", setupMode: "managed" },
        environment: [{ name: "CUSTOM", value: "ignored", sensitive: false }],
      },
    },
  }));
  return withServer(binary, dir, async (db, _, auth) => {
    const ws = await connect(auth);
    const seen = {};
    const modelSelection = { instanceId: "codex", model: "fixture" };
    const dispatch = (command) => ws.call("orchestration.dispatchCommand", command);
    const create = {
      type: "thread.create", threadId: "new", commandId: "create", projectId: "p", title: "New",
      branch: null, worktreePath: null, createdAt: at, createdBy: "user", creationSource: "web",
      modelSelection, runtimeMode: "full-access", interactionMode: "default",
    };
    function receipt(id) {
      return db.prepare("SELECT status FROM orchestration_command_receipts WHERE command_id=?").get(id)?.status ?? null;
    }
    async function denied(key, result, id) {
      const reply = await result;
      assert.equal(reply._tag, "Failure", key);
      seen[key] = JSON.parse(JSON.stringify(reply.cause).replaceAll(dir, "DIR"));
      if (id) assert.equal(receipt(id), null, key + " must remain retryable");
    }
    async function accepted(key, result) {
      const reply = await result;
      assert.equal(reply._tag, "Success", JSON.stringify(reply));
      seen[key] = reply._tag;
      return reply.value;
    }
    try {
      await accepted("project", ws.call("projects.mutate", {
        type: "project.create", commandId: "project", projectId: "p", title: "Project", workspaceRoot: dir,
      }));
      const cfg = (await ws.call("server.getConfig", {})).value;
      seen.policy = cfg.managedPolicy;
      seen.defaultMode = cfg.settings.defaultRuntimeMode;
      seen.instance = cfg.settings.providerInstances.custom;
      assert.equal(seen.defaultMode, "auto");
      assert.deepEqual(seen.instance, { driver: "codex", enabled: true, config: { setupMode: "managed" } });
      for (const [key, fields] of [
        ["lockedBinary", { config: { binaryPath: "/override" } }],
        ["lockedEnvironment", { environment: [{ name: "CUSTOM", value: "new", sensitive: false }] }],
      ]) {
        await denied(key, ws.call("server.updateSettings", { patch: {
          providerInstances: { custom: { driver: "codex", ...fields } },
        } }));
      }
      const edited = await ws.call("server.updateSettings", { patch: {}, providerInstanceMutation: {
        operation: "upsert", instanceId: "custom", instance: { ...seen.instance, displayName: "Policy instance" },
      } });
      assert.equal(edited._tag, "Success", JSON.stringify(edited.cause));
      seen.rename = edited.value.providerInstances.custom;
      await denied("lockedMutation", ws.call("server.updateSettings", { patch: {}, providerInstanceMutation: {
        operation: "upsert", instanceId: "custom", instance: { driver: "codex", config: { binaryPath: "/new" } },
      } }));
      await denied("launch", ws.call("orchestration.launchThread", {
        commandId: "launch", threadId: "launched", projectId: "p", title: "Launch",
        modelSelection, runtimeMode: "full-access", interactionMode: "default", workspaceStrategy: { type: "root" },
      }), "launch");
      await denied("createAbove", dispatch(create), "create");
      await accepted("createRetry", dispatch({ ...create, runtimeMode: "auto" }));
      await accepted("createReplay", dispatch(create));
      const mode = (threadId, runtimeMode, commandId) =>
        dispatch({ type: "thread.runtime-mode.set", threadId, runtimeMode, commandId });
      await denied("raise", mode("new", "full-access", "raise"), "raise");
      await accepted("modeRetry", mode("new", "approval-required", "raise"));
      seedActive(db, "busy", "running");
      for (const id of ["new", "busy"]) {
        set(db, "threads", "thread_id", id, { runtimeMode: "full-access" });
        const command = {
          type: "message.dispatch", commandId: "send-" + id, threadId: id, messageId: "m-" + id,
          text: "queued", createdBy: "user", creationSource: "web", attachments: [],
          dispatchMode: { type: "queue_after_active" },
        };
        await denied("sendAbove-" + id, dispatch(command), command.commandId);
        if (id === "busy") {
          await accepted("lower", mode(id, "auto", "lower"));
          await accepted("sendRetry", dispatch(command));
          seen.run = db.prepare("SELECT status FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal DESC LIMIT 1").get(id).status;
          assert.equal(seen.run, "queued");
        }
      }
      await accepted("allowExisting", mode("new", "auto", "allow"));
      const send = (id) => dispatch({
        type: "message.dispatch", threadId: "new", commandId: id, messageId: id,
        text: id, createdBy: "user", creationSource: "web", attachments: [],
        dispatchMode: { type: "queue_after_active" },
      });
      const statuses = () => db.prepare("SELECT status FROM orchestration_v2_projection_runs WHERE thread_id='new' ORDER BY ordinal").all().map(r => r.status);
      await accepted("start", send("first"));
      await until(() => statuses()[0] === "running", "first turn");
      await accepted("enqueue", send("second"));
      set(db, "threads", "thread_id", "new", { runtimeMode: "full-access" });
      const logs = async () => (await readFile(env.T3GO_FIXTURE_LOG, "utf8")).split("\n").slice(0, -1).map(JSON.parse);
      const providerConfig = (await logs()).find(([method]) => method === "thread/start")[1].config["mcp_servers.t3-code"];
      for (const [name, token] of [
        ["parent", providerConfig.http_headers.Authorization.slice(7)],
        ["oauth", await mcpClient(auth, "full-access")],
      ]) {
        const result = await outsideCall(auth.base, token, "t3_thread_launch", {
          projectId: "p", title: "Child", modelSelection, runtimeMode: "full-access", workspaceStrategy: { type: "root" },
        });
        assert.equal(result.isError, true, name);
        seen[name] = JSON.parse(result.content[0].text);
      }
      await writeFile(env.T3GO_FIXTURE_GATE, "release");
      await until(() => statuses()[0] === "completed", "completion of the active turn");
      seen.beforeLower = statuses();
      assert.deepEqual(seen.beforeLower, ["completed", "queued"]);
      await accepted("wake", mode("new", "auto", "wake"));
      await until(() => statuses()[1] === "completed", "automatic queue delivery after lowering");
      const providerLog = (await logs()).map(([method]) => method);
      seen.providerTurns = providerLog.filter(method => method === "turn/start").length;
      assert.equal(seen.providerTurns, 2);
      assert.ok(!providerLog.includes("fixture/launch"), "the instance environment reached the provider");
      const stored = JSON.parse(await readFile(file, "utf8"));
      assert.equal(stored.defaultRuntimeMode ?? "full-access", "full-access");
      assert.equal(stored.providerInstances.custom.config.binaryPath, "/unused");
      assert.equal(stored.providerInstances.custom.environment[0].value, "ignored");
      return seen;
    } finally {
      ws.close();
    }
  }, env);
}
const root = await mkdtemp(path.join(tmpdir(), "t3-mode-limit-"));
try {
  const official = await observe(process.argv[2], path.join(root, "official"));
  const go = await observe(process.argv[3], path.join(root, "go"));
  assert.deepEqual(go, official);
  console.log(Object.keys(go).length + " matching managed runtime policy observations");
} finally {
  await rm(root, { recursive: true, force: true });
}
