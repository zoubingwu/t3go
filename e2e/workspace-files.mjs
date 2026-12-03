// Run the editor, file picker and project tree through the real paired RPC transport.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash, randomUUID } from "node:crypto";
import {
  mkdtemp,
  mkdir,
  readFile,
  realpath,
  rm,
  symlink,
  writeFile,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { firstFrame, withServer } from "./server-fixture.mjs";
const binaries = process.argv.slice(2).map((s) => path.resolve(s));
const utf8Bom = Buffer.from([239, 187, 191]);
async function exercise(binary) {
  const dir = await realpath(
    await mkdtemp(path.join(os.tmpdir(), "t3go-files-")),
  );
  const base = path.join(dir, "server"),
    cwd = path.join(dir, "project"),
    work = path.join(base, "worktrees", "paper"),
    outside = path.join(dir, "notes");
  const results = [];
  const capture = (name, value) => {
    const stable = JSON.stringify(value, (_, v) =>
      typeof v === "string" && v.length > 2000
        ? `bytes=${Buffer.byteLength(v)},sha256=${createHash("sha256").update(v).digest("hex")}`
        : v,
    ).replaceAll(dir, "<temp>");
    results.push([name, JSON.parse(stable)]);
  };
  try {
    for (const d of [
      base,
      work,
      outside,
      cwd,
      ...["src", "empty", "excluded", "temp", ".hidden"].map((s) =>
        path.join(cwd, s),
      ),
    ])
      await mkdir(d, { recursive: true });
    execFileSync("git", ["init", "-q", cwd]);
    for (const [file, text] of Object.entries({
      ".gitignore": "excluded/\n*.local\n",
      ".ignore": "temp/\n",
      Root: "needle\n",
      "src/a.txt": "Abc 😀 abc abcd\nneedle needle\n",
      "src/b.txt": "needle\r\n",
      "notes.local": "ignored",
      "temp/note": "needle",
      "excluded/note": "needle",
      ".hidden/dot": "hidden",
      photo: "GIF89a",
      "photo.png": "binary file extension",
      "long.txt": "x".repeat(510) + "😀tail\n" + "x".repeat(520) + "tail\n",
      "old.txt": Buffer.concat([utf8Bom, Buffer.from("old")]),
      "data.dat": Buffer.from([120, 0, 1]),
      broken: Buffer.from([192, 175]),
      run: "#!/usr/bin/env python3\n",
    }))
      await writeFile(path.join(cwd, file), text);
    await symlink("src", path.join(cwd, "linked-dir"));
    await symlink("src/a.txt", path.join(cwd, "linked-file"));
    await symlink("../notes", path.join(cwd, "linked-notes"));
    await writeFile(path.join(outside, "external.md"), "report");
    const max = 1024 * 1024;
    await writeFile(path.join(work, "exact"), Buffer.alloc(max, 97));
    await writeFile(
      path.join(work, "split"),
      Buffer.concat([Buffer.alloc(max - 1, 97), Buffer.from("\u4e16x")]),
    );
    await writeFile(
      path.join(work, "bom"),
      Buffer.concat([utf8Bom, Buffer.from("draft")]),
    );
    await withServer(binary, base, async (db, open, conn) => {
      const call = (tag, p) => firstFrame(conn, tag, p);
      const check = async (tag, p, expected = "Success") => {
        const out = await call(tag, p);
        assert.equal(
          out._tag,
          expected,
          tag + " " + JSON.stringify(out).slice(0, 250),
        );
        capture(tag, out);
        return out.value;
      };
      const read = (relativePath, more = {}, expected = "Success") =>
        check("projects.readFile", { cwd, relativePath, ...more }, expected);
      for (const file of [
        "src/a.txt",
        "src/../Root",
        "linked-file",
        "linked-dir/b.txt",
        "old.txt",
        path.join(outside, "external.md"),
        "~/../notes/external.md",
      ])
        await read(file);
      for (const file of ["absent", "sub/missing"])
        await read(file, { allowMissing: true });
      for (const file of ["absent", "..", "src", "data.dat", "broken"])
        await read(file, {}, "Failure");
      for (const f of ["exact", "split"]) await read(f, { cwd: work });
      const paths = [
        cwd,
        path.join(cwd, ".hidden"),
        path.join(cwd, "photo"),
        path.join(cwd, "run"),
        path.join(cwd, "old.txt"),
        "relative",
        "~/none",
        path.join(cwd, "photo"),
        "missing",
        path.join(base, "userdata", "statev2.sqlite"),
      ];
      await check("filesystem.getMetadata", { paths });
      for (const p of [
        { paths: [] },
        { paths: Array(65).fill("a") },
        { paths: [1] },
        { paths: ["x".repeat(513)] },
      ])
        await check("filesystem.getMetadata", p, "Failure");
      for (const p of [
        { cwd, partialPath: "./" },
        { cwd, partialPath: "./s" },
        { cwd, partialPath: "./.h" },
        { partialPath: cwd + "/linked-" },
        { cwd, partialPath: "./not-there/" },
      ])
        await check(
          "filesystem.browse",
          p,
          p.partialPath.endsWith("not-there/") ? "Failure" : "Success",
        );
      await check("filesystem.browse", { partialPath: "./s" }, "Failure");
      for (const p of [
        {},
        { directoryPath: "" },
        { directoryPath: "src" },
        { directoryPath: "linked-dir" },
        { directoryPath: "excluded" },
      ])
        await check("projects.listEntries", { cwd, ...p });
      for (const p of [
        { directoryPath: "absent" },
        { directoryPath: "../notes" },
        { cwd: path.join(cwd, "Root") },
        { cwd: cwd + "/missing" },
      ])
        await check("projects.listEntries", { cwd, ...p }, "Failure");
      for (const query of [undefined, "LOcal", "no match"])
        await check("projects.listIgnoredFiles", { cwd, query });
      const search = (query, opts = {}) =>
        check("projects.searchContents", {
          cwd,
          query,
          limit: 20,
          caseSensitive: false,
          wholeWord: false,
          useRegex: false,
          ...opts,
        });
      await search("needle");
      await search("abc", { wholeWord: true });
      await search("😀");
      await search("ABC", { caseSensitive: true });
      await search("n[a-z]+e", { useRegex: true });
      await search("tail");
      await search("tail", { wholeWord: true });
      await search("😀tail");
      for (const opts of [
        { query: "", kind: "directory" },
        { query: "", imageOnly: true },
        { query: "*.txt", kind: "file" },
        { query: "*.{txt,png}", kind: "file" },
        { query: "src/b", limit: 5 },
        { query: "", kind: "file", limit: 4 },
        { query: "@/src/a.txt", limit: 1 },
        { query: "linked-file", kind: "file" },
      ])
        await check("projects.searchEntries", { cwd, limit: 25, ...opts });
      await check(
        "projects.searchEntries",
        { cwd: base, query: "test", limit: 4 },
        "Failure",
      );
      await check("projects.listEntries", { cwd: base }, "Failure");
      await check(
        "projects.searchContents",
        {
          cwd: base,
          query: "test",
          limit: 4,
          useRegex: false,
          caseSensitive: true,
          wholeWord: false,
        },
        "Failure",
      );
      const put = (cwd, relativePath, contents, result) =>
        check("projects.writeFile", { cwd, relativePath, contents }, result);
      await put(outside, "note", "no", "Failure");
      await put(work, "sub/deep/new.txt", "new");
      await put(work, "bom", "keep");
      capture(
        "saved BOM",
        (await readFile(path.join(work, "bom"))).toString("base64"),
      );
      await put(work, "bom", "\uFEFFonly one");
      capture(
        "one BOM",
        (await readFile(path.join(work, "bom"))).toString("base64"),
      );
      await put(work, "sub/deep/new.txt", "replaced");
      await read("sub/deep/new.txt", { cwd: work });
      for (const rel of ["../other", ".git/config"])
        await put(work, rel, "refused", "Failure");
      await mkdir(path.join(work, "folder"));
      await put(work, "folder", "directory", "Failure");
      for (const [tag, p] of [
        ["projects.writeFile", { cwd: work, relativePath: "file" }],
        ["projects.readFile", { cwd, relativePath: "" }],
        [
          "projects.readFile",
          { cwd, relativePath: "Root", allowMissing: "yes" },
        ],
        [
          "projects.searchContents",
          {
            cwd,
            query: "x",
            limit: 0,
            wholeWord: true,
            useRegex: true,
            caseSensitive: true,
          },
        ],
      ])
        await check(tag, p, "Failure");
      const added = await call("projects.mutate", {
        type: "project.create",
        commandId: randomUUID(),
        projectId: randomUUID(),
        title: "Paper",
        workspaceRoot: cwd,
        trackedFolders: [{ name: "Notes", path: outside }],
      });
      assert.equal(added._tag, "Success", JSON.stringify(added));
      await put(cwd, "src/registered.txt", "project write");
      await put(outside, "tracked.txt", "tracked write");
      await read("src/registered.txt");
      await read("tracked.txt", { cwd: outside });
      const original = db
        .prepare("SELECT scopes FROM auth_sessions")
        .get().scopes;
      db.prepare("UPDATE auth_sessions SET scopes=?").run(
        '["filesystem:read"]',
      );
      await read("Root");
      await put(work, "restricted", "deny", "Failure");
      db.prepare("UPDATE auth_sessions SET scopes=?").run('["terminal:read"]');
      await read("Root", {}, "Failure");
      await check("filesystem.getMetadata", { paths: [cwd] }, "Failure");
      db.prepare("UPDATE auth_sessions SET scopes=?").run(original);
      const pending = Array.from({ length: 8 }, () =>
        call("projects.readFile", { cwd, relativePath: "src/a.txt" }),
      );
      for (const out of await Promise.all(pending)) {
        assert.equal(out._tag, "Success");
        capture("parallel read", out.value);
      }
    });
    await withServer(binary, base, async (_, __, conn) => {
      const out = await firstFrame(conn, "projects.readFile", {
        cwd: work,
        relativePath: "sub/deep/new.txt",
      });
      assert.equal(out.value.contents, "replaced");
      capture("restart", out);
    });
    return results;
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const [official, go] = await Promise.all(binaries.map(exercise));
assert.equal(go.length, official.length);
for (let i = 0; i < go.length; i++)
  assert.deepEqual(go[i], official[i], `case ${i}: ${go[i][0]}`);
console.log(`Matched ${go.length} workspace RPC and persisted-file results.`);
