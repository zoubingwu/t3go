// Pause only the isolated server's document worker while clients read and retry the upload.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtemp, readFile, readdir, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { firstFrame, withServer } from "./server-fixture.mjs";
import { documentZip } from "./fixtures/document-zip.mjs";

async function workers(parent, file) {
  if (process.platform === "linux") {
    const tasks = "/proc/" + parent + "/task/";
    const children = await Promise.all(
      (await readdir(tasks)).map((id) =>
        readFile(tasks + id + "/children", "utf8").catch(() => ""),
      ),
    );
    const ids = new Set(children.join(" ").trim().split(/\s+/).filter(Boolean));
    const found = [];
    for (const id of ids) {
      const args = (
        await readFile("/proc/" + id + "/cmdline", "utf8").catch(() => "")
      ).split("\0");
      if (
        args.includes("__document-text") &&
        args.some((arg) => path.basename(arg) === file)
      )
        found.push(Number(id));
    }
    return found;
  }
  assert.equal(process.platform, "darwin");
  const children = spawnSync("pgrep", ["-P", String(parent)], {
    encoding: "utf8",
  });
  if (children.status === 1) return [];
  assert.equal(children.status, 0);
  return children.stdout
    .trim()
    .split(/\s+/)
    .map(Number)
    .filter((id) => {
      const args = spawnSync("ps", ["-o", "command=", "-p", String(id)], {
        encoding: "utf8",
      }).stdout;
      return (
        args.includes(" __document-text ") &&
        args.includes("/" + file + " .docx")
      );
    });
}

async function waitFor(fn, label) {
  const start = Date.now();
  while (Date.now() - start < 4000) {
    const value = await fn();
    if (value) return value;
    await delay(10);
  }
  throw Error("Timed out waiting for " + label);
}
const body = documentZip({
  "word/document.xml": "<d>" + "<p>Row</p>".repeat(60000) + "</d>",
});
const binaries = process.argv.slice(2);
assert.equal(binaries.length, 2, "pass the official release and the Go binary");
for (const binary of binaries.map((name) => path.resolve(name))) {
  const home = await mkdtemp(path.join(os.tmpdir(), "t3-document-retry-"));
  try {
    await withServer(binary, home, async (_db, _http, client) => {
      const request = await firstFrame(client, "attachments.createUploadUrl", {
        type: "file",
        name: "rows.docx",
        mimeType: "application/octet-stream",
        sizeBytes: body.length,
      });
      assert.equal(request._tag, "Success");
      const { attachmentId, relativeUrl } = request.value;
      const file = attachmentId + ".docx",
        dir = path.join(home, "userdata", "attachments");
      const post = (bytes) =>
        fetch(client.base + relativeUrl, {
          method: "POST",
          body: bytes,
          signal: AbortSignal.timeout(15000),
        });
      const uploading = [post(body)];
      let stopped;
      try {
        stopped = await waitFor(async () => {
          const [pid] = await workers(client.pid, file);
          if (pid) {
            try {
              process.kill(pid, "SIGSTOP");
              return pid;
            } catch (error) {
              if (error.code !== "ESRCH") throw error;
            }
          }
        }, "the uploaded file's worker");
        uploading.push(post(body));
        await waitFor(
          async () =>
            (await readdir(dir)).filter(
              (name) => name.startsWith(file + ".") && name.endsWith(".part"),
            ).length === 2,
          "both uploads to be staged",
        );
        const conflict = Buffer.from(body);
        conflict[0] ^= 1;
        const other = await fetch(client.base + relativeUrl, {
          method: "POST",
          body: conflict,
          signal: AbortSignal.timeout(3500),
        });
        assert.equal(other.status, 409);
        assert.equal(await other.text(), "Attachment already uploaded.");
        const asset = await firstFrame(client, "assets.createUrl", {
          resource: { _tag: "attachment", attachmentId, fileName: "rows.docx" },
        });
        assert.equal(asset._tag, "Success");
        const raw = await fetch(client.base + asset.value.relativeUrl, {
          signal: AbortSignal.timeout(3500),
        });
        assert.equal(raw.status, 200);
        assert(Buffer.from(await raw.arrayBuffer()).equals(body));
        assert.deepEqual(await workers(client.pid, file), [stopped]);
      } finally {
        if (stopped) process.kill(stopped, "SIGCONT");
        const results = await Promise.allSettled(uploading);
        for (const result of results) {
          assert.equal(result.status, "fulfilled");
          assert.equal(result.value.status, 204);
        }
      }
      const sidecar = await readFile(path.join(dir, file + ".txt"), "utf8");
      assert.equal(sidecar, Array(60000).fill("Row").join("\n"));
      assert.deepEqual(
        (await readdir(dir)).filter((name) => name.startsWith(file)).sort(),
        [file, file + ".txt"],
      );
    });
  } finally {
    await rm(home, { recursive: true, force: true });
  }
}
console.log(
  "Concurrent uploads shared one document worker. Conflicts and downloads completed during extraction.",
);
