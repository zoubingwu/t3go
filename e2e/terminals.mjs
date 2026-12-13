// Compare two isolated servers through paired WebSockets and real PTYs.
import assert from "node:assert/strict";
import {
  chmod,
  mkdir,
  mkdtemp,
  readFile,
  realpath,
  rm,
  writeFile,
} from "node:fs/promises";
import { execFileSync } from "node:child_process";
import { thread } from "./thread-fixture.mjs";
import { set } from "./queue-fixture.mjs";
import os from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { binaryRelease, connect, withServer, firstFrame } from "./server-fixture.mjs";

async function until(fn, what) {
  for (let i = 0; i < 160; i++) {
    const value = await fn();
    if (value) return value;
    await delay(35);
  }
  throw Error("timeout " + what);
}
const key = { threadId: "paper", terminalId: "term-1" };
async function exercise(binary) {
  const terminalEnv = `t3code|${binaryRelease(binary).version}|paper|value`;
  const root = await realpath(
    await mkdtemp(path.join(os.tmpdir(), "t3go-terminal-")),
  );
  const base = path.join(root, "base"),
    cwd = path.join(root, "paper"),
    shell = path.join(root, "shell");
  const samples = [];
  const record = (name, v) =>
    samples.push([
      name,
      JSON.parse(JSON.stringify(v).replaceAll(root, "<temp>")),
    ]);
  try {
    await mkdir(path.join(base, "userdata"), { recursive: true });
    await mkdir(cwd);
    await writeFile(
      path.join(base, "userdata/settings.json"),
      JSON.stringify({
        providerInstances: {
          localFixture: {
            driver: "codex",
            enabled: false,
            config: { homePath: "~/shared", shadowHomePath: "~/shadow" },
            environment: [
              { name: "TERM_PROBE", value: "configured", sensitive: false },
            ],
          },
        },
      }),
    );
    // A noninteractive system shell reads ordinary commands from the controlling terminal.
    // Suppress echo and prompts so the two output byte streams can be compared directly.
    await writeFile(
      shell,
      "#!/bin/sh\nstty -echo\nprintf 'READY\\n'\nwhile IFS= read -r command; do eval \"$command\"; done\n",
    );
    await chmod(shell, 0o700);
    const launch = {
      ...key,
      cwd,
      env: { T3CODE_TERMINAL_SHELL: shell, TERM_PROBE: "value" },
    };
    const log = path.join(base, "userdata/logs/terminals/terminal_cGFwZXI.log");
    await withServer(binary, base, async (db, _, conn) => {
      const a = await connect(conn),
        b = await connect(conn);
      try {
        const call = async (tag, p, expected = "Success") => {
          const out = await a.call(tag, p);
          assert.equal(out._tag, expected, JSON.stringify(out));
          record(tag, out);
          return out.value;
        };
        const meta = a.stream("subscribeTerminalMetadata", {});
        const initial = await until(() => meta.list[0], "metadata");
        assert.match(initial.managerId, /^[\da-f-]{36}$/);
        record("metadata", initial.terminals);
        for (const [tag, p] of [
          ["terminal.open", {}],
          ["terminal.open", { ...launch, cwd: cwd + "/missing" }],
          ["terminal.open", { ...launch, cwd: shell }],
          ["terminal.open", { ...launch, providerInstanceId: "missing" }],
          ["terminal.write", { ...key, data: "" }],
          ["terminal.resize", { ...key, cols: 1, rows: 501 }],
          ["terminal.write", { ...key, data: "x" }],
          ["terminal.clear", key],
        ])
          await call(tag, p, "Failure");
        for (const bad of [
          { env: "x" },
          { env: { X: 1 } },
          {
            env: Object.fromEntries(
              Array.from({ length: 129 }, (_, i) => ["K" + i, "v"]),
            ),
          },
          { cols: "x" },
          { providerInstanceId: "1x" },
        ])
          await call("terminal.open", { ...launch, ...bad }, "Failure");
        await call("terminal.resize", { ...key, cols: 2, rows: 3 });
        const opened = await a.call("terminal.open", launch);
        assert.equal(opened._tag, "Success");
        const pid = opened.value.pid;
        assert.ok(Number.isInteger(pid) && pid > 0);
        assert.ok(Number.isFinite(Date.parse(opened.value.updatedAt)));
        assert.ok(opened.value.sequence >= 1);
        const {
          history,
          sessionGeneration,
          sequence,
          updatedAt,
          pid: ignored,
          ...shape
        } = opened.value;
        assert.match(sessionGeneration, /^[a-f0-9-]{36}:\d+$/);
        const resumed = await firstFrame(conn, "terminal.observe", {
          ...key, sessionGeneration, afterSequence: sequence,
        });
        assert.equal(resumed.snapshot.incremental, true);
        assert.equal(resumed.snapshot.sessionGeneration, sessionGeneration);
        record("open", shape);
        const first = a.stream("terminal.attach", {
          ...key,
          cols: 84,
          rows: 25,
        });
        const second = b.stream("terminal.attach", {
          ...key,
          cols: 72,
          rows: 29,
        });
        const observer = a.stream("terminal.observe", key);
        const snapshot = () =>
          firstFrame(conn, "terminal.observe", key).then((e) => e.snapshot);
        await until(async () => {
          const s = await snapshot();
          return s?.cols === 72 && s.rows === 25 && s.history.includes("READY");
        }, "shared grid");
        for (const list of [first.list, second.list, observer.list])
          assert.equal(
            (await until(() => list[0], "stream snapshot")).type,
            "snapshot",
          );
        await call("terminal.resize", { ...key, cols: 88, rows: 21 });
        const write = (data, extra = {}) =>
          call("terminal.write", { ...key, data, ...extra });
        await write(
          'test -t 0 && test -t 1 && printf \'TTY\\n\'; stty size; pwd; printf \'%s|%s|%s|%s\\n\' "$TERM_PROGRAM" "$TERM_PROGRAM_VERSION" "$T3CODE_THREAD_ID" "$TERM_PROBE"\n',
        );
        const s = await until(async () => {
          const s = await snapshot();
          return s?.history.includes(terminalEnv) && s;
        }, "PTY bytes");
        assert.ok(s.history.includes("TTY\r\n21 72\r\n"));
        record("tty output", s.history.replace(terminalEnv, "t3code|<version>|paper|value"));
        for (const list of [first.list, second.list, observer.list]) {
          const text = await until(() => {
            const value = list
              .filter((e) => e.type === "output")
              .map((e) => e.data)
              .join("");
            return value.includes("paper|value") && value;
          }, "fanout");
          assert.ok(text.includes("TTY\r\n21 72\r\n"));
          const seq = list.map((e) => e.sequence).filter(Number.isInteger);
          assert.ok(seq.every((n, i) => !i || n > seq[i - 1]));
        }
        await call(
          "terminal.write",
          { ...key, data: "x", expectedPid: pid + 1 },
          "Failure",
        );
        await write("printf 'spl", { plainWrite: "start", expectedPid: pid });
        const queued = a.call("terminal.write", {
          ...key,
          data: "printf 'queued\\n'\n",
        });
        await write("it\\n'\n", { plainWrite: "end", expectedPid: pid });
        assert.equal((await queued)._tag, "Success");
        await until(
          async () =>
            (await snapshot()).history.includes("split\r\nqueued\r\n"),
          "queued write and split input",
        );
        record("queued write", "after paste");
        const binary = Buffer.from("printf '\u4e8c\\n'\n").toString("latin1");
        await write(binary, { binary: true });
        await until(
          async () => (await snapshot()).history.includes("\u4e8c\r\n"),
          "binary input",
        );
        second.stop();
        const interrupted = await until(second.exit, "terminal interrupt");
        assert.equal(interrupted._tag, "Failure");
        assert.equal(interrupted.cause[0]._tag, "Interrupt");
        assert.ok(Number.isInteger(interrupted.cause[0].fiberId));
        record("interrupt", interrupted.cause[0]._tag);
        const slow = b.stream("terminal.observe", key, false);
        await until(() => slow.list.length, "slow viewer snapshot");
        for (let i = 1; i <= 10; i++) {
          const marker = "window-" + i + "!";
          await write("printf '" + marker + "\\n'\n");
          await until(
            async () => (await snapshot()).history.includes(marker),
            "produce " + marker,
          );
        }
        const delivered = () =>
          slow.list
            .filter((e) => e.type === "output")
            .map((e) => e.data)
            .join("");
        assert.ok(delivered().includes("window-7!"));
        assert.ok(!delivered().includes("window-10!"));
        for (let i = 0; i < 8; i++) slow.ack();
        await until(
          () => delivered().includes("window-10!"),
          "resume slow viewer",
        );
        slow.stop();
        record("output acknowledgements", "caught up");

        await until(
          async () => (await snapshot()).cols === 88,
          "grid after detach",
        );
        const originalScopes = db
          .prepare("SELECT scopes FROM auth_sessions")
          .get().scopes;
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["terminal:read"]',
        );
        const readOnlyLive = await firstFrame(conn, "terminal.observe", key);
        assert.equal(readOnlyLive.snapshot.pid, pid);
        record("read-only observe", readOnlyLive.snapshot.status);
        db.prepare("UPDATE auth_sessions SET scopes=?").run(originalScopes);
        await write("printf '\\033[32m'\n");
        await until(
          async () => (await snapshot()).history.endsWith("\x1b[32m"),
          "colour",
        );
        const clipped = await firstFrame(conn, "terminal.attach", {
          ...key,
          maxHistoryBytes: 3,
          supportsSnapshotSequenceState: true,
        });
        assert.equal(clipped.snapshot.history, "");
        record("clipped colour", clipped.snapshot.history);

        await call("terminal.clear", key);
        const zero = await snapshot();
        record("clear", zero.history);
        assert.equal(zero.history, "");
        await write("printf '\u754c😀abcdef\\n'\n");
        const tail = await until(async () => {
          const s = await snapshot();
          return s.history.includes("abcdef") && s.history;
        }, "unicode");
        record("Unicode", tail);
        const limited = await firstFrame(conn, "terminal.attach", {
          ...key,
          maxHistoryBytes: 8,
        });
        record("bounded", limited.snapshot.history);
        await write("printf '\\033[6nvisible\\n'\n");
        await until(
          async () => (await snapshot()).history.includes("visible"),
          "terminal query",
        );
        assert.ok(!(await snapshot()).history.includes("\x1b[6n"));
        await write("exit 7\n");
        const ended = await until(async () => {
          const s = await snapshot();
          return s.status === "exited" && s;
        }, "exit");
        record("exit", [
          ended.status,
          ended.exitCode,
          ended.exitSignal,
          ended.pid,
          ended.history,
        ]);
        await write("ignored");
        await until(
          () => meta.list.some((e) => e.terminal?.status === "exited"),
          "exited metadata",
        );
        const stopped = await firstFrame(conn, "terminal.attach", {
          ...launch,
          resume: true,
          restartIfNotRunning: true,
        });
        assert.equal(stopped.snapshot.status, "exited");
        await call("terminal.close", key);
        await until(
          () => meta.list.some((e) => e.type === "remove"),
          "removed metadata",
        );
        record("log", await readFile(log, "utf8"));
        record(
          "resume closed",
          await firstFrame(conn, "terminal.attach", {
            ...launch,
            resume: true,
          }),
        );
        const other = {
          ...launch,
          threadId: "settings",
          providerInstanceId: "localFixture",
        };
        const custom = await firstFrame(conn, "terminal.open", other);
        assert.equal(custom._tag, "Success", JSON.stringify(custom));
        await until(
          async () =>
            (
              await firstFrame(conn, "terminal.observe", other)
            ).snapshot.history.includes("READY"),
          "custom shell",
        );
        await call("terminal.write", {
          ...other,
          data: 'printf \'%s|%s\\n\' "$TERM_PROBE" "$CODEX_HOME"\n',
        });
        const configured = await until(async () => {
          const h = (await firstFrame(conn, "terminal.observe", other)).snapshot
            .history;
          return h.includes("/shadow") && h;
        }, "provider environment");
        assert.ok(configured.includes("configured|" + base + "/shadow"));
        record("provider environment", configured);
        await call("terminal.write", { ...other, data: "sleep 3\n" });
        await until(
          () =>
            meta.list.find(
              (e) =>
                e.terminal?.threadId === "settings" &&
                e.terminal?.hasRunningSubprocess &&
                e.terminal.label === "sleep",
            ),
          "subprocess label",
        );
        record("activity", "sleep");
        await call("terminal.close", {
          threadId: "settings",
          deleteHistory: true,
        });
        const burst = { ...launch, threadId: "burst", maxHistoryBytes: 64 };
        const paused = b.stream("terminal.attach", burst, false);
        await until(
          () => paused.list.some((e) => e.type === "snapshot"),
          "burst attach",
        );
        const tailOfBurst = async () =>
          (await firstFrame(conn, "terminal.attach", burst)).snapshot.history;
        await until(
          async () => (await tailOfBurst()).includes("READY"),
          "burst shell ready",
        );
        await call("terminal.write", {
          ...burst,
          data: "dd if=/dev/zero bs=1048576 count=10 2>/dev/null | tr '\\000' x; printf 'DONE\\n'\n",
        });
        await until(
          async () => (await tailOfBurst()).endsWith("DONE\r\n"),
          "burst drained",
        );
        for (let i = 0; i < 8; i++) paused.ack();
        const recovered = await until(
          () =>
            paused.list.find(
              (e) =>
                e.type === "snapshot" &&
                e.snapshot.history.endsWith("DONE\r\n"),
            ),
          "overflow resync",
        );
        assert.equal(Buffer.byteLength(recovered.snapshot.history), 64);
        record("overflow resync", recovered.snapshot.history);
        paused.stop();
        await call("terminal.close", {
          threadId: "burst",
          deleteHistory: true,
        });
        const original = db
          .prepare("SELECT scopes FROM auth_sessions")
          .get().scopes;
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["terminal:read"]',
        );
        for (const [method, p] of [
          ["terminal.open", launch],
          ["terminal.attach", launch],
          ["terminal.write", { ...key, data: "x" }],
          ["terminal.clear", key],
          ["terminal.resize", { ...key, cols: 1, rows: 1 }],
          ["terminal.close", key],
          ["terminal.observe", key],
        ]) {
          const result = await firstFrame(conn, method, p);
          assert.equal(result._tag, "Failure");
          record("read-only " + method, result);
        }
        db.prepare("UPDATE auth_sessions SET scopes=?").run(original);
        const project = await a.call("projects.mutate", {
          type: "project.create", commandId: "paper", projectId: "p", title: "Paper", workspaceRoot: cwd,
        });
        assert.equal(project._tag, "Success");
        const git = (...args) => execFileSync("git", ["-C", cwd, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", ...args], { stdio: "pipe" });
        git("init", "-b", "main");
        await mkdir(path.join(cwd, "src"));
        await writeFile(path.join(cwd, "src", "entry"), "content");
        git("add", "src");
        git("commit", "-m", "initial");
        for (const [id, tag, subdir] of [
          ["root", "terminal.open", ""],
          ["nested", "terminal.attach", "src"],
          ["absent", "terminal.open", "missing"],
          ["outside", "terminal.open", ""],
        ]) {
          const worktreePath = path.join(base, "worktrees", "paper", id);
          thread(db, id);
          set(db, "threads", "thread_id", id, { branch: id, worktreePath });
          const terminalCwd = id === "outside" ? path.join(cwd, "unknown") : path.join(worktreePath, subdir);
          const frame = await firstFrame(conn, tag, { ...launch, threadId: id, cwd: terminalCwd });
          if (id === "root" || id === "nested") {
            const snapshot = tag === "terminal.open" ? frame.value : frame.snapshot;
            assert.equal(snapshot.status, "running");
            assert.equal(snapshot.cwd, terminalCwd);
            assert.equal(snapshot.worktreePath, worktreePath);
            record("recreated " + id, snapshot.cwd);
            await firstFrame(conn, "terminal.close", { threadId: id, deleteHistory: true });
          } else {
            assert.equal(frame._tag, "Failure");
            record("unavailable " + id, frame);
          }
          const entry = readFile(path.join(worktreePath, "src", "entry"), "utf8");
          if (id === "outside") await assert.rejects(entry, { code: "ENOENT" });
          else assert.equal(await entry, "content");
        }
      } finally {
        a.close();
        b.close();
      }
    });
    const oldLog = path.join(path.dirname(log), "old.log");
    await writeFile(oldLog, "previous session\n");
    await withServer(binary, base, async (_, __, conn) => {
      const s = await firstFrame(conn, "terminal.attach", {
        ...launch,
        resume: true,
      });
      assert.equal(s.type, "snapshot");
      assert.equal(s.snapshot.status, "running");
      assert.ok(s.snapshot.history.includes("\u754c😀abcdef\r\nvisible\r\n"));
      record("restart history", s.snapshot.history.replace(/READY\r\n$/, ""));
      record(
        "delete",
        await firstFrame(conn, "terminal.close", {
          threadId: key.threadId,
          deleteHistory: true,
        }),
      );
      await assert.rejects(readFile(log), { code: "ENOENT" });
      const legacy = await firstFrame(conn, "terminal.open", {
        ...launch,
        threadId: "old",
      });
      assert.equal(legacy._tag, "Success");
      assert.ok(legacy.value.history.startsWith("previous session\n"));
      record("old log", legacy.value.history.split("\n")[0]);
      await assert.rejects(readFile(oldLog), { code: "ENOENT" });
      await firstFrame(conn, "terminal.close", {
        threadId: "old",
        deleteHistory: true,
      });
    });
    return samples;
  } finally {
    await rm(root, { recursive: true, force: true });
  }
}
const [reference, port] = await Promise.all(
  process.argv.slice(2).map(exercise),
);
assert.deepEqual(port, reference);
console.log(
  "Matched " +
    port.length +
    " terminal results, plus shared grid, output fanout, PID and lifecycle checks.",
);
