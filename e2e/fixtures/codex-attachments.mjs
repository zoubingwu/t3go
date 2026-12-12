import readline from "node:readline";
import { execFileSync } from "node:child_process";
import { dirname, join } from "node:path";
import { appendFileSync, existsSync, readFileSync, unlinkSync, writeFileSync } from "node:fs";
import { setTimeout as delay } from "node:timers/promises";
import { randomUUID } from "node:crypto";
const version = process.env.T3GO_FIXTURE_VERSION_FILE
  ? readFileSync(process.env.T3GO_FIXTURE_VERSION_FILE, "utf8").trim()
  : process.env.T3GO_FIXTURE_VERSION ?? "0.156.1";
if (process.argv.includes("--version")) {
  console.log("codex-cli " + version);
  process.exit(0);
}
if (process.argv.includes("--help")) {
  console.log("Usage: codex app-server");
  process.exit(0);
}
const log = process.env.T3GO_FIXTURE_LOG,
  emit = (x) => console.log(JSON.stringify(x));
if (process.env.T3GO_FIXTURE_TITLE && process.argv.includes("exec")) {
  const prompt = readFileSync(0, "utf8");
  appendFileSync(log, JSON.stringify(["title", prompt]) + "\n");
  writeFileSync(process.argv[process.argv.indexOf("--output-last-message") + 1], JSON.stringify({
    title: process.env.T3GO_FIXTURE_TITLE, needsRefinement: false,
  }));
  process.exit(0);
}
const quotaConfig = () => {
  const file = process.env.T3GO_FIXTURE_CODEX_QUOTA;
  return file && existsSync(file) ? JSON.parse(readFileSync(file, "utf8")) : null;
};
const interrupted = new Set();
const activeTurns = new Map();
let rejectedSteer = false;
let clientInfo;
let listedModels = false;
for await (const line of readline.createInterface({ input: process.stdin })) {
  const { method, id, params } = JSON.parse(line);
  if (!method) {
    if (id === "fixture-question" && process.env.T3GO_FIXTURE_GATE) writeFileSync(process.env.T3GO_FIXTURE_GATE+"-question-answer", line);
    if (id === "fixture-hook" && process.env.T3GO_FIXTURE_GATE) writeFileSync(process.env.T3GO_FIXTURE_GATE+"-hook-answer", line);
    continue;
  }
  if (method === "initialize") {
    clientInfo = params.clientInfo;
    if (quotaConfig()) {
      writeFileSync(
        join(dirname(process.env.T3GO_FIXTURE_CODEX_QUOTA), "models_cache.json"),
        JSON.stringify({ fetched_at: new Date().toISOString() }),
      );
    }
  }
  if (method === "thread/start" && process.env.T3GO_INSTANCE) {
    appendFileSync(log, JSON.stringify(["fixture/launch", {
      args: process.argv.slice(2),
      home: process.env.CODEX_HOME,
      marker: process.env.T3GO_INSTANCE,
      originator: process.env.CODEX_INTERNAL_ORIGINATOR_OVERRIDE,
      client: clientInfo,
    }]) + "\n");
  }
  appendFileSync(
    log,
    JSON.stringify([method, process.env.T3GO_FIXTURE_PARAMS ? params : method === "turn/start" ? params.input : null]) + "\n",
  );
  if (id === undefined) continue;
  if (method === "thread/inject_items" && process.env.T3GO_FIXTURE_UNCERTAIN_INJECT && !existsSync(log+".once")) {
    writeFileSync(log+".once", "1");
    emit({ id, error: { code: -32000, message: "handoff state unknown" } });
    continue;
  }
  if (method === "thread/inject_items" && process.env.T3GO_FIXTURE_NO_INJECT) {
    emit({ id, error: { code: -32601, message: "unsupported method" } });
    continue;
  }
  let result = {};
  const status = { type: "idle" },
    turn = { id: randomUUID(), items: [], status: "inProgress", error: null };
  if (method === "initialize")
    result = {
      userAgent: "codex/" + version,
      codexHome: process.env.T3GO_FIXTURE_CODEX_QUOTA ? dirname(process.env.T3GO_FIXTURE_CODEX_QUOTA) : process.cwd(),
      platformFamily: "unix",
      platformOs: process.platform,
    };
  else if (method === "skills/list")
    result = { data: params.cwds.map(cwd => ({
      cwd, errors: [], skills: JSON.parse(process.env.T3GO_FIXTURE_SKILLS ?? "[]"),
    })) };
  else if (method === "config/read")
    result = {
      config: quotaConfig()?.route ?? (process.env.T3GO_FIXTURE_MCP_CONFIG ? { mcp_servers: JSON.parse(process.env.T3GO_FIXTURE_MCP_CONFIG) } : {}),
      origins: {},
      layers: null,
    };
  else if (method === "thread/start" || method === "thread/resume" || (process.env.T3GO_FIXTURE_FORKS && method === "thread/fork") || (process.env.T3GO_FIXTURE_HISTORY && ["thread/read", "thread/revert"].includes(method))) {
    if (process.env.T3GO_FIXTURE_REJECT_THREAD && params.config?.["shell_environment_policy.set.T3CODE_THREAD_ID"] === process.env.T3GO_FIXTURE_REJECT_THREAD) {
      emit({id,error:{code:-32603,message:"failed provider attach"}});
      continue;
    }
    const openGate = process.env.T3GO_FIXTURE_THREAD_GATE;
    while (openGate && !existsSync(openGate)) await delay(15);
    const threadId = method === "thread/fork" ? randomUUID() : params.threadId ?? randomUUID();
    if (method === "thread/fork") {
      const directory = process.env.T3GO_FIXTURE_FORKS;
      const history = JSON.parse(readFileSync(join(directory, params.threadId)));
      const boundary = history.findIndex((entry) => entry.id === params.lastTurnId);
      if (boundary < 0) throw Error("Missing fork turn");
      writeFileSync(join(directory, threadId), JSON.stringify(history.slice(0, boundary + 1)));
    }
    result = {
      thread: {
        id: threadId,
        sessionId: threadId,
        projectId: null,
        forkedFromId: method === "thread/fork" ? params.threadId : null,
        preview: "",
        ephemeral: false,
        modelProvider: "openai",
        createdAt: 1782622440,
        updatedAt: 1782622440,
        status,
        ...(process.env.T3GO_FIXTURE_HISTORY ? { historyMode: process.env.T3GO_FIXTURE_LEGACY ? "legacy" : "paginated" } : {}),
        path: process.cwd() + "/fixture.jsonl",
        cwd: params.cwd ?? process.cwd(),
        cliVersion: "0.156.1",
        source: "vscode",
        threadSource: null,
        agentNickname: null,
        agentRole: null,
        gitInfo: null,
        name: null,
        turns: [],
      },
      model: "fixture",
      modelProvider: "openai",
      cwd: params.cwd ?? process.cwd(),
      serviceTier: null,
      instructionSources: [],
      approvalPolicy: "on-request",
      approvalsReviewer: "user",
      sandbox: {
        type: "workspaceWrite",
        writableRoots: [],
        networkAccess: false,
      },
      reasoningEffort: "medium",
    };
    if (method === "thread/revert") {
      const file = process.env.T3GO_FIXTURE_HISTORY;
      const turns = JSON.parse(readFileSync(file));
      const index = turns.findIndex(t => t.id === params.beforeTurnId);
      if (index < 0) throw Error("unknown rewind boundary");
      writeFileSync(file, JSON.stringify(turns.slice(0, index)));
    }
  } else if (method === "thread/turns/list" && process.env.T3GO_FIXTURE_HISTORY) {
    const turns = JSON.parse(readFileSync(process.env.T3GO_FIXTURE_HISTORY)).reverse();
    const start = Number(params.cursor || 0);
    const end = start + Math.min(params.limit, 1);
    result = {data: turns.slice(start, end), nextCursor: end < turns.length ? String(end) : null, backwardsCursor: null};
  } else if (method === "thread/sample" && process.env.T3GO_FIXTURE_SUGGESTION) {
    const gate = process.env.T3GO_FIXTURE_SAMPLE_TIMEOUT;
    if (gate && !existsSync(gate)) {
      writeFileSync(gate, "");
      continue;
    }
    result = { text: process.env.T3GO_FIXTURE_SUGGESTION };
  } else if (method === "turn/start") {
    if (process.env.T3GO_FIXTURE_HISTORY) {
      const file = process.env.T3GO_FIXTURE_HISTORY;
      const turns = existsSync(file) ? JSON.parse(readFileSync(file)) : [];
      writeFileSync(file, JSON.stringify([...turns, {...turn, status: "completed"}]));
    }
    activeTurns.set(turn.id, params.threadId);
    result = { turn };
  } else if (method === "turn/steer") {
    if (!activeTurns.has(params.expectedTurnId) || activeTurns.get(params.expectedTurnId) !== params.threadId) {
      emit({ id, error: { code: -32000, message: "Unexpected steering target" } });
      continue;
    }
    if (process.env.T3GO_FIXTURE_STEER_RETRY && params.input.some((p) => p.text === "refused-steer" || (!rejectedSteer && p.text === "retry-steer"))) {
      rejectedSteer = true;
      emit({ id, error: { code: -32000, message: "fixture temporary steering failure" } });
      continue;
    }
    result = { turnId: params.expectedTurnId };
  } else if (method === "turn/interrupt") {
    if (params.threadId !== activeTurns.get(params.turnId) || process.env.T3GO_FIXTURE_STOP_ERROR) {
      emit({
        id,
        error: {
          code: -32000,
          message: process.env.T3GO_FIXTURE_STOP_ERROR || "Unexpected interrupt target",
        },
      });
      continue;
    }
    const gate = process.env.T3GO_FIXTURE_INTERRUPT_GATE;
    while (gate && !existsSync(gate)) await delay(15);
    interrupted.add(params.turnId);
  } else if (method === "account/read") {
    const gate = process.env.T3GO_FIXTURE_HEALTH_GATE;
    while (gate && existsSync(gate)) await delay(15);
    result = quotaConfig()
      ? { account: { type: "chatgpt", email: "quota@example.com", planType: "pro" }, requiresOpenaiAuth: true }
      : { account: { type: "apiKey" }, requiresOpenaiAuth: false };
  } else if (method === "account/rateLimitResetCredit/consume" && process.env.T3GO_FIXTURE_REDEEM) {
    const path = process.env.T3GO_FIXTURE_REDEEM;
    const outcome = readFileSync(path, "utf8");
    while (existsSync(path + ".gate")) await delay(15);
    if (outcome === "error") {
      emit({ id, error: { code: -32001, message: "fixture unavailable" } });
      continue;
    }
    result = { outcome };
  } else if (method === "account/rateLimits/read" && quotaConfig()) {
    const { error, limits } = quotaConfig();
    if (error) {
      emit({ id, error: { code: -32002, message: "fixture unavailable" } });
      continue;
    }
    result = limits;
  } else if (method === "model/list") {
    const fresh = listedModels && quotaConfig()?.models;
    listedModels = true;
    result = { data: fresh || JSON.parse(process.env.T3GO_FIXTURE_MODELS ?? "[]"), nextCursor: null };
  }
  if(method==="turn/start" && process.env.T3GO_FIXTURE_START_ACK_GATE){
    const gate=process.env.T3GO_FIXTURE_START_ACK_GATE;
    writeFileSync(gate+".accepted",JSON.stringify({threadId:params.threadId,turnId:turn.id}));
    while(!existsSync(gate))await delay(10);
    emit({method:"turn/started",params:{threadId:params.threadId,turn}});
    emit({id,result});
    continue;
  }
  if(method==="turn/interrupt"&&process.env.T3GO_FIXTURE_START_ACK_GATE){
    emit({id,result});emit({method:"turn/completed",params:{threadId:params.threadId,turn:{id:params.turnId,status:"interrupted"}}});continue;
  }
  emit({ id, result });
  if (method === "turn/start" && process.env.T3GO_FIXTURE_MANAGED_TOKEN) {
    const config = process.argv.find(arg => arg.startsWith("model_providers.openai_token_sharing="));
    const auth = /auth=\{command=("(?:[^"\\]|\\.)*"),args=(\[.*?\]),timeout_ms=/.exec(config ?? "");
    if (!auth) throw Error("missing managed Codex token command");
    const token = execFileSync(JSON.parse(auth[1]), JSON.parse(auth[2]), { encoding: "utf8" });
    const inherited = [...process.argv, ...Object.values(process.env)];
    if (token !== "fixture-access" || inherited.some((value) => value.includes(token))) {
      throw Error("managed token unavailable or inherited");
    }
    writeFileSync(join(process.env.HOME, "used-credential"), "verified");
  }
  if (method === "turn/start") {
    if (process.env.T3GO_FIXTURE_REPORT_PID_TEXT && params.input?.some(item => item.text?.endsWith(process.env.T3GO_FIXTURE_REPORT_PID_TEXT))) {
      writeFileSync(process.env.T3GO_FIXTURE_GATE + "-stuck-pid", String(process.pid));
    }
    const threadId = params.threadId;
    setTimeout(async () => {
      emit({ method: "turn/started", params: { threadId, turn } });
      const second = params.input?.some((item) => item.text === "second prompt" || item.text === "peer prompt" || (process.env.T3GO_FIXTURE_NEXT_TEXT && item.text?.endsWith(process.env.T3GO_FIXTURE_NEXT_TEXT)));
      const gate = (second && process.env.T3GO_FIXTURE_NEXT_GATE) || process.env.T3GO_FIXTURE_GATE;
      const hookQuestion = gate + "-ask-hook";
      while (gate && !existsSync(gate)) {
        const notifications = gate + "-notifications";
        if (existsSync(notifications)) {
          const batch = JSON.parse(readFileSync(notifications, "utf8"));
          unlinkSync(notifications);
          for (const { id, method, params } of batch) emit({ id, method, params: { threadId, turnId: turn.id, ...params } });
        }
        if (existsSync(hookQuestion)) {
          const message = JSON.parse(readFileSync(hookQuestion, "utf8"));
          unlinkSync(hookQuestion);
          emit({ id: "fixture-hook", method: "mcpServer/elicitation/request", params: {
            threadId, turnId: turn.id, serverName: "t3-code", mode: "form", message,
            requestedSchema: { type: "object", properties: {} },
          } });
        }
        await delay(15);
      }
      let replyText;
      if (process.env.T3GO_FIXTURE_FORKS) {
        const file = join(process.env.T3GO_FIXTURE_FORKS, threadId);
        const history = existsSync(file) ? JSON.parse(readFileSync(file)) : [];
        const marker = params.input.map((item) => item.text ?? "").join("").match(/marker-\w+/)?.[0];
        if (!marker) throw Error("Missing conversation marker");
        history.push({ id: turn.id, marker });
        writeFileSync(file, JSON.stringify(history));
        replyText = history.map((entry) => entry.marker).join(" / ");
      } else if (process.env.T3GO_FIXTURE_REPORT && params.input?.some(item => item.text?.endsWith(process.env.T3GO_FIXTURE_REPORT))) {
        replyText = "Review complete.";
      }
      if (replyText) {
        const item = { type: "agentMessage", id: randomUUID(), text: replyText, phase: "final_answer" };
        emit({ method: "item/started", params: { threadId, turnId: turn.id, startedAtMs: Date.now(), item: { ...item, text: "" } } });
        emit({ method: "item/agentMessage/delta", params: { threadId, turnId: turn.id, itemId: item.id, delta: item.text } });
        emit({ method: "item/completed", params: { threadId, turnId: turn.id, completedAtMs: Date.now(), item } });
      }
      activeTurns.delete(turn.id);
      emit({
        method: "turn/completed",
        params: {
          threadId,
          turn: { ...turn, status: interrupted.has(turn.id) ? "interrupted" : "completed" },
        },
      });
    }, 60);
  }
}
