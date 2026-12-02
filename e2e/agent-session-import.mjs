// Import local CLI transcripts through the same RPCs as the project picker.
import assert from "node:assert/strict";
import {
  mkdir,
  mkdtemp,
  realpath,
  rm,
  writeFile,
  readFile,
} from "node:fs/promises";
import { fileURLToPath } from "node:url";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";
import { peerProvider } from "./peer-mcp-checks.mjs";

const codexId = "350174a2-bea6-40a4-9970-d10306751139";
const claudeId = "640174a2-bea6-40a4-9970-d10306751139";
const providers = [
  ["codex", codexId, "Codex"],
  ["claudeAgent", claudeId, "Claude"],
];
async function withClient(binary, base, env, visit) {
  await withServer(
    binary,
    base,
    async (_, __, auth) => {
      const c = await connect(auth);
      try {
        const call = async (tag, input) => {
          const r = await c.call(tag, input, 25000);
          assert.equal(r._tag, "Success", JSON.stringify(r));
          return r.value;
        };
        await visit(c, call);
      } finally {
        c.close();
      }
    },
    env,
  );
}
async function importProject(call, work) {
  const scan = async () => {
    const { candidates } = await call("agentSessions.scan", {});
    assert.ok(candidates.length, JSON.stringify(candidates));
    return candidates.find((v) => v.path === work);
  };
  const candidate = await scan();
  assert.ok(candidate, "missing project " + work);
  assert.deepEqual(candidate.sources, ["claudeAgent", "codex"]);
  assert.equal(candidate.threadCount, 2);
  assert.equal(candidate.alreadyImported, false);
  await call("projects.mutate", {
    type: "project.create",
    projectId: "sample",
    commandId: "create",
    workspaceRoot: work,
    title: "Imported",
  });
  assert.equal((await scan()).projectId, "sample");
  const importSessions = () =>
    call("agentSessions.import", {
      projectId: "sample",
      expectedWorkspaceRoot: work,
    });
  assert.deepEqual(await importSessions(), {
    importedCount: 2,
    skippedCount: 0,
  });
  assert.deepEqual(await importSessions(), {
    importedCount: 0,
    skippedCount: 0,
  });
  for (const [provider, id, who] of providers) {
    const threadId = "import:" + provider + ":" + id;
    const p = await call("orchestration.getThreadProjection", {
      threadId,
    });
    assert.equal(p.thread.historyOrigin, "v1_import");
    assert.equal(p.thread.title, "Original " + who + " question");
    assert.deepEqual(
      p.messages.map((m) => [m.role, m.text]),
      [
        ["user", "Original " + who + " question"],
        ["assistant", "Original " + who + " answer"],
      ],
    );
  }
}

async function continueSessions(c, call, log) {
  for (const [provider, id] of providers) {
    const threadId = "import:" + provider + ":" + id;
    const stream = c.stream("orchestration.subscribeThread", {
      threadId,
      requestCompletionMarker: true,
      acceptBoundedSnapshot: true,
    });
    await call("orchestration.dispatchCommand", {
      type: "message.dispatch",
      threadId,
      commandId: "send-" + provider,
      messageId: "follow-" + provider,
      text: "Continue imported history",
      createdBy: "user",
      creationSource: "web",
      attachments: [],
      dispatchMode: { type: "start_immediately" },
    });
    await until(
      () =>
        stream.list.some((v) => {
          if (v.event?.type !== "run.updated") return false;
          const run = v.event.payload;
          assert.notEqual(run.status, "failed", JSON.stringify(run));
          return run.status === "completed";
        }),
      "imported " + provider + " reply",
    );
    const resultState = await call("orchestration.getThreadProjection", {
      threadId,
    });
    assert.equal(
      resultState.messages.at(-1).text,
      provider === "codex"
        ? "Review complete."
        : "Imported conversation continued.",
    );
  }
  const actions = (await readFile(log, "utf8"))
    .trim()
    .split("\n")
    .map((x) => JSON.parse(x));
  assert.ok(
    actions.some(
      ([method, params]) =>
        method === "thread/resume" && params.threadId === codexId,
    ),
    "expected original Codex session",
  );
}

async function exercise(binary, restart = binary) {
  const dir = await realpath(await mkdtemp(join(tmpdir(), "t3-import-")));
  try {
    const work = join(dir, "Imported project"),
      codex = join(dir, ".codex"),
      claude = join(dir, ".claude");
    const session = join(codex, "sessions", "2026", "01", "14"),
      project = join(claude, "projects", "example");
    await Promise.all(
      [work, session, project].map((d) => mkdir(d, { recursive: true })),
    );
    const timestamp = new Date().toISOString();
    const lines = (rows) =>
      rows.map((row) => JSON.stringify({ timestamp, ...row })).join("\n") +
      "\n";
    await writeFile(
      join(session, "rollout-2026-01-14T12-00-00-" + codexId + ".jsonl"),
      lines([
        { type: "session_meta", payload: { id: codexId, cwd: work } },
        { type: "turn_context", payload: { model: "gpt-5" } },
        {
          type: "event_msg",
          payload: { type: "user_message", message: "Original Codex question" },
        },
        {
          type: "response_item",
          payload: {
            type: "message",
            role: "assistant",
            content: [{ type: "output_text", text: "Original Codex answer" }],
          },
        },
      ]),
    );
    await writeFile(
      join(project, claudeId + ".jsonl"),
      lines([
        {
          type: "user",
          cwd: work,
          sessionId: claudeId,
          message: { role: "user", content: "Original Claude question" },
        },
        {
          type: "assistant",
          cwd: work,
          sessionId: claudeId,
          message: {
            role: "assistant",
            model: "claude-sonnet-4-6",
            content: [{ type: "text", text: "Original Claude answer" }],
          },
        },
      ]),
    );
    const base = join(dir, "server");
    await mkdir(base);
    const env = await peerProvider(dir);
    env.CODEX_HOME = codex;
    env.CLAUDE_CONFIG_DIR = claude;
    env.PI_CODING_AGENT_DIR = join(dir, ".pi/agent");
    env.T3GO_FIXTURE_REPORT = "Continue imported history";
    await writeFile(env.T3GO_FIXTURE_GATE, "");
    const binaryPath = join(dir, "bin", "claude");
    const script = fileURLToPath(
      new URL("./fixtures/claude-conversation.mjs", import.meta.url),
    );
    await writeFile(
      binaryPath,
      '#!/bin/sh\nexec "' + process.execPath + '" "' + script + '" "$@"\n',
      { mode: 0o755 },
    );
    await mkdir(join(base, "userdata"));
    await writeFile(
      join(base, "userdata", "settings.json"),
      JSON.stringify({
        providerInstances: {
          claudeAgent: {
            driver: "claudeAgent",
            enabled: true,
            config: { binaryPath, homePath: claude },
          },
        },
      }),
    );
    await writeFile(join(base, "fixture-session"), claudeId);
    await withClient(binary, base, env, (c, call) => importProject(call, work));
    await withClient(restart, base, env, (c, call) =>
      continueSessions(c, call, env.T3GO_FIXTURE_LOG),
    );
    console.log(
      binary,
      "→",
      restart,
      "imported and continued both original sessions after restart",
    );
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
assert.ok(process.argv.length >= 3, "pass a server executable");
const binaries = process.argv.slice(2).map((p) => resolve(p));
for (const binary of binaries)
  for (const restart of binaries) await exercise(binary, restart);
