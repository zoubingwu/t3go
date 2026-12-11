// Package the production build for go:embed. Normal Go builds use the checked-in assets.
import { readdir, readFile, writeFile, mkdir, unlink } from "node:fs/promises";
import { basename, join } from "node:path";
import { gzipSync } from "node:zlib";

const output = new URL("../internal/web/assets/", import.meta.url);
const files = await readdir(process.argv[2], { recursive: true, withFileTypes: true });
const assets = new Map();
const upstreamVersion = (
  await readFile(new URL("../UPSTREAM_VERSION", import.meta.url), "utf8")
).trim();
let raw = 0,
  packed = 0;
for (const file of files.filter((file) => file.isFile())) {
  let bytes = await readFile(join(file.parentPath, file.name));
  if (file.name === "licenses.txt") {
    const upstream = await readFile(new URL("./UPSTREAM-LICENSE", import.meta.url));
    bytes = Buffer.concat([
      bytes,
      Buffer.from(`\nT3 Code frontend v${upstreamVersion}\n`),
      upstream,
    ]);
  }
  raw += bytes.length;
  const name = basename(file.name) + ".gz";
  if (assets.has(name)) throw Error("Duplicate asset: " + name);
  const compressed = gzipSync(bytes, { level: 9 });
  assets.set(name, compressed);
  packed += compressed.length;
}
if (!assets.has("index.html.gz") || !assets.has("licenses.txt.gz"))
  throw Error("Incomplete web build");
if (raw > 10_000_000) throw Error("Web assets exceed 10 MB before compression");
await mkdir(output, { recursive: true });
for (const [name, bytes] of assets) await writeFile(new URL(name, output), bytes);
for (const name of await readdir(output)) {
  if (name.endsWith(".gz") && !assets.has(name)) await unlink(new URL(name, output));
}
console.log(`Web assets: ${raw} bytes raw, ${packed} bytes embedded.`);
