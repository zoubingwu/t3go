// Start a released server with an isolated data directory and a paired browser session.
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import net from "node:net";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { setTimeout as delay } from "node:timers/promises";

export function binaryRelease(binary) {
  const banner = execFileSync(binary, ["--version"], { encoding: "utf8" }).trim();
  const match = /^(?:t3|t3go) v(\d+\.\d+\.\d+)$/.exec(banner);
  assert.ok(match, "unexpected version banner: " + banner);
  return { banner, version: match[1] };
}

export async function until(fn, label) {
  for (let i = 0; i < 400; i++) {
    const value = fn();
    if (value) return value;
    await delay(50);
  }
  throw Error("timed out waiting for " + label);
}
export async function withServer(binary, dir, visit, env = {}, requestedPort = 0) {
  const listener = net.createServer().listen(requestedPort, "127.0.0.1");
  await once(listener, "listening");
  const port = listener.address().port;
  await new Promise((done) => listener.close(done));
  const base = "http://127.0.0.1:" + port;
  const child = spawn(
    binary,
    ["serve", "--base-dir", dir, "--port", String(port), "--host", "127.0.0.1"],
    {
      cwd: dir,
      env: {
        ...process.env,
        ...env,
        HOME: dir,
        T3CODE_HOME: dir,
        T3CODE_TELEMETRY_ENABLED: "false",
        DO_NOT_TRACK: "1",
      },
      stdio: ["ignore", "pipe", "pipe"],
    },
  );
  const exited = once(child, "exit");
  let output = "";
  for (const stream of [child.stdout, child.stderr])
    stream.on("data", (b) => {
      output = (output + b).slice(-65536);
    });
  try {
    const credential = await until(() => {
      assert.equal(child.exitCode, null, "premature server exit");
      return output.match(/\/pair#token=([\w-]+)/)?.[1];
    }, "server");
    const login = await fetch(base + "/api/auth/browser-session", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ credential }),
    });
    assert.equal(login.status, 200);
    const cookie = login.headers.getSetCookie()[0].split(";")[0];
    const db = new DatabaseSync(path.join(dir, "userdata/statev2.sqlite"));
    db.exec("PRAGMA busy_timeout=5000");
    try {
      return await visit(
        db,
        (route, authenticated = true) =>
          fetch(base + route, {
            headers: {
              ...(authenticated ? { cookie } : {}),
              "x-t3-orchestration-protocol": "2",
            },
          }),
        { base, cookie, pid: child.pid },
      );
    } finally {
      db.close();
    }
  } finally {
    if (child.exitCode === null && child.signalCode === null) {
      child.kill();
      const timer = setTimeout(() => child.kill("SIGKILL"), 10000);
      try {
        await exited;
      } finally {
        clearTimeout(timer);
      }
    }
  }
}

export async function firstFrame({ base, cookie }, method, payload) {
  const ticket = await fetch(base + "/api/auth/websocket-ticket/rpc", {
    method: "POST",
    headers: { cookie },
  });
  const socket = new WebSocket(
    base.replace("http:", "ws:") +
      "/ws?orchestrationProtocol=2&wsTicket=" +
      (await ticket.json()).ticket,
  );
  const waitFor = (event) =>
    once(socket, event, { signal: AbortSignal.timeout(10000) });
  try {
    await waitFor("open");
    const reply = waitFor("message");
    socket.send(
      JSON.stringify({
        _tag: "Request",
        id: 1,
        tag: method,
        payload,
        headers: [],
      }),
    );
    const [msg] = await reply;
    const frame = JSON.parse(msg.data);
    assert.equal(frame.requestId, 1);
    return frame._tag === "Chunk" ? frame.values[0] : frame.exit;
  } finally {
    socket.close();
  }
}

export async function connect({ base, cookie }, capabilities = []) {
  const t = await fetch(base + "/api/auth/websocket-ticket/rpc", {
    method: "POST",
    headers: { cookie },
  });
  const ws = new WebSocket(
    base.replace("http:", "ws:") +
      "/ws?orchestrationProtocol=2&clientCapabilities=" + encodeURIComponent(capabilities.join(",")) + "&wsTicket=" +
      (await t.json()).ticket,
  );
  await once(ws, "open", { signal: AbortSignal.timeout(5000) });
  const calls = new Map(),
    events = new Map(),
    chunks = new Map(),
    manual = new Set();
  let next = 0;
  ws.addEventListener("message", ({ data }) => {
    const f = JSON.parse(data);
    if (f._tag === "Chunk") {
      events.get(f.requestId)?.push(...f.values);
      chunks.set(f.requestId, (chunks.get(f.requestId) ?? 0) + 1);
      if (!manual.has(f.requestId))
        ws.send(JSON.stringify({ _tag: "Ack", requestId: f.requestId }));
    }
    if (f._tag === "Exit") {
      calls.get(f.requestId)?.(f.exit);
      calls.delete(f.requestId);
    }
  });
  const request = (id, tag, payload) =>
    ws.send(JSON.stringify({ _tag: "Request", id, tag, payload, headers: [] }));
  return {
    async call(tag, p, timeoutMs = 8000) {
      const id = ++next;
      return await new Promise((resolve, reject) => {
        const timer = setTimeout(() => reject(Error("timeout " + tag)), timeoutMs);
        calls.set(id, (v) => {
          clearTimeout(timer);
          resolve(v);
        });
        request(id, tag, p);
      });
    },
    stream(tag, p, autoAck = true) {
      const id = ++next,
        list = [];
      let exit;
      calls.set(id, (value) => {
        exit = value;
      });
      if (!autoAck) manual.add(id);
      events.set(id, list);
      request(id, tag, p);
      return {
        list,
        exit: () => exit,
        chunks: () => chunks.get(id) ?? 0,
        ack: () => ws.send(JSON.stringify({ _tag: "Ack", requestId: id })),
        stop: () =>
          ws.send(
            JSON.stringify({
              _tag: "Interrupt",
              requestId: id,
              interruptors: [],
            }),
          ),
      };
    },
    close() {
      ws.close();
    },
  };
}

// A removed table can fail at preparation or execution on a pooled SQLite reader.
// Only the two statement-stage messages vary with that connection's prepare cache.
export function normalizeMissingTableStage(exit) {
  const cause = exit.cause[0].error.cause;
  assert.equal(cause.name, "effect/sql/SqlError");
  assert.equal(cause.cause.name, "effect/sql/SqlError/UnknownError");
  assert.match(cause.cause.cause.message, /^no such table: /);
  assert.match(cause.message, /^Failed to (prepare|execute) statement$/);
  assert.equal(cause.cause.message, cause.message);
  cause.message = cause.cause.message = "missing table";
  return exit;
}
