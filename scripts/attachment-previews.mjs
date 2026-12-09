// Capture the pinned browser bootstrap and native preview format table.
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
const root = path.resolve(process.argv[2]);
if (
  execFileSync("git", ["-C", root, "rev-parse", "HEAD"], {
    encoding: "utf8",
  }).trim() !== "4a68c84103da3859d8b363a009216590b1b795ed"
)
  throw Error("Expected v0.1.15");
const shared = path.join(root, "packages/shared/src");
const { hostPreviewMimeTypeFromExtension } = await import(
  path.join(shared, "filePreview.ts")
);
const {
  injectMcpAppThemeBootstrap: theme,
  injectMcpAppCookieBootstrap: cookie,
  injectMcpAppDocumentBootstrap: document,
} = await import(path.join(shared, "mcpApp.ts"));
const candidates = new Set();
for (const file of ["filePreview.ts", "mediaPreview.ts", "video.ts"]) {
  const src = readFileSync(path.join(shared, file), "utf8");
  for (const match of src.matchAll(/"\.?([a-z0-9-]+)"|^\s*(\w+): "/gm))
    candidates.add(match[1] ?? match[2]);
}
const formats = Object.fromEntries(
  [...candidates].sort().flatMap((ext) => {
    const mime = hostPreviewMimeTypeFromExtension("." + ext);
    return mime ? [[ext, mime]] : [];
  }),
);
const data = {
  formats,
  theme: theme("").slice("<!doctype html>".length),
  bridge: document(cookie("<!doctype html>")).slice("<!doctype html>".length),
};
writeFileSync(
  new URL("../internal/server/attachment_previews.json", import.meta.url),
  JSON.stringify(data, null, 2) + "\n",
);
