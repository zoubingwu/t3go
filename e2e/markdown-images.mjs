import assert from "node:assert/strict";
import { mkdtemp, mkdir, rename, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { firstFrame, withServer } from "./server-fixture.mjs";

const png = Buffer.from(
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGNwaDgAAAKEAYEml6crAAAAAElFTkSuQmCC",
  "base64",
);
for (const binary of process.argv.slice(2)) {
  const dir = await mkdtemp(join(tmpdir(), "t3-markdown-image-"));
  try {
    const workspaceRoot = join(dir, "workspace");
    await mkdir(workspaceRoot);
    const image = join(dir, "local screenshot #1.png");
    await writeFile(image, png);
    await writeFile(join(workspaceRoot, "preview.png"), png);
    await withServer(binary, dir, async (db, get, auth) => {
      const call = async (method, payload) => {
        const result = await firstFrame(auth, method, payload);
        assert.equal(result._tag, "Success", JSON.stringify(result));
        return result.value;
      };
      const projectId = "image-project",
        threadId = "image-thread";
      await call("projects.mutate", {
        type: "project.create",
        commandId: "project",
        projectId,
        workspaceRoot,
        title: "Images",
      });
      await call("orchestration.launchThread", {
        commandId: "launch",
        projectId,
        threadId,
        title: "Markdown images",
        runtimeMode: "auto",
        interactionMode: "default",
        modelSelection: { instanceId: "codex", model: "fixture" },
        workspaceStrategy: { type: "root" },
      });
      for (const reference of [{ path: image }, { path: "preview.png", hostOnly: true }]) {
        const resource = { _tag: "media-file", threadId, ...reference };
        const asset = await call("assets.createUrl", { resource });
        assert.deepEqual(asset.imageDimensions, { width: 1, height: 1 });
        assert.ok(asset.fileRevision);
        const response = await get(asset.relativeUrl, false);
        assert.equal(response.status, 200);
        assert.equal(response.headers.get("content-type"), "image/png");
        assert.deepEqual(Buffer.from(await response.arrayBuffer()), png);
        const renamedURL = asset.relativeUrl.replace(/[^/]+$/, "unrelated.png");
        assert.equal((await get(renamedURL, false)).status, 404);
        if (reference.path === image) {
          const range = await fetch(auth.base + asset.relativeUrl, {
            headers: { range: "bytes=0-7" },
          });
          assert.equal(range.status, 206);
          assert.deepEqual(Buffer.from(await range.arrayBuffer()), png.subarray(0, 8));
          await rename(image, image + ".old");
          await writeFile(image, png);
          assert.equal((await get(asset.relativeUrl, false)).status, 404);
          const replacement = await call("assets.createUrl", { resource });
          assert.notEqual(replacement.fileRevision, asset.fileRevision);
        }
      }
      for (const [resource, mime] of [
        [{ _tag: "workspace-file", threadId, path: "page.html" }, "text/html"],
        [{ _tag: "media-file", threadId, path: "film.mp4" }, "video/mp4"],
        [{ _tag: "draft-workspace-file", cwd: workspaceRoot, path: "audio.wav" }, "audio/wav"],
        [{ _tag: "workspace-file", threadId, path: "report.pdf" }, "application/pdf"],
        [{ _tag: "media-file", threadId, path: "type.woff2" }, "font/woff2"],
        [{ _tag: "media-file", threadId, path: "raw.bin", disposition: "attachment" }, "application/octet-stream"],
      ]) {
        await writeFile(join(workspaceRoot, resource.path), "0123456789");
        const asset = await call("assets.createUrl", { resource });
        const seek = mime.startsWith("audio/") || mime.startsWith("video/");
        const response = await fetch(auth.base + asset.relativeUrl, {
          headers: seek ? { range: "bytes=3-5" } : {},
        });
        assert.equal(response.status, seek ? 206 : 200, resource.path);
        assert.equal(response.headers.get("content-type").split(";")[0], mime);
        const body = await response.text();
        if (mime === "text/html") assert.ok(body.includes("0123456789"));
        else assert.equal(body, seek ? "345" : "0123456789");
        if (mime === "text/html") assert.match(response.headers.get("content-security-policy"), /sandbox/);
        if (resource.disposition) assert.match(response.headers.get("content-disposition"), /^attachment/);
      }
      const rejected = await firstFrame(auth, "assets.createUrl", {
        resource: { _tag: "media-file", threadId, path: "raw.bin" },
      });
      assert.equal(rejected._tag, "Failure");
      db.prepare("UPDATE auth_sessions SET scopes=?").run('["orchestration:read"]');
      const denied = await firstFrame(auth, "assets.createUrl", {
        resource: { _tag: "media-file", threadId, path: image },
      });
      assert.equal(denied._tag, "Failure");
    });
    console.log(binary + " serves signed file previews, range requests and downloads");
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
