// Extract the in-page accessibility renderer used by the pinned upstream browser.
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { runInNewContext } from "node:vm";

const upstream = createRequire(
  resolve(process.argv[2], "apps/server/package.json"),
);
const pkg = dirname(upstream.resolve("playwright-core/package.json"));
if (JSON.parse(readFileSync(join(pkg, "package.json"))).version !== "1.64.1")
  throw Error("Expected the Playwright browser renderer from T3 Code 0.1.13");
const bundle = readFileSync(join(pkg, "lib/coreBundle.js"), "utf8");
const literal = bundle
  .split("\n")
  .find(
    (line) =>
      /^\s*source\d* = '/.test(line) &&
      line.includes("function generateAriaTree("),
  );
const source = runInNewContext(literal.slice(literal.indexOf("=") + 1));
const start = source.indexOf("// packages/isomorphic/ariaSnapshot.ts");
if (start < 0) throw Error("Missing browser accessibility implementation");
const entry =
  source.slice(start) +
  `
export function snapshot(body) {
  const options = {mode:"ai", boxes:true, refPrefix:""};
  const tree = generateAriaTree(body, options);
  const {json} = renderAriaTreeAsJSON(tree, options);
  return {text:renderAriaSnapshotAsYaml(json), refs:tree.refs};
}`;
const web = createRequire(resolve(process.argv[2], "apps/web/package.json"));
const { rolldown } = await import(
  pathToFileURL(web.resolve("vite/rolldown")).href
);
const banner = ["NOTICE", "LICENSE"]
  .map((name) => readFileSync(join(pkg, name), "utf8"))
  .join("\n");
const builder = await rolldown({
  input: "browser-aria",
  platform: "browser",
  plugins: [
    {
      name: "browser-aria",
      resolveId(id) {
        if (id === "browser-aria") return id;
      },
      load(id) {
        if (id === "browser-aria") return entry;
      },
    },
  ],
});
try {
  await builder.write({
    file: fileURLToPath(
      new URL("../internal/server/previewaria/renderer.js", import.meta.url),
    ),
    format: "iife",
    name: "playwrightAria",
    minify: true,
    banner: "/*!\n" + banner + "\n*/",
  });
} finally {
  await builder.close();
}
