// Exercise registrations and session rules on an owned OpenCode process of each major version.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { createServer } from "node:http";
import { appendFileSync, readFileSync } from "node:fs";
import { mkdtemp, mkdir, writeFile, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { connect, withServer, until } from "./server-fixture.mjs";

if (process.argv[2] === "provider") {
  const [, , , version, log, ...args] = process.argv;
  if (args.includes("--version")) {
    console.log(version);
    process.exit(0);
  }
  if (args[0] !== "serve") process.exit(1);
  const port = Number(args.find((v) => v.startsWith("--port=")).split("=")[1]);
  createServer(async (req, res) => {
    const body = [];
    for await (const chunk of req) body.push(chunk);
    const record = {
      path: new URL(req.url, "http://localhost").pathname,
      method: req.method,
      data: body.length ? JSON.parse(Buffer.concat(body)) : null,
    };
    if (record.data?.config?.headers?.Authorization)
      record.data.config.headers.Authorization = "<credential>";
    appendFileSync(log, JSON.stringify(record) + "\n");
    res.setHeader("Content-Type", "application/json");
    if (record.path === "/session" || record.path === "/api/session") {
      res.writeHead(503).end("{}");
      return;
    }
    res.end("{}");
  }).listen(port, "127.0.0.1", () =>
    console.log("server listening on http://127.0.0.1:" + port),
  );
} else {
  const binary = path.resolve(process.argv[2]),
    tmp = await mkdtemp(path.join(os.tmpdir(), "t3-opencode-tools-"));
  const quote = (s) => "'" + s.replaceAll("'", "'\\''") + "'";
  try {
    await withServer(binary, tmp, async (_db, _get, auth) => {
      const client = await connect(auth);
      const call = async (tag, args) => {
        const res = await client.call(tag, args);
        assert.equal(res._tag, "Success", JSON.stringify(res));
        return res.value;
      };
      try {
        const repo = path.join(tmp, "repo");
        await mkdir(repo);
        await call("projects.mutate", {
          type: "project.create",
          commandId: "p",
          projectId: "p",
          workspaceRoot: repo,
          title: "Tools",
        });
        for (const version of ["1.15.13", "2.2.6"]) {
          const id = "test-" + version.split(".")[0],
            threadId = "thread-" + id,
            executable = path.join(tmp, id),
            log = executable + ".jsonl";
          await writeFile(log, "");
          await writeFile(
            executable,
            "#!/bin/sh\nexec " +
              [
                process.execPath,
                fileURLToPath(import.meta.url),
                "provider",
                version,
                log,
              ]
                .map(quote)
                .join(" ") +
              ' "$@"\n',
            { mode: 0o755 },
          );
          await call("server.updateSettings", {
            providerInstanceMutation: {
              operation: "upsert",
              instanceId: id,
              instance: {
                driver: "opencode",
                enabled: true,
                config: { binaryPath: executable },
              },
            },
            patch: {
              disabledSkills: ["fixture-skill"],
              mcpServers: {
                docs: {
                  enabled: true,
                  transport: {
                    type: "stdio",
                    command: "echo",
                    args: ["docs"],
                    env: [],
                  },
                },
              },
            },
          });
          await call("orchestration.launchThread", {
            commandId: id,
            threadId,
            projectId: "p",
            title: id,
            runtimeMode: "approval-required",
            interactionMode: "default",
            modelSelection: { instanceId: id, model: "fixture/agent" },
            workspaceStrategy: { type: "root" },
            initialMessage: {
              messageId: "m-" + id,
              text: "start",
              attachments: [],
            },
          });
          const rows = await until(() => {
            const records = readFileSync(log, "utf8")
              .trim()
              .split("\n")
              .filter(Boolean)
              .map(JSON.parse);
            return (
              records.some((r) =>
                ["/api/session", "/session"].includes(r.path),
              ) && records
            );
          }, "OpenCode session request");
          const v2 = version.startsWith("2"),
            userName = v2
              ? "t3u-" +
                createHash("sha256")
                  .update(threadId)
                  .digest("hex")
                  .slice(0, 8) +
                "-docs"
              : "docs";
          const added = rows.find(
            (r) =>
              (r.data?.name === userName || r.path.endsWith("/" + userName)) &&
              r.data?.config,
          );
          assert.deepEqual(added?.data.config, {
            type: "local",
            command: ["echo", "docs"],
            environment: {},
          });
          const session = rows.find((r) =>
            ["/api/session", "/session"].includes(r.path),
          ).data;
          if (v2) {
            assert.ok(
              session.permissions.some(
                (r) => r.action === userName + "_*" && r.effect === "allow",
              ),
            );
            assert.ok(
              session.permissions.some(
                (r) => r.action === "t3u-*" && r.effect === "deny",
              ),
            );
            assert.ok(
              session.permissions.some(
                (r) =>
                  r.action === "skill" &&
                  r.resource === "fixture-skill" &&
                  r.effect === "deny",
              ),
            );
          } else
            assert.ok(
              session.permission.some(
                (r) =>
                  r.permission === "skill" &&
                  r.pattern === "fixture-skill" &&
                  r.action === "deny",
              ),
            );
        }
      } finally {
        client.close();
      }
    });
    console.log(
      "OpenCode 1.x and 2.x received their configured tools and disabled skill rules.",
    );
  } finally {
    await rm(tmp, { recursive: true, force: true });
  }
}
