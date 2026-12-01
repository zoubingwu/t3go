// Compare the released settings RPCs, live config stream and user-owned files.
import assert from "node:assert/strict";
import {
  mkdtemp,
  mkdir,
  readFile,
  writeFile,
  rm,
  rename,
  chmod,
  stat,
  symlink,
  readlink,
} from "node:fs/promises";
import path from "node:path";
import os from "node:os";
import { setTimeout as delay } from "node:timers/promises";
import { connect, firstFrame, withServer, until } from "./server-fixture.mjs";
const [official, go] = process.argv.slice(2);
assert(official && go);
const baseline = new Map();
const up = "server.upsertKeybinding",
  del = "server.removeKeybinding",
  get = "server.getConfig";
const make = (key, command = "terminal.toggle", when) => ({
  key,
  command,
  ...(when === undefined ? {} : { when }),
});
async function exercise(binary, reference) {
  const home = await mkdtemp(path.join(os.tmpdir(), "t3-keys-"));
  const dir = path.join(home, "userdata"),
    file = path.join(dir, "keybindings.json"),
    marker = path.join(dir, "keybindings-migrations");
  const optional = async (p) =>
    readFile(p, "utf8").catch((e) => {
      if (e.code === "ENOENT") return null;
      throw e;
    });
  const check = (label, value) => {
    value = JSON.parse(
      JSON.stringify(value)
        .replaceAll(home, "<home>")
        .replace(/t3-write-[A-Za-z0-9]{6}(?=')/g, "t3-write-<random>"),
    );
    if (reference) {
      assert(!baseline.has(label), label);
      baseline.set(label, value);
    } else {
      assert(baseline.has(label), label);
      assert.deepEqual(value, baseline.get(label), label);
    }
  };
  const state = (r) =>
    r._tag === "Failure"
      ? r
      : { keybindings: r.value.keybindings, issues: r.value.issues };
  const run = (fn) => withServer(path.resolve(binary), home, fn);
  try {
    await run(async (db, _, c) => {
      const call = (m, p) => firstFrame(c, m, p);
      check("fresh resolved", state(await call(get, {})));
      check("fresh files", [await optional(file), await optional(marker)]);
      const ws = await connect(c),
        sub = ws.stream("subscribeServerConfig", {});
      const events = () =>
        sub.list.filter((e) => e.type === "keybindingsUpdated");
      try {
        await until(
          () => sub.list.some((e) => e.type === "snapshot"),
          "config snapshot",
        );
        const external = async (label, text, method = "write") => {
          const n = events().length;
          if (method === "delete") await rm(file);
          else if (method === "rename") {
            await writeFile(file + ".new", text);
            await rename(file + ".new", file);
          } else await writeFile(file, text);
          await until(() => events().length > n, label);
          const s = state(await call(get, {}));
          check(label, s);
          assert.deepEqual(events().at(-1).payload, s);
        };
        await external(
          "hand edited",
          '[// comment\n{"key":" CMD + ESC ","command":"terminal.toggle","when":"editor&&(!draft||tabs.active)"}, {"key":"ctrl++","command":"preview.zoomIn"},]',
        );
        const repeat = events().length;
        await writeFile(file, (await readFile(file, "utf8")) + "\n");
        await delay(245);
        assert.equal(events().length, repeat);
        const edit = async (label, m, p, expected = "Success") => {
          const n = events().length,
            r = await call(m, p);
          assert.equal(r._tag, expected, label);
          check(label, r);
          check(label + " bytes", await optional(file));
          if (expected === "Success") {
            await until(() => events().length > n, label + " notification");
            assert.deepEqual(events().at(-1).payload, r.value);
          }
        };
        await edit("equivalent replace", up, {
          ...make(" control + space ", "terminal.toggle", " sidebar "),
          replace: make(
            "meta+escape",
            "terminal.toggle",
            "editor && (!draft || tabs.active)",
          ),
        });
        await edit(
          "upsert again",
          up,
          make("ctrl+space", "terminal.toggle", "sidebar"),
        );
        await edit(
          "remove equivalent",
          del,
          make("space+ctrl", "terminal.toggle", "((sidebar))"),
        );
        await edit("inherited siblings", up, make("mod+w", "chat.new"));
        await edit(
          "remove absent still publishes",
          del,
          make("unknownkey", "chat.new"),
        );
        await edit(
          "invalid expression saved",
          up,
          make("a", "script.a.run", "a & b"),
        );
        await edit(
          "invalid shortcut saved",
          up,
          make("ctrl+++", "script.a.run"),
        );
        const forms = [
          "++",
          "+",
          "meta++",
          "ctrl++b",
          "F20",
          "İ",
          "İ".repeat(33),
          "alt+optION+shift+x",
          "x+y",
          "mod",
          "\uFEFFspace",
        ];
        for (const [i, k] of forms.entries())
          await edit("shortcut " + i, up, make(k, "script.form.run"));
        for (const [i, w] of [
          "a||b&&c",
          "!(!a && b)",
          "_a.b-c || false",
          "!".repeat(64) + "x",
          "!".repeat(65) + "x",
          "(".repeat(64) + "a" + ")".repeat(64),
          "(".repeat(65) + "a" + ")".repeat(65),
          "a && 💬",
        ].entries())
          await edit("when " + i, up, make("k", "script.when.run", w));
        for (const [i, p] of [
          {},
          { key: 1 },
          make(""),
          make("a", "newer.command"),
          make("a", 2),
          make("a", "script." + "a".repeat(25) + ".run"),
          make("a", "script.test.run", " ".repeat(5)),
          make("😀".repeat(33)),
          make("a", "chat.new", "a".repeat(257)),
          { ...make("a"), replace: 3 },
          { ...make("a"), replace: {} },
          { ...make("a"), replace: make("a", "unknown") },
          make("a", "script.a.run", 23),
        ].entries())
          await edit("decode " + i, up, p, "Failure");
        await edit("wire null", up, {
          ...make("a", "script.valid.run", null),
          replace: null,
        });
        await external(
          "future entries",
          '[null,{},{"key":"k","command":"future.api","extra":{"z":"<&","2":3,"1":4}},{"key":"x","command":"script.a.run","when":null}, {"key":"s","command":"thread.stop","unknown":true}]',
          "rename",
        );
        await edit("preserve unknown", up, make("m", "script.edit.run"));
        await edit(
          "remove known beside unknown",
          del,
          make("s", "thread.stop"),
        );
        await external("bad file", "{ invalid");
        await edit("bad file rejected", up, make("x"), "Failure");
        await external("wrong root", "{}");
        await edit("wrong root rejected", del, make("x"), "Failure");
        await external("file deleted", null, "delete");
        await edit("save after deletion", up, make("V", "chat.new"));
        const many = Array.from({ length: 255 }, (_, i) =>
          make("k", "script.n" + i + ".run"),
        );
        await external("full custom list", JSON.stringify(many));
        await edit(
          "no room for siblings",
          up,
          make("mod+k", "usage.period.quarter"),
          "Failure",
        );
        await edit("last free slot", up, make("last", "script.last.run"));
        await edit("trim oldest", up, make("overflow", "script.overflow.run"));
        const oversized = [...many, ...many.slice(0, 12)].map((v, i) => ({
          ...v,
          key: "f" + i,
        }));
        await external("oversized config", JSON.stringify(oversized));
        await edit(
          "trim oversized config",
          up,
          make("o", "script.overflow.run"),
        );
        const saved = db
          .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
          .get().scopes;
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["orchestration:read"]',
        );
        await edit("read-only upsert", up, make("x"), "Failure");
        await edit("read-only remove", del, make("x"), "Failure");
        await edit("validate before auth", up, {}, "Failure");
        db.prepare("UPDATE auth_sessions SET scopes=?").run(saved);
        await external("clear for parallel writes", "[]");
        const pairs = Array.from({ length: 12 }, (_, i) =>
          make("K" + i, "script.parallel-" + i + ".run"),
        );
        const writes = await Promise.all(pairs.map((p) => call(up, p)));
        assert(writes.every((r) => r._tag === "Success"));
        const stored = JSON.parse(await optional(file));
        assert.deepEqual(
          stored.map((r) => r.command).sort(),
          pairs.map((r) => r.command).sort(),
        );
        check(
          "parallel disk",
          stored.sort((a, b) => a.command.localeCompare(b.command)),
        );
        // A directory in place of the file must not leave the last successful snapshot cached.
        await rm(file);
        await mkdir(file);
        await delay(250);
        check("directory read", state(await call(get, {})));
        check("directory write", await call(up, make("k")));
        await rm(file, { recursive: true });
        await external(
          "repair file",
          '[{"key":"r","command":"script.repaired.run"}]',
        );
        await chmod(file, 0o640);
        await edit("edit preserves mode", up, make("r", "script.mode.run"));
        check("mode", (await stat(file)).mode & 0o777);
      } finally {
        sub.stop();
        ws.close();
      }
    });
    const alongside = make(
      "mod+alt+enter",
      "composer.sendBackground",
      "composerFocus && draftThreadRoute",
    );
    const late = make("mod+enter", alongside.command, alongside.when);
    const boot = async (label) => {
      await run(async (_db, _http, c) => {
        const result = state(await firstFrame(c, get, {}));
        check(label + " state", result);
        const bytes = await optional(file);
        check(label + " file", bytes);
        check(label + " migrations", await optional(marker));
      });
    };
    await rm(marker, { force: true });
    await writeFile(
      file,
      JSON.stringify([alongside, make("mod+b", "script.sidebar.run")]),
    );
    await boot("v1 migration");
    await writeFile(file, JSON.stringify([alongside]));
    await boot("does not reapply migration");
    await rm(marker, { force: true });
    await writeFile(
      file,
      JSON.stringify([alongside, { ...late, when: "false" }]),
    );
    await boot("disabled late default");
    await writeFile(marker, "other-migration\n");
    await writeFile(file, "[false]");
    await boot("bad entries skip migration");
    const capacity = Array.from({ length: 255 }, (_, i) =>
      make("x", "script.full-" + i + ".run"),
    );
    await writeFile(file, JSON.stringify([...capacity, alongside]));
    await boot("migration held at capacity");
    await writeFile(file, JSON.stringify([alongside]));
    await boot("migration gains room");
    const linked = path.join(home, "dotfiles", "keys.json");
    await mkdir(path.dirname(linked));
    await rm(file);
    await symlink(linked, file);
    await boot("broken symlink target created");
    await run(async (_db, _http, c) => {
      const r = await firstFrame(c, up, make("k", "script.symlink.run"));
      check("symlink edit", r);
      assert.equal(await readlink(file), linked);
      check("symlink content", await optional(linked));
      if (process.getuid?.() !== 0) {
        const parent = path.dirname(linked);
        try {
          await chmod(parent, 0o555);
          check(
            "write denied",
            await firstFrame(c, up, make("f", "script.denied.run")),
          );
          await chmod(linked, 0);
          check(
            "read denied",
            await firstFrame(c, del, make("f", "script.denied.run")),
          );
          await chmod(parent, 0);
          check(
            "directory access denied",
            await firstFrame(c, up, make("f", "script.denied.run")),
          );
        } finally {
          await chmod(parent, 0o700);
          await chmod(linked, 0o640);
        }
        check(
          "retry after permission restored",
          await firstFrame(c, up, make("f", "script.fixed.run")),
        );
      }
    });
    // The final link points through a linked parent. Its relative target uses the real parent.
    await rm(file);
    const dotdir = path.dirname(linked),
      nested = path.join(dotdir, "nested"),
      alias = path.join(home, "alias");
    await mkdir(nested);
    await symlink(nested, alias);
    await symlink("../keys.json", path.join(nested, "active"));
    await symlink(path.join(alias, "active"), file);
    await run(async (_db, _http, c) => {
      const r = await firstFrame(c, up, make("tab", "script.relative.run"));
      check("nested relative symlink", r);
      assert.equal(r._tag, "Success");
      assert(
        JSON.parse(await readFile(linked, "utf8")).some(
          (v) => v.command === "script.relative.run",
        ),
      );
      assert.equal(await optional(path.join(home, "keys.json")), null);
    });
  } finally {
    await rm(home, { recursive: true, force: true });
  }
}
await exercise(official, true);
await exercise(go, false);
const shared = await mkdtemp(path.join(os.tmpdir(), "t3-key-handoff-"));
try {
  const read = async (c) => {
    const r = await firstFrame(c, get, {});
    assert.equal(r._tag, "Success");
    return { keybindings: r.value.keybindings, issues: r.value.issues };
  };
  let expected;
  for (const [i, binary] of [official, go, official].entries()) {
    await withServer(path.resolve(binary), shared, async (_db, _http, c) => {
      if (expected)
        assert.deepEqual(
          await read(c),
          expected,
          "read other backend's saved rules",
        );
      if (i < 2) {
        const r = await firstFrame(
          c,
          up,
          make(
            "ctrl+F" + (i + 1),
            "script.handoff-" + i + ".run",
            "active && !view",
          ),
        );
        assert.equal(r._tag, "Success");
        expected = r.value;
      }
    });
  }
} finally {
  await rm(shared, { recursive: true, force: true });
}
console.log(
  baseline.size +
    " matching shortcut observations plus bidirectional restart handoff",
);
