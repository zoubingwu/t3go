// Compare files, selections, rollback and MCP replies against the pinned release.
import assert from "node:assert/strict";
import {
  mkdir,
  mkdtemp,
  readFile,
  readdir,
  writeFile,
  rm,
  symlink,
  rename,
} from "node:fs/promises";
import { join, resolve } from "node:path";
import { tmpdir } from "node:os";
import { withServer } from "./server-fixture.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
const [official, go] = process.argv.slice(2).map((p) => resolve(p));
const root = await mkdtemp(join(tmpdir(), "t3-theme-mcp-"));
const file = {
  version: 1,
  name: "  \u5b57\u4f53  ",
  appearance: "dark",
  canvas: "#123",
  accent: "#aabbcc",
  colors: { foreground: " #fff ", accent: "red" },
  variants: { light: { canvas: "white" } },
  css: '.a{background:url("data:text/plain,a")}/* decoration */',
};
async function exercise(binary, dir, restart) {
  await mkdir(dir);
  const records = {};
  const checked = await withServer(
    binary,
    dir,
    async (db, get, auth) => {
      const full = await mcpClient(auth, "full-access"),
        reader = await mcpClient(auth, "read-only"),
        limited = await mcpClient(auth, "auto");
      const themeDir = join(dir, "userdata/themes"),
        settingsPath = join(dir, "userdata/settings.json");
      const call = async (label, action, args, fail = false, token = full) => {
        const resp = await outsideCall(auth.base, token, "t3_theme_" + action, args);
        assert.equal(resp?.isError, fail, label + " " + resp?.content[0].text);
        records[label] = resp.content[0].text.replaceAll(themeDir, "<themeDir>");
        if (!fail) assert.deepEqual(resp.structuredContent, JSON.parse(resp.content[0].text));
        return resp.structuredContent;
      };
      await call("empty", "read", {}, false, reader);
      await call("unknown id", "read", { themeId: "missing" }, true);
      await call("stock file", "read", { themeId: "t3-code" }, true);
      await call("needs input", "set", {}, true);
      await call("no id", "set", { theme: file, appearance: "light" }, true);
      await call("reader", "set", { themeId: "grove" }, true, reader);
      await call("limited", "set", { appearance: "dark" }, true, limited);
      await call("missing theme", "set", { themeId: "missing" }, true);
      await call("invalid id", "set", { themeId: "dark" }, true);
      await call("invalid name", "set", { themeId: "Example" }, true);
      await call("reserved", "set", { themeId: "grove", theme: file }, true);
      await call(
        "empty colors",
        "set",
        { themeId: "local", theme: { name: "lonely", appearance: "dark" } },
        true,
      );
      await call("bad color", "set", { themeId: "local", theme: { ...file, canvas: "fff" } }, true);
      await call(
        "external CSS",
        "set",
        {
          themeId: "local",
          theme: { ...file, css: ".a {background:url(https://example.invalid/a)}" },
        },
        true,
      );
      await call(
        "ignored color keys",
        "set",
        {
          themeId: "local",
          theme: { name: "ignored", appearance: "dark", colors: { "not-a-role": 17 } },
        },
        true,
      );
      await call("appearance only", "set", { appearance: "light" });
      const appearance = JSON.parse(await readFile(settingsPath)).defaultAppearanceSetAt;
      assert(Number.isFinite(Date.parse(appearance)));
      await call("builtin", "set", { themeId: "iris" });
      assert.equal(JSON.parse(await readFile(settingsPath)).defaultAppearanceSetAt, appearance);
      await call("publish", "set", { themeId: "local", theme: file, appearance: "system" });
      const persisted = await readFile(join(themeDir, "local.json"), "utf8");
      records["persisted"] = persisted;
      await writeFile(join(themeDir, "local.png"), "placeholder");
      const detail = await call("detail", "read", { themeId: "local" });
      assert.equal(detail.published[0].hasBackground, true);
      await call("again", "set", {
        themeId: "local",
        theme: { ...file, css: "", name: "Changed" },
      });
      await call("replaced", "read", { themeId: "local" });
      const prior = await readFile(join(themeDir, "local.json"), "utf8");
      await rename(settingsPath, settingsPath + ".saved");
      await mkdir(settingsPath);
      try {
        await call(
          "failed settings write",
          "set",
          { themeId: "local", theme: { ...file, name: "Should roll back" } },
          true,
        );
        assert.equal(await readFile(join(themeDir, "local.json"), "utf8"), prior);
      } finally {
        await rm(settingsPath, { recursive: true });
        await rename(settingsPath + ".saved", settingsPath);
      }
      await call("stock", "set", { themeId: "t3-code" });
      await call("selected stock", "read", {});
      await symlink(join(themeDir, "local.json"), join(themeDir, "occupied.json"));
      await call("occupied", "set", { themeId: "occupied", theme: file }, true);
      await rm(join(themeDir, "occupied.json"));
      for (let i = 0; i < 31; i++) await writeFile(join(themeDir, "t" + i + ".json"), persisted);
      await call("must not evict", "set", { themeId: "a", theme: file }, true);
      assert(!(await readdir(themeDir)).includes("a.json"));
      await call("past limit", "set", { themeId: "zz", theme: file }, true);
      assert(!(await readdir(themeDir)).includes("zz.json"));
      return (await call("restore after refused publish", "read", { themeId: "local" })).theme;
    },
    { PATH: "/usr/bin:/bin" },
  );
  await withServer(
    restart,
    dir,
    async (db, get, auth) => {
      const r = await outsideCall(auth.base, await mcpClient(auth, "read-only"), "t3_theme_read", {
        themeId: "local",
      });
      assert.deepEqual(r.structuredContent.theme, checked);
    },
    { PATH: "/usr/bin:/bin" },
  );
  return records;
}
try {
  const ref = await exercise(official, join(root, "official"), go);
  const got = await exercise(go, join(root, "go"), official);
  for (const name of Object.keys(ref)) assert.equal(got[name], ref[name], name);
  console.log(
    Object.keys(ref).length + " theme MCP observations and both restart directions matched",
  );
} finally {
  await rm(root, { force: true, recursive: true });
}
