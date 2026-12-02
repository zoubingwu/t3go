// Start a turn from the CLI, submit its result using the provider's credential, then read it after restart.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { join, resolve } from "node:path";
import { tmpdir } from "node:os";
import { promisify } from "node:util";
import { withServer, until, firstFrame } from "./server-fixture.mjs";
import { peerProvider, mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
const exec = promisify(execFile);
async function exercise(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-result-"));
  try {
    const env = await peerProvider(dir);
    const schema = join(dir, "result-schema.json");
    await writeFile(
      schema,
      JSON.stringify({
        type: "object",
        properties: { done: { type: "boolean" } },
        required: ["done"],
        additionalProperties: false,
      }),
    );
    const expected = { done: true };
    let threadId, runId;
    await withServer(
      binary,
      dir,
      async (db, _, auth) => {
        assert.equal(
          (
            await firstFrame(auth, "projects.mutate", {
              type: "project.create",
              projectId: "p",
              commandId: "p",
              title: "Project",
              workspaceRoot: dir,
            })
          )._tag,
          "Success",
        );
        const cli = exec(
          binary,
          [
            "thread",
            "start",
            "p",
            "Review the project",
            "--provider",
            "codex",
            "--model",
            "fixture",
            "--output-schema",
            schema,
            "--wait",
            "--json",
            "--base-dir",
            dir,
            "--log-level",
            "error",
          ],
          {
            cwd: dir,
            env: { ...process.env, ...env, HOME: dir, T3CODE_HOME: dir, DO_NOT_TRACK: "1" },
            timeout: 60000,
          },
        );
        cli.catch(() => {});
        try {
          const live = await until(
            () =>
              db
                .prepare(
                  "SELECT p.thread_id,a.run_id FROM orchestration_v2_projection_provider_turns p JOIN orchestration_v2_projection_run_attempts a ON a.attempt_id=p.run_attempt_id WHERE p.status='running'",
                )
                .get(),
            "CLI started the model",
          );
          threadId = live.thread_id;
          runId = live.run_id;
          const history = (await readFile(env.T3GO_FIXTURE_LOG, "utf8"))
            .trim()
            .split("\n")
            .map(JSON.parse);
          const config = history.find(([name]) => name === "thread/start")[1].config[
            "mcp_servers.t3-code"
          ];
          const bearer = config.http_headers.Authorization.slice(7);
          const submit = (json) => outsideCall(auth.base, bearer, "t3_submit_output", { json });
          for (const [json, message] of [
            ["broken", "`json` is not valid JSON text."],
            [
              '{"done":"yes"}',
              'The result does not match the schema.\nExpected boolean\n  at ["done"]',
            ],
            ["{}", 'The result does not match the schema.\nMissing key\n  at ["done"]'],
            [
              '{"done":true,"other":1}',
              'The result does not match the schema.\nExpected no excess property\n  at ["other"]',
            ],
          ]) {
            const rejected = await submit(json);
            assert.equal(rejected.isError, true, JSON.stringify(rejected));
            assert.equal(JSON.parse(rejected.content[0].text).message, message);
          }
          const submitted = await submit(JSON.stringify(expected));
          assert.equal(submitted.isError, false, JSON.stringify(submitted));
          assert.equal(submitted.structuredContent.runId, runId);
        } finally {
          await writeFile(env.T3GO_FIXTURE_GATE, "");
        }
        const { stdout } = await cli;
        const response = JSON.parse(stdout);
        assert.equal(response.status, "completed");
        assert.equal(response.runId, runId);
        assert.deepEqual(response.output, expected);
      },
      env,
    );
    await withServer(
      binary,
      dir,
      async (_, __, auth) => {
        const token = await mcpClient(auth, "read-only");
        const waited = await outsideCall(auth.base, token, "t3_thread_wait", {
          threadId,
          runId,
          untilOutput: true,
          timeoutMs: 1,
        });
        assert.deepEqual(waited.structuredContent.output, expected);
        assert.equal(waited.structuredContent.timedOut, false);
      },
      env,
    );
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
for (const path of process.argv.slice(2)) {
  await exercise(resolve(path));
  console.log("Structured run output via CLI, MCP and restart passed:", path);
}
