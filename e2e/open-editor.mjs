// Capture the editor's argv after launching through the paired frontend's RPC.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { basename, join, resolve } from "node:path";
import { tmpdir } from "node:os";
import { setTimeout as delay } from "node:timers/promises";
import { connect, withServer } from "./server-fixture.mjs";

async function exercise(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-editor-"));
  const bin = join(dir, "bin"),
    root = join(dir, "Example project"),
    file = join(root, "main.go"),
    log = join(dir, "launch.log");
  try {
    await mkdir(bin);
    await mkdir(root);
    await writeFile(file, "package main\n");
    const cli = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "1.0.0"; exit 0; fi
printf '%s\\0' "\${0##*/}" "$@" >> "$EDITOR_RECORD"
printf '\\n' >> "$EDITOR_RECORD"
`;
    for (const name of ["code", "goland", "cursor"])
      await writeFile(join(bin, name), cli, { mode: 0o755 });
    await withServer(
      binary,
      dir,
      async (db, _, auth) => {
        const c = await connect(auth);
        try {
          const cfg = await c.call("server.getConfig", {});
          assert.equal(cfg._tag, "Success");
          const ids = cfg.value.availableEditors;
          for (const id of ["cursor", "vscode", "goland"])
            assert.ok(ids.includes(id), JSON.stringify(ids));
          assert.ok(ids.indexOf("cursor") < ids.indexOf("vscode"));
          let count = 0;
          async function open(editor, p, expected) {
            const result = await c.call("shell.openInEditor", { editor, ...p });
            assert.equal(result._tag, "Success", JSON.stringify(result));
            let calls = [];
            for (let i = 0; i < 80 && calls.length <= count; i++) {
              try {
                calls = (await readFile(log, "utf8"))
                  .trim()
                  .split("\n")
                  .filter(Boolean)
                  .map((line) => line.split("\0").slice(0, -1));
              } catch (e) {
                if (e.code !== "ENOENT") throw e;
              }
              if (calls.length <= count) await delay(25);
            }
            assert.deepEqual(calls[count++], expected);
          }
          await open("vscode", { cwd: root }, ["code", "--new-window", root]);
          await open(
            "vscode",
            { cwd: file, position: { line: 7, column: 3 } },
            ["code", "--goto", file + ":7:3"],
          );
          await open("vscode", { cwd: file + ":7" }, [
            "code",
            "--goto",
            file + ":7",
          ]);
          await open("cursor", { cwd: file, position: {} }, [
            "cursor",
            "--classic",
            file,
          ]);
          await open(
            "goland",
            {
              cwd: "~/Example project/main.go",
              projectRoot: "~/Example project",
              position: { line: 7, column: 3 },
            },
            ["goland", root, "--line", "7", "--column", "2", file],
          );
          if (process.platform === "darwin") {
            assert.equal(cfg.value.shellRevealInFileManagerKind, "finder");
            const missing = file + ".missing";
            const failed = await c.call("shell.openInEditor", {
              cwd: missing,
              editor: "file-manager",
              reveal: true,
            });
            assert.equal(
              failed.cause[0].error._tag,
              "ExternalLauncherRevealTargetMissingError",
            );
          }
          db.prepare("UPDATE auth_sessions SET scopes=?").run(
            '["orchestration:read"]',
          );
          const readOnly = await connect(auth);
          try {
            const reply = await readOnly.call("shell.openInEditor", {
              editor: "vscode",
              cwd: file,
            });
            assert.equal(reply._tag, "Failure");
            assert.equal(
              reply.cause[0].error.requiredPermission,
              "orchestration:operate",
            );
          } finally {
            readOnly.close();
          }
        } finally {
          c.close();
        }
      },
      { PATH: bin + ":/usr/bin:/bin", EDITOR_RECORD: log },
    );
    console.log(
      basename(binary),
      "opened the project, positioned files, and completed host file-manager checks",
    );
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
assert.ok(process.argv.length >= 3, "pass a server executable");
for (const path of process.argv.slice(2)) await exercise(resolve(path));
