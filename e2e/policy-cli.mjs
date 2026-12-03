import { supportedHelp } from "./cli-help-fixture.mjs";
// Exercise the release CLI in an isolated home, including parser errors and output channels.
// In an isolated Linux container, mount /etc/t3code/policy.json read-only for the machine cases.
// T3GO_POLICY_LIVE_FIXTURE=1: {"schemaVersion":1,"organization":"Local Diagnostics","supportUrl":"https://example.invalid","limits":{"telemetry":false}}
// T3GO_POLICY_INVALID_FIXTURE=1: {"schemaVersion":1,"organization":"QA","limits":{"futureLimit":true}}
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import {
  mkdtemp,
  rm,
  mkdir,
  writeFile,
  readFile,
  readdir,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";

import { binaryRelease, connect, withServer } from "./server-fixture.mjs";

const [official, native] = process.argv.slice(2).map((p) => path.resolve(p));
const home = await mkdtemp(path.join(os.tmpdir(), "t3-policy-cli-"));
async function exercise(binary) {
  const { banner } = binaryRelease(binary);
  function run(args) {
    const cmd = spawnSync(binary, ["policy", ...args], {
      cwd: home,
      encoding: "utf8",
      timeout: 15000,
      env: {
        ...process.env,
        HOME: home,
        T3CODE_HOME: home,
        NO_COLOR: "1",
        DO_NOT_TRACK: "1",
        T3CODE_TELEMETRY_ENABLED: "false",
      },
    });
    if (cmd.error) throw cmd.error;
    assert.equal(cmd.signal, null);
    const normalize = (text) =>
      (/ ERROR \(#2\): (?:ManagedPolicyFileError|PlatformError): /.test(text)
        ? text
            .split("\n    at ")[0]
            .trimEnd()
            .replace(/\[[\d:.]+\]/gu, "[time]") + "\n"
        : supportedHelp(text)
      )
        .replaceAll("t3 policy", "t3go policy")
        .replaceAll(banner, "<release>");
    return {
      status: cmd.status,
      out: normalize(cmd.stdout),
      err: normalize(cmd.stderr),
    };
  }
  const startedAt = "2026-01-02T00:00:00.000Z",
    location = path.join(home, "userdata/server-runtime.json");
  if (process.env.T3GO_POLICY_INVALID_FIXTURE) {
    const env = {
      ...process.env,
      HOME: home,
      T3CODE_HOME: home,
      NO_COLOR: "1",
      DO_NOT_TRACK: "1",
      T3CODE_TELEMETRY_ENABLED: "false",
    };
    const res = spawnSync(
      binary,
      ["serve", "--base-dir", home, "--port", "6382", "--host", "127.0.0.1"],
      { encoding: "utf8", cwd: home, env, timeout: 10000 },
    );
    assert.equal(res.status, 77, String(res.error ?? res.stderr));
    const message = res.stdout
      .split("\n")
      .find((l) => l.includes("ManagedPolicyFileError:"))
      .split("ManagedPolicyFileError: ")[1];
    assert.match(
      message,
      /Expected no excess property at \["limits"\]\["futureLimit"\]/,
    );
    await assert.rejects(readFile(location), { code: "ENOENT" });
    return [
      ["startup refusal", message],
      ["show refusal", run(["show"])],
    ];
  }
  if (process.env.T3GO_POLICY_LIVE_FIXTURE) {
    const results = [];
    const installed = run(["show"]);
    assert.equal(installed.status, 0);
    assert.match(installed.out, /Managed by Local Diagnostics/);
    results.push(["installed", installed]);
    await withServer(binary, home, async (db, http, auth) => {
      const c = await connect(auth);
      try {
        const r = await c.call("server.getConfig", {});
        assert.equal(r._tag, "Success");
        const policy = r.value.managedPolicy;
        assert.deepEqual(policy, {
          organization: "Local Diagnostics",
          supportUrl: "https://example.invalid",
          limits: { telemetry: false },
          lockedSettings: [],
        });
        const loaded = JSON.parse(
          await readFile(location, "utf8"),
        ).managedPolicy;
        assert.match(installed.out, new RegExp(loaded.fingerprint));
        results.push(["server config", policy], ["runtime state", loaded]);
        const active = run(["show", "--base-dir", home]);
        assert.match(active.out, /loaded this policy/);
        active.out = active.out.replace(
          /pid \d+, started [^)]+/u,
          "pid PID, started TIME",
        );
        results.push(["active server", active]);
      } finally {
        c.close();
      }
    });
    return results;
  }
  const requests = [
    [],
    ["--help"],
    ["settings"],
    ["settings", "--help"],
    ["settings", "--version"],
    ["--log-level", "warn", "settings"],
    ["settings", "--log-level=none"],
    ["settings", "--log-level", "invalid"],
    ["settings", "--log-level"],
    ["settings", "--log-level=info", "--log-level=info"],
    ["settings", "--base-dir"],
    ["settings", "extra"],
    ["settings", "--", "--help"],
    ["settings", "one", "two"],
    ["settings", "extra", "--log-level=bad"],
    ["settings", "--bad", "extra"],
    ["settings", "--help", "--version"],
    ["settings", "--help=false"],
    ["settings", "--help", "-h"],
    ["settings", "--no-version=true"],
    ["settings", "--log-level", "--help"],
    ["setings"],
    ["typo"],
  ];
  const results = requests.map((args) => [args, run(args)]);
  const base = {
    schemaVersion: 1,
    organization: '  Acme & "\u5b9e\u9a8c" <Ops>  ',
    supportUrl: "  https://example.invalid  ",
  };
  const setting = (value, locked = true) => ({ locked, value });
  const policy = (settings, limits) => ({ ...base, settings, limits });
  const providers = (p) => ({ ...base, limits: { providers: p } });
  const root = path.join(home, "out"),
    draft = path.join(home, "draft");
  const defaults = Object.fromEntries(
    results[2][1].out
      .trimEnd()
      .split("\n")
      .flatMap((line) => {
        const at = line.indexOf(" = "),
          value = line.slice(at + 3);
        return value === "(no default)"
          ? []
          : [[line.slice(0, at), setting(JSON.parse(value), false)]];
      }),
  );
  const reordered = {
    limits: {
      updates: {
        allowNightly: false,
        feedUrl: "https://example.invalid/feed",
        mode: "off",
      },
      telemetry: false,
      clients: ["local-browser", "desktop"],
      maxRuntimeMode: "auto",
    },
    settings: {
      "storageCleanup.logsAfterDays": setting(20),
      threadTitleInstructions: setting("<&\u4e2d\u6587>"),
    },
    ...base,
  };
  const cases = [
    ["ordered", reordered],
    [
      "reserved host",
      policy({
        deviceHosts: setting([
          { kind: "ssh", label: "Machine", target: "localhost", id: "local" },
        ]),
      }),
    ],
    [
      "duplicate spellings",
      policy({
        speechProjectCustomWords: setting([
          { term: "É", aliases: ["e\u0301"] },
        ]),
      }),
    ],
    ["zero retention", policy({ usageHistoryRetentionDays: setting(0) })],
    [
      "invalid text endpoint",
      policy({
        "textGenerators.sample": setting({
          kind: "openaiCompatible",
          baseUrl: "http://person@example.invalid",
        }),
      }),
    ],
    [
      "invalid instance id",
      policy({ "providerInstances.no!": setting({ driver: "codex" }) }),
    ],
    [
      "trimmed instance id",
      policy({ "providerInstances. ok ": setting({ driver: "codex" }) }),
    ],
    [
      "credential in provider",
      policy({
        providerInstances: setting({
          example: {
            driver: "antigravity",
            config: { apiKey: "fixture-value" },
          },
        }),
      }),
    ],
    [
      "reference in provider",
      policy({
        providerInstances: setting({
          example: {
            driver: "antigravity",
            config: { apiKey: { provider: "managed", reference: "token" } },
          },
        }),
      }),
    ],
    ["duration", policy({ automaticGitFetchInterval: setting(30.125) })],
    ["all defaults", policy(defaults)],
    ["nop", base],
    ["schema version", { ...base, schemaVersion: 2 }],
    ["type", []],
    ["missing", {}],
    ["blank", { ...base, organization: " " }],
    ["malformed", "{oops"],
    ["BOM", "\uFEFF" + JSON.stringify(base)],
    ["unknown", { ...base, newRule: true }],
    [
      "badURL",
      {
        ...base,
        limits: { updates: { mode: "off", feedUrl: "http://example.invalid" } },
      },
    ],
    ["unknown limit", { ...base, limits: { telemetry: false, typo: false } }],
    ["empty clients", { ...base, limits: { clients: [] } }],
    ["bad runtime", { ...base, limits: { maxRuntimeMode: "admin" } }],
    ["empty path", policy({ "a..b": setting(1) })],
    ["unknown setting", policy({ unknown: setting(2) })],
    ["unknown nested", policy({ "storageCleanup.logsAfterDayz": setting(5) })],
    ["type mismatch", policy({ defaultRuntimeMode: setting(false) })],
    ["mirrors", policy({ projectScriptOverrides: setting({}) })],
    ["startup only", policy({ "observability.x": setting(null) })],
    ["derived", policy({ compactIdleThreads: setting(true) })],
    [
      "nullable parent",
      policy({ "defaultModelSelection.model": setting("x") }),
    ],
    [
      "bypassed lock",
      policy({ "storageCleanup.worktreeOnMerge": setting(true) }),
    ],
    [
      "individual pin",
      policy({ "providerInstances.codex.enabled": setting(true) }),
    ],
    [
      "ceiling",
      policy(
        { defaultRuntimeMode: setting("full-access") },
        { maxRuntimeMode: "auto" },
      ),
    ],
    [
      "credential",
      policy({ "cloudSpeechCredentials.openai": setting("fixture-token") }),
    ],
    [
      "unremovable",
      policy({
        "providerInstances.sample": setting(
          { driver: "codex", enabled: true },
          false,
        ),
      }),
    ],
    ["null", policy({ favorites: setting(null) })],
    ["unknown driver", providers({ allowedDrivers: ["future"] })],
    [
      "bad driver key",
      providers({ instances: { "bad name": { locked: true } } }),
    ],
    [
      "instance pin",
      providers({
        instances: {
          claudeAgent: {
            locked: true,
            launchArgs: " --example ",
            environment: [{ name: "FIXTURE", value: "" }],
          },
        },
      }),
    ],
    [
      "unsupported pin",
      providers({
        instances: { acpRegistry: { locked: true, binaryPath: "example" } },
      }),
    ],
    [
      "env duplicate",
      providers({
        instances: {
          codex: {
            locked: true,
            environment: [
              { name: "X", value: "1" },
              { name: "X", value: "2" },
            ],
          },
        },
      }),
    ],
    [
      "bad env",
      providers({
        instances: {
          codex: {
            locked: true,
            environment: [{ name: "bad-name", value: "" }],
          },
        },
      }),
    ],
    [
      "extra record property",
      policy({ favorites: { ...setting(null), unknown: 1 } }),
    ],
    [
      "out of order",
      '{"organization":"old","organization":"New","schemaVersion":1,"limits":{"telemetry":false}}',
    ],
  ];
  const outputFiles = [
    "windows/t3code.admx",
    "windows/en-US/t3code.adml",
    "macos/t3code.mobileconfig",
  ];
  const ids =
    /[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}/gu;
  async function templates(label, args) {
    const res = run(["templates", "out", ...args]);
    let files = {};
    if (res.status === 0) {
      for (const f of outputFiles) {
        let text = await readFile(path.join(root, f), "utf8");
        if (f.endsWith(".mobileconfig")) {
          const found = [...new Set(text.match(ids))];
          assert.equal(found.length, 2);
          for (const [i, id] of found.entries())
            text = text.replaceAll(id, "UUID-" + i);
        }
        files[f] = text;
      }
    } else {
      assert.deepEqual(
        await readdir(root).catch((e) =>
          e.code === "ENOENT" ? [] : Promise.reject(e),
        ),
        [],
      );
    }
    results.push([label, { ...res, files }]);
    await rm(root, { recursive: true, force: true });
  }
  await templates("default templates", []);
  for (const [name, doc] of cases) {
    await writeFile(draft, typeof doc === "string" ? doc : JSON.stringify(doc));
    results.push([name, run(["check", "draft"])]);
    if (["ordered", "null", "unknown limit", "instance pin"].includes(name))
      await templates(name + " templates", ["--policy", "~/draft"]);
  }
  await rm(draft);
  results.push(["missing file", run(["check", "draft"])]);
  await templates("missing template policy", ["--policy", "draft"]);
  await writeFile(draft, "{}");
  results.push([
    "quiet invalid draft",
    run(["check", draft, "--log-level", "none"]),
  ]);
  await rm(draft);
  await mkdir(root, { recursive: true });
  await writeFile(path.join(root, "macos"), "blocked");
  const conflict = run(["templates", "out"]);
  assert.equal(conflict.status, 1);
  assert.equal(await readFile(path.join(root, "macos"), "utf8"), "blocked");
  for (const f of outputFiles.slice(0, 2))
    assert((await readFile(path.join(root, f)).then((v) => v.length)) > 0);
  results.push(["partial write", conflict]);
  await rm(path.join(root, "macos"));
  await writeFile(path.join(root, outputFiles[0]), "stale template");
  await templates("overwrite and retry", []);
  results.push(["no server", run(["show", "--base-dir", home])]);
  for (const [name, extra] of Object.entries({
    legacy: {},
    unmanaged: { managedPolicy: null },
    other: {
      managedPolicy: {
        source: "/installed/policy",
        fingerprint: "abc123",
        organization: "Example",
      },
    },
  })) {
    await writeFile(
      location,
      JSON.stringify({
        version: 1,
        pid: process.pid,
        port: 12345,
        origin: "http://localhost:12345",
        startedAt,
        ...extra,
      }),
    );
    results.push(["show " + name, run(["show"])]);
  }
  await rm(location);
  return results;
}
try {
  await mkdir(path.join(home, "userdata"));
  await writeFile(
    path.join(home, "userdata", "settings.json"),
    '{"threadTitleInstructions":"custom"}',
  );
  const expected = await exercise(official),
    actual = await exercise(native);
  for (let i = 0; i < expected.length; i++)
    assert.deepEqual(actual[i], expected[i], String(expected[i][0]));
  if (
    process.env.T3GO_POLICY_LIVE_FIXTURE ||
    process.env.T3GO_POLICY_INVALID_FIXTURE
  ) {
    console.log(actual.length + " live machine policy comparisons matched");
  } else {
    const defaults = actual.find(
      ([args]) => Array.isArray(args) && args.join(" ") === "settings",
    )[1];
    assert.equal(defaults.status, 0);
    const lines = defaults.out.trimEnd().split("\n");
    assert.equal(
      lines.length,
      new Set(lines.map((l) => l.split(" = ")[0])).size,
    );
    assert(lines.includes('threadTitleInstructions = ""'));
    console.log(
      actual.length +
        " policy CLI comparisons matched, including " +
        lines.length +
        " default settings",
    );
  }
} finally {
  await rm(home, { recursive: true, force: true });
}
