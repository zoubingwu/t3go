import { supportedHelp } from "./cli-help-fixture.mjs";
// Compare real theme commands, files, opt-in config streams and the signed image endpoint.
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import {
  mkdtemp,
  readFile,
  writeFile,
  rm,
  mkdir,
  rename,
  symlink,
  lstat,
  chmod,
  readdir,
  utimes,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { once } from "node:events";
import { setTimeout as delay } from "node:timers/promises";
import { binaryRelease, connect, firstFrame, withServer, until } from "./server-fixture.mjs";
const [official, native] = process.argv.slice(2).map((p) => path.resolve(p));
assert(official && native);
const home = await mkdtemp(path.join(os.tmpdir(), "t3-themes-"));
const root = path.join(home, "userdata"),
  folder = path.join(root, "themes"),
  settings = path.join(root, "settings.json");
const valid = {
  name: "  Snow  ",
  appearance: "light",
  canvas: "#abc",
  accent: "#aBC123",
};
const json = JSON.stringify;
const getFile = (p) =>
  readFile(p, "utf8").catch((e) => {
    if (e.code === "ENOENT") return null;
    throw e;
  });
const baseEnv = {
  ...process.env,
  HOME: home,
  T3CODE_HOME: home,
  NO_COLOR: "1",
  T3CODE_TELEMETRY_ENABLED: "false",
  DO_NOT_TRACK: "1",
};
const saved = new Map();
async function exercise(binary, other, ref) {
  const banners = new Map([binary, other].map((bin) => [bin, binaryRelease(bin).banner]));
  const check = (key, value) => {
    if (ref) {
      assert(!saved.has(key), key);
      saved.set(key, value);
    } else {
      assert(saved.has(key), key);
      assert.deepEqual(value, saved.get(key), key);
    }
  };
  const cmd = (args, bin = binary, env = baseEnv) => {
    const r = spawnSync(bin, ["theme", ...args], {
      cwd: home,
      env,
      encoding: "utf8",
      timeout: 20000,
      maxBuffer: 4 << 20,
    });
    assert.ifError(r.error);
    return r;
  };
  const run = (label, args, status = 0, bin = binary, env = baseEnv) => {
    const r = cmd(args, bin, env);
    assert.equal(
      r.status,
      status,
      label + " " + r.stderr + " " + r.stdout.slice(0, 250),
    );
    const normalize = (s) =>
      supportedHelp(s).replaceAll(banners.get(bin), "<release>").replaceAll("t3 theme", "t3go theme");
    const error = r.stdout.match(/ERROR \(#\d+\): ([^\n]+)/)?.[1];
    const warnings = [
      ...r.stdout.matchAll(/WARN \(#\d+\): ([^{\n]+)\s*\{/g),
    ].map((m) => m[1].trim());
    const out =
      error ||
      (warnings.length
        ? r.stdout.slice(r.stdout.search(/^(?:Environment theme|Published )/m))
        : r.stdout);
    check(label, [status, normalize(out), normalize(r.stderr), warnings]);
    return r;
  };
  const disk = async (label, file = settings) => {
    let raw = await getFile(file);
    if (raw !== null && raw.includes('"defaultThemeSetAt"')) {
      let s = JSON.parse(raw);
      if (s.defaultThemeSetAt !== undefined) {
        assert.equal(
          new Date(s.defaultThemeSetAt).toISOString(),
          s.defaultThemeSetAt,
        );
        raw = raw.replace(json(s.defaultThemeSetAt), '"<time>"');
      }
    }
    check(label, raw);
  };
  try {
    run("empty", ["show"]);
    await disk("read does not create settings");
    run("group help", []);
    for (const sub of ["show", "set", "clear"])
      run(sub + " help", [sub, "--help"]);
    run("missing argument", ["set"], 1);
    run("extra argument", ["show", "x"], 1);
    run("unknown flag", ["show", "--bad"], 1);
    run("unknown subcommand", ["oops"], 1);
    for (const [i, id] of [
      "missing",
      "light",
      "t3-code",
      "Ocean",
      "bad/unknown.json",
      " ",
    ].entries())
      run("invalid target " + i, ["set", id], 1);
    await mkdir(root, { recursive: true });
    await writeFile(
      settings,
      '{/* keep another version */"z":{"2":"a","1":"b"},"defaultThemeSetAt":"old","a":[1e2,"<&"],}',
    );
    run("builtin", ["set", "ocean", "--id", "ignored"]);
    await disk("preserve settings");
    run("show builtin", ["show"]);
    run("clear", ["clear"]);
    await disk("clear only two fields");
    const only = path.join(home, "custom.JSON");
    const bytes =
      "\uFEFF" + JSON.stringify({ ...valid, extra: "future" }, null, 3);
    await writeFile(only, bytes);
    run("publish source", ["set", "custom.JSON"]);
    check("published bytes", await getFile(path.join(folder, "custom.json")));
    await disk("publish selects");
    run("bare id", ["set", "custom"]);
    run("explicit id", ["set", "--id=custom-2", "custom.JSON"]);
    run("list custom", ["show"]);
    await writeFile(path.join(home, "standalone"), bytes);
    run("bare existing file is a name", ["set", "standalone"], 1);
    await writeFile(path.join(home, " spaced.json "), bytes);
    run("exact whitespace path", ["set", " spaced.json ", "--id", "spaces"]);
    await symlink(only, path.join(home, "source-link.json"));
    run("linked source", ["set", "source-link.json"]);
    for (const [i, id] of [
      "t3-chat",
      "t3-code",
      "t3-iris",
      "light",
      "a".repeat(49),
      "invalid.id",
    ].entries())
      run("invalid publish id " + i, ["set", "custom.JSON", "--id", id], 1);
    const sample = path.join(home, "sample.json");
    for (const [label, v] of [
      ["bad json", "{"],
      ["empty theme", "{}"],
      [
        "colorless",
        json({
          name: "n",
          appearance: "dark",
          variants: { dark: { text: "red" } },
        }),
      ],
      ["color pattern", json({ ...valid, accent: "red" })],
      ["css limit", json({ ...valid, css: "😀".repeat(50001) })],
      ["file limit", " ".repeat(616385)],
    ]) {
      await writeFile(sample, v);
      run(label, ["set", "sample.json"], 1);
      assert.equal(await getFile(path.join(folder, "sample.json")), null);
    }
    await mkdir(path.join(folder, "occupied.json"));
    run("directory collision", ["set", "--id", "occupied", "custom.JSON"], 1);
    await rm(path.join(folder, "occupied.json"), { recursive: true });
    const orig = await getFile(settings);
    await writeFile(settings, "{ bad");
    run("malformed show", ["show"], 1);
    run("malformed replace", ["set", "custom.JSON", "--id", "before"], 1);
    await disk("malformed untouched");
    assert.equal(await getFile(path.join(folder, "before.json")), null);
    await writeFile(settings, orig);
    if (process.getuid?.() !== 0) {
      const prior = await getFile(path.join(folder, "custom.json"));
      await writeFile(only, json({ ...valid, name: "new" }));
      await chmod(root, 0o555);
      try {
        run("failed settings rollback", ["set", "custom.JSON"], 1);
        run(
          "failed new publish rollback",
          ["set", "--id", "not-saved", "custom.JSON"],
          1,
        );
      } finally {
        await chmod(root, 0o700);
      }
      assert.equal(await getFile(path.join(folder, "custom.json")), prior);
      assert.equal(await getFile(path.join(folder, "not-saved.json")), null);
      assert(
        !(await readdir(folder)).some(
          (n) => n.includes(".rollback-") || n.includes(".staging-"),
        ),
      );
    }
    // Independent processes publish to one id. Any completed writer may win.
    const writers = Array.from({ length: 4 }, (_, i) => ({
      ...valid,
      name: "Writer " + i,
    }));
    const procs = await Promise.all(
      writers.map(async (m, i) => {
        const file = path.join(home, "writer-" + i + ".json");
        await writeFile(file, json(m));
        const child = spawn(binary, ["theme", "set", file, "--id", "shared"], {
          cwd: home,
          env: baseEnv,
          stdio: "ignore",
        });
        return (await once(child, "exit"))[0];
      }),
    );
    assert(procs.includes(0));
    assert(procs.every((s) => s === 0 || s === 1));
    const won = JSON.parse(await getFile(path.join(folder, "shared.json")));
    assert(writers.some((w) => json(w) === json(won)));
    check(
      "parallel writes select a complete theme",
      JSON.parse(await getFile(settings)).defaultTheme,
    );
    assert(
      !(await readdir(folder)).some(
        (n) => n.includes(".rollback-") || n.includes(".staging-"),
      ),
    );
    const damage = path.join(folder, "damaged.json");
    for (const [i, body] of [
      "not json",
      json({}),
      json({ ...valid, accent: "red" }),
      json({ ...valid, colors: { a: "  " } }),
      json({ ...valid, variants: { dark: null } }),
      json({ name: "dark", appearance: "dark" }),
    ].entries()) {
      await writeFile(damage, body);
      const result = run("scan warning " + i, ["show"]);
      // Both render the same diagnostic on the console; nested JavaScript stack frames are implementation-specific.
      const details = result.stdout;
      if (i < 5)
        assert(
          details.includes(
            [
              "Expected a valid JSON string",
              "Missing key",
              "Expected a string matching the RegExp",
              "Expected a non-blank string",
              "Expected object | undefined",
            ][i],
          ),
        );
    }
    await rm(damage);
    run("log level before subcommand", ["--log-level", "error", "show"]);
    run("invalid log level", ["show", "--log-level", "OFF"], 1);
    run("help after delimiter", ["set", "--", "--help"], 1);
    run("extra arguments", ["clear", "a", "b"], 1);
    run(
      "duplicate flags",
      ["set", "--id", "a", "--id", "b", "--id", "c", "ocean"],
      1,
    );
    run("illegal parent flag", ["--base-dir", "elsewhere", "show"], 1);
    const fake = path.join(home, ".t3", "dev");
    await mkdir(fake, { recursive: true });
    const runtime = {
      version: 1,
      pid: process.pid,
      port: 4999,
      origin: "http://127.0.0.1:4999",
      startedAt: new Date().toISOString(),
    };
    await writeFile(path.join(fake, "server-runtime.json"), json(runtime));
    const implicit = { ...baseEnv };
    delete implicit.T3CODE_HOME;
    run("implicit live dev", ["set", "iris"], 0, binary, implicit);
    await disk("dev settings", path.join(fake, "settings.json"));
    run("explicit uses userdata", ["--version"]);
    run(
      "explicit base-dir",
      ["set", "ember", "--base-dir", path.join(home, ".t3")],
      0,
      binary,
      implicit,
    );
    await disk(
      "explicit settings",
      path.join(home, ".t3", "userdata", "settings.json"),
    );
    const userRuntime = path.join(
      home,
      ".t3",
      "userdata",
      "server-runtime.json",
    );
    for (const [label, policy, expected] of [
      ["invalid recorded policy falls back to dev", {}, "iris"],
      ["null recorded policy uses userdata", null, "ember"],
      [
        "valid recorded policy uses userdata",
        { source: "file", organization: "test", fingerprint: "abc" },
        "ember",
      ],
    ]) {
      await writeFile(userRuntime, json({ ...runtime, managedPolicy: policy }));
      const shown = run(label, ["show"], 0, binary, implicit);
      assert(shown.stdout.includes(expected), shown.stdout);
    }
    await rm(folder, { recursive: true });
    await mkdir(folder);
    await writeFile(path.join(folder, "seed.json"), json(valid));
    await withServer(binary, home, async (db, _, client) => {
      const ctl = await connect(client),
        old = await connect(client);
      try {
        const current = ctl.stream("subscribeServerConfig", {
            environmentThemes: true,
          }),
          legacy = old.stream("subscribeServerConfig", {});
        const events = () =>
          current.list.filter((e) => e.type === "environmentThemesUpdated");
        await until(
          () => events().length && legacy.list.length,
          "initial theme stream",
        );
        const snap = current.list[0];
        check("initial snapshot", [
          snap.type,
          snap.config.environment.capabilities.environmentThemes,
          Object.hasOwn(snap.config, "environmentThemes"),
        ]);
        const last = () => events().at(-1).payload.themes;
        check("initial theme list", last());
        const slow = ctl.stream(
          "subscribeServerConfig",
          { environmentThemes: true },
          false,
        );
        await until(
          () => slow.list.some((e) => e.type === "environmentThemesUpdated"),
          "slow reader initial list",
        );
        const revision = (e) =>
          e.payload.themes.find((t) => t.id === "seed")?.name;
        for (let i = 1; i <= 32; i++) {
          const name = "Revision " + i;
          await writeFile(
            path.join(folder, "seed.json"),
            json({ ...valid, name }),
          );
          await until(
            () => last().find((t) => t.id === "seed")?.name === name,
            name,
          );
        }
        const pending = slow.chunks();
        assert.equal(pending, 8);
        const revisions = () =>
          slow.list
            .filter((e) => e.type === "environmentThemesUpdated")
            .map(revision);
        const beforeAck = revisions().length;
        const ack = setInterval(() => slow.ack(), 25);
        try {
          await until(
            () =>
              slow.list.some(
                (e) =>
                  e.type === "environmentThemesUpdated" &&
                  revision(e) === "Revision 32",
              ),
            "slow reader caught up",
          );
        } finally {
          clearInterval(ack);
          slow.stop();
        }
        // Discovery can occupy an early frame on either platform. Compare theme
        // prefetch relative to the catalogs that were actually on the wire.
        const delivered = revisions();
        assert.deepEqual(delivered.slice(0, -1), [
          "Snow",
          ...Array.from(
            { length: delivered.length - 2 },
            (_, i) => "Revision " + (i + 1),
          ),
        ]);
        check("slow reader latest catalog", delivered.at(-1));
        check("slow reader window and pending catalogs", [
          pending,
          delivered.length - beforeAck,
        ]);
        await writeFile(path.join(folder, "seed.json"), json(valid));
        await until(
          () => last().find((t) => t.id === "seed")?.name === "Snow",
          "restore seed",
        );

        const next = async (label, fn, test) => {
          const n = events().length;
          await fn();
          await until(() => events().length > n && test(last()), label);
          return last();
        };
        const added = {
          ...valid,
          colors: { "ignore-this": 3, text: "  tomato  " },
          variants: { light: { muted: " #fff " }, extra: 3 },
          extra: 2,
          css: "body{color:red}",
        };
        await next(
          "external save",
          () => writeFile(path.join(folder, "theme-a.json"), json(added)),
          (v) => v.some((t) => t.id === "theme-a"),
        );
        check("resolved file", last());
        const image = path.join(folder, "theme-a.png");
        await next(
          "background",
          () => writeFile(image, "png bytes"),
          (v) => v.some((t) => t.background),
        );
        const st = await lstat(image, { bigint: true });
        assert.equal(
          last().find((t) => t.id === "theme-a").background,
          [st.ino, st.size, st.mtimeNs].map((v) => v.toString(36)).join("-"),
        );
        const resource = {
          _tag: "environment-theme-background",
          themeId: "theme-a",
        };
        const signed = await firstFrame(client, "assets.createUrl", {
          resource,
        });
        assert.equal(signed._tag, "Success");
        const response = await fetch(client.base + signed.value.relativeUrl);
        check("background URL", [response.status, await response.text()]);
        const n = events().length;
        await utimes(path.join(folder, "seed.json"), new Date(), new Date());
        await writeFile(path.join(folder, "t3-code.json"), json(valid));
        await delay(350);
        assert.equal(events().length, n);
        await next(
          "other backend CLI publish",
          () =>
            run(
              "other backend CLI result",
              ["set", "--id", "from-cli", "custom.JSON"],
              0,
              other,
            ),
          (v) => v.some((t) => t.id === "from-cli"),
        );
        await until(
          () =>
            current.list.some(
              (e) =>
                e.type === "settingsUpdated" &&
                e.payload.settings.defaultTheme === "from-cli",
            ),
          "live settings selection",
        );
        check(
          "other backend visible",
          last().map((t) => t.id),
        );
        const previous = folder + "-old",
          linked = path.join(home, "linked"),
          second = linked + "-two";
        await next(
          "directory removed",
          () => rename(folder, previous),
          (v) => !v.length,
        );
        await mkdir(linked);
        await writeFile(path.join(linked, "link.json"), json(valid));
        await next(
          "symbolic directory",
          () => symlink(linked, folder),
          (v) => v.some((t) => t.id === "link"),
        );
        await next(
          "linked target replacement",
          async () => {
            await rename(linked, second);
            await mkdir(linked);
            await writeFile(path.join(linked, "replacement.json"), json(valid));
          },
          (v) => v.some((t) => t.id === "replacement"),
        );
        await next(
          "edits after replacement",
          () => writeFile(path.join(linked, "next.json"), json(valid)),
          (v) => v.some((t) => t.id === "next"),
        );
        check("reattached directory", last());
        const sparse = path.join(home, "sparse");
        await mkdir(sparse);
        for (let i = 0; i < 29; i++)
          await writeFile(
            path.join(sparse, "a" + String(i).padStart(2, "0") + ".json"),
            "{}",
          );
        await symlink(only, path.join(sparse, "a30.json"));
        await writeFile(path.join(sparse, "a31.json"), "{}");
        await writeFile(path.join(sparse, "a32.json"), json(valid));
        await writeFile(path.join(sparse, "a33.json"), json(valid));
        await next(
          "examined limit",
          async () => {
            await rm(folder);
            await symlink(sparse, folder);
          },
          (v) => v.length === 1 && v[0].id === "a32",
        );
        check("invalid files consume slots", last());
        const heavy = path.join(home, "heavy");
        await mkdir(heavy);
        for (let i = 0; i < 5; i++)
          await writeFile(
            path.join(heavy, "t" + i + ".json"),
            json(valid).padEnd(616384),
          );
        await next(
          "total bytes",
          async () => {
            await rm(folder);
            await symlink(heavy, folder);
          },
          (v) => v.length === 3 && v[2].id === "t2",
        );
        check("total budget", last());
        assert(!legacy.list.some((e) => e.type === "environmentThemesUpdated"));
        for (const [i, p] of [
          { environmentThemes: "yes" },
          { usageLimitSources: 3 },
        ].entries())
          check(
            "invalid subscription " + i,
            await firstFrame(client, "subscribeServerConfig", p),
          );
        const scopes = db
          .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
          .get().scopes;
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["filesystem:read"]',
        );
        check(
          "subscription permission",
          await firstFrame(client, "subscribeServerConfig", {
            environmentThemes: true,
          }),
        );
        db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
      } finally {
        ctl.close();
        old.close();
      }
    });
  } finally {
    for (const f of await readdir(home)) {
      await rm(path.join(home, f), { recursive: true, force: true });
    }
  }
}
try {
  await exercise(official, native, true);
  await exercise(native, official, false);
  console.log(
    saved.size +
      " matching theme CLI and live server observations plus cross-backend publication",
  );
} finally {
  await rm(home, { recursive: true, force: true });
}
