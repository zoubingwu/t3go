// Run the release's document examples through both isolated workers and paired HTTP uploads.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdtemp, readFile, writeFile, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import vm from "node:vm";
import { crc32 } from "node:zlib";
import { stripTypeScriptTypes } from "node:module";
import { documentZip as zip } from "./fixtures/document-zip.mjs";
import { firstFrame, withServer } from "./server-fixture.mjs";
const [official, go, checkout = process.env.T3GO_UPSTREAM] =
  process.argv.slice(2);
assert(
  official && go && checkout,
  "pass the official binary, Go binary and pinned upstream checkout",
);
const digest = (b) => createHash("sha256").update(b).digest("hex");
const source = await readFile(
  path.join(checkout, "apps/server/src/provider/userInputAttachments.test.ts"),
  "utf8",
);
assert.equal(
  digest(source),
  "53cfba574d83b9318a54fe0dae020c0dacd9cdec58daed96a7a4961d7498a0e1",
);
const start = source.indexOf(
  "const drawing =",
  source.indexOf('it.effect("preserves office structure'),
);
const end = source.indexOf(
  "for (const [caseIndex, item] of cases.entries())",
  start,
);
assert(start >= 0 && end > start);
const examples = vm.runInNewContext(
  stripTypeScriptTypes(source.slice(start, end) + "\ncases"),
  { Buffer },
);
const cases = examples.map(({ ext, parts, expected }, i) => ({
  label: i + "." + ext,
  ext,
  bytes: zip(parts),
  expected,
}));
for (const ext of ["docx", "xlsx", "pptx", "odt", "ods", "odp", "epub"]) {
  cases.push({
    label: "broken." + ext,
    ext,
    bytes: Buffer.from("not a document"),
  });
  cases.push({ label: "empty." + ext, ext, bytes: zip({}) });
}
cases.push({
  label: "deflate.docx",
  ext: "docx",
  bytes: zip(
    { "word/document.xml": "<document><p>Compressed \u4e2d\u6587</p></document>" },
    () => true,
  ),
  expected: ["Compressed \u4e2d\u6587"],
});
for (const [name, xml] of Object.entries({
  "late-declaration": ' \n<?xml version="1.0"?><p>Text</p>',
  "nbsp-outside": "\u00a0<p>Text</p>",
  "cdata-outside": "<![CDATA[ ]]><p>Text</p>",
  "multiple-colons": "<w:body><a:b:c>Text</a:b:c></w:body>",
  "escaped-name": "<a_t3:b_t3:c_t3>Text</a_t3:b_t3:c_t3>",
})) {
  cases.push({
    label: name + ".docx",
    ext: "docx",
    bytes: zip({ "word/document.xml": xml }),
  });
}
cases.push({
  label: "image-description.epub",
  ext: "epub",
  bytes: zip({
    "META-INF/container.xml": '<c><rootfile full-path="book.opf"/></c>',
    "book.opf": '<b><item id="a" href="a.xhtml"/><itemref idref="a"/></b>',
    "a.xhtml":
      '<html><p>Start<img alt="Dog\n  and\thorse&#10;stable"/>End</p></html>',
  }),
});
cases.push({
  label: "split-unicode.xlsx",
  ext: "xlsx",
  bytes: zip({
    "xl/workbook.xml": '<w><sheet name="A" id="s"/></w>',
    "xl/_rels/workbook.xml.rels":
      '<Relationships><Relationship Id="s" Target="s.xml"/></Relationships>',
    "xl/s.xml":
      '<s><row><c t="inlineStr"><r><t>_xD83D_</t></r><r><t>_xDE00_</t></r></c><c t="inlineStr"><r><t>_x005F_x1234_</t></r></c></row></s>',
  }),
  expected: ["😀", "_x1234_"],
});
// Some ZIP writers store the canonical Unicode path in a central-directory extra field.
function unicodePathArchive() {
  const name = "fallback.xml",
    target = Buffer.from("word/document.xml");
  const archive = zip({ [name]: "<p>Unicode path</p>" });
  const end = archive.subarray(-22),
    central = end.readUInt32LE(16);
  const extra = Buffer.alloc(9 + target.length);
  extra.writeUInt16LE(0x7075);
  extra.writeUInt16LE(5 + target.length, 2);
  extra[4] = 1;
  extra.writeUInt32LE(crc32(Buffer.from(name)), 5);
  target.copy(extra, 9);
  archive.writeUInt16LE(extra.length, central + 30);
  end.writeUInt32LE(end.readUInt32LE(12) + extra.length, 12);
  return Buffer.concat([archive.subarray(0, -22), extra, end]);
}
cases.push({
  label: "unicode-path.docx",
  ext: "docx",
  bytes: unicodePathArchive(),
  expected: ["Unicode path"],
});
cases.push({
  label: "entry-limit.docx",
  ext: "docx",
  bytes: zip(
    Object.fromEntries(Array.from({ length: 2049 }, (_, i) => [String(i), ""])),
  ),
});
cases.push({
  label: "compressed-limit.docx",
  ext: "docx",
  bytes: zip(
    { "word/document.xml": "<p>" + "Text".repeat(30000) + "</p>" },
    () => true,
  ),
});
cases.push({
  label: "input-limit.docx",
  ext: "docx",
  bytes: Buffer.alloc(16 * 1024 * 1024 + 1),
});
const counts = new Map();
let checks = 0;
const failures = [];
function compare(label, a, b) {
  checks++;
  if (
    (a === null && b === null) ||
    (Buffer.isBuffer(a) && Buffer.isBuffer(b) && a.equals(b))
  )
    return;
  if (!Buffer.isBuffer(a) || !Buffer.isBuffer(b)) {
    failures.push([label, String(a).slice(0, 90), String(b).slice(0, 90)]);
    return;
  }
  let index = 0;
  while (index < Math.min(a.length, b.length) && a[index] === b[index]) index++;
  const snippet = (v) =>
    v.subarray(Math.max(index - 20, 0), index + 80).toString();
  failures.push([label, index, a.length, b.length, snippet(a), snippet(b)]);
}
async function optionalFile(file) {
  try {
    return await readFile(file);
  } catch (e) {
    if (e.code !== "ENOENT") throw e;
    return null;
  }
}
async function upload(client, home, c) {
  const r = await firstFrame(client, "attachments.createUploadUrl", {
    name: c.label,
    mimeType: "application/octet-stream",
    sizeBytes: c.bytes.length,
    type: "file",
  });
  assert.equal(r._tag, "Success");
  const { attachmentId, relativeUrl } = r.value;
  assert.equal(
    (await fetch(client.base + relativeUrl, { method: "POST", body: c.bytes }))
      .status,
    204,
  );
  const file = path.join(
    home,
    "userdata",
    "attachments",
    attachmentId + "." + c.ext,
  );
  assert((await readFile(file)).equals(c.bytes));
  return optionalFile(file + ".txt");
}
function worker(binary, home, file, ext) {
  const r = spawnSync(binary, ["__document-text", file, "." + ext], {
    env: { ...process.env, HOME: home, T3CODE_HOME: home },
    timeout: 20000,
    maxBuffer: 5 * 1024 * 1024,
  });
  assert.ifError(r.error);
  assert([0, 2].includes(r.status), String(r.stderr));
  return { status: r.status, text: r.status === 0 ? r.stdout : null };
}
const upstreamHome = await mkdtemp(path.join(os.tmpdir(), "t3-doc-official-"));
const goHome = await mkdtemp(path.join(os.tmpdir(), "t3-doc-go-"));
try {
  await withServer(official, upstreamHome, async (_db, _http, upstream) => {
    await withServer(go, goHome, async (_goDb, _goHttp, port) => {
      for (const c of cases) {
        const file = path.join(goHome, c.label);
        await writeFile(file, c.bytes);
        const baseline = worker(official, upstreamHome, file, c.ext),
          actual = worker(go, goHome, file, c.ext);
        if (c.expected) {
          assert.equal(baseline.status, 0, c.label);
          for (const expected of c.expected)
            assert(baseline.text.includes(expected), c.label);
        }
        compare(c.label + " worker", baseline.text, actual.text);
        const [a, b] = await Promise.all([
          upload(upstream, upstreamHome, c),
          upload(port, goHome, c),
        ]);
        compare(
          c.label + " upstream cache",
          c.bytes.length > 16 * 1024 * 1024 ? null : baseline.text,
          a,
        );
        compare(c.label + " Go cache", a, b);
        counts.set(c.ext, 1 + (counts.get(c.ext) ?? 0));
      }
    });
  });
  console.log(Object.fromEntries(counts));
  assert.deepEqual(failures, []);
  console.log(
    cases.length +
      " archives, " +
      checks +
      " matching worker and upload observations",
  );
} finally {
  await Promise.all([
    rm(upstreamHome, { recursive: true, force: true }),
    rm(goHome, { recursive: true, force: true }),
  ]);
}
