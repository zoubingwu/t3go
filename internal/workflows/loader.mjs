// Workflow modules run in a child process. The Go server owns their files and durable state.
import { deserialize } from "node:v8";
import { writeFileSync } from "node:fs";
import { basename } from "node:path";
import { pathToFileURL } from "node:url";
import { createInterface } from "node:readline";
import { answerProblem } from "t3-workflow-agent";
import { checkOutput, rejectionText } from "t3-workflow-output";
import * as Result from "effect/Result";
import {
  holding,
  PLACE_PREFIX,
  answerStamped,
  ANY_JSON,
  engineWorkflow,
  encodeFailure,
  text,
  untypedResult,
} from "t3-workflow-error";
import { executionContext, cleanup, stepContext } from "./run-context.mjs";
import * as sdk from "t3-workflow-api";

const [filename, name, resultFile, generation] = process.argv.slice(2);
const rpc = resultFile === "--serve";
const send = process.stdout.write.bind(process.stdout);
if (rpc) process.stdout.write = process.stderr.write.bind(process.stderr);
const registered = new Set();
const { Duration, Effect, Option, Schedule, Schema, ...api } = sdk;
Object.assign(globalThis, {
  Duration,
  Effect,
  Option,
  Schedule,
  Schema,
  T3: {
    ...api,
    workflow(...args) {
      const definition = api.workflow(...args);
      registered.add(definition);
      return definition;
    },
  },
});
function isDefinition(value) {
  return (
    value !== null &&
    typeof value === "object" &&
    typeof value.name === "string" &&
    typeof value.version === "number" &&
    typeof value.body === "function" &&
    Array.isArray(value.triggers) &&
    Array.isArray(value.resumeAfter) &&
    value.asks !== null &&
    typeof value.asks === "object"
  );
}
function triggerText(trigger) {
  if (trigger.kind === "webhook") return "webhook " + trigger.name;
  if (trigger.kind !== "schedule")
    return (
      "new " + (trigger.kind === "issues" ? "issues" : "pull requests") + " in " + trigger.project
    );
  const schedule = trigger.schedule;
  if (schedule.type === "interval")
    return "every " + Duration.format(Duration.millis(schedule.everyMs));
  const days = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
  return (
    "daily at " +
    schedule.timeOfDay +
    (schedule.weekdays ? " on " + schedule.weekdays.map((day) => days[day] ?? day).join(", ") : "")
  );
}

async function read() {
  const loaded = await import(pathToFileURL(filename).href + "?" + generation);
  let value = loaded.default;
  if (
    "module.exports" in loaded &&
    value !== null &&
    typeof value === "object" &&
    !Array.isArray(value) &&
    !Object.keys(value).length
  )
    value = undefined;
  if (value !== undefined) {
    if (Array.isArray(value)) {
      for (const item of value) registered.add(item);
    } else if (isDefinition(value)) registered.add(value);
    else
      throw new Error(
        "The default export is not a workflow or a list of them. Call T3.workflow(…), or export what it returned.",
      );
  }
  const definitions = [];
  for (const item of registered) {
    if (!isDefinition(item))
      throw new Error(
        "Something it exports is not a workflow. Export only what `T3.workflow` returned.",
      );
    definitions.push({
      tag: item.name + "@" + item.version,
      hasCleanup: item.onEnd !== undefined,
      triggers: item.triggers
        .filter((t) => t.kind !== "webhook")
        .map(({ kind, id, schedule, project, query, labels }) => ({ kind, id, schedule, project, query, labels })),
      summary: {
        name: item.name,
        version: item.version,
        triggers: item.triggers.map(triggerText),
        asks: Object.entries(item.asks).map(([kind, label]) => ({ kind, label })),
      },
      resumeAfter: item.resumeAfter.map((delay) => {
        const duration = Duration.fromInput(delay);
        return Option.isSome(duration) ? Duration.toMillis(duration.value) : null;
      }),
    });
  }
  return { definitions };
}
// A top-level await may be pending without any active Node handles.
setInterval(() => {}, 60_000);
let result;
try {
  result = await read();
} catch (error) {
  const frames = (error?.stack ?? "").split(basename(filename));
  const match = frames.map((x) => /^(?:\?\d+)?:(\d+)/.exec(x)).find(Boolean);
  result = {
    problem: { message: text(error), file: name, ...(match ? { line: Number(match[1]) } : {}) },
  };
}
if (!rpc) {
  writeFileSync(resultFile, JSON.stringify(result));
  process.exit(0);
}

const respond = (value) => send(JSON.stringify(value) + "\n");
respond({ id: 0, result });
const definitions = new Map(Array.from(registered, (d) => [d.name + "@" + d.version, d]));
const calls = new Map();
const runEffect = (effect, signal) => Effect.runPromise(effect, { signal });

async function perform(
  { op, tag, input, key, runId, reason, wait, sender, serialized },
  signal,
  invoke,
) {
  if (op === "signal") {
    const problem = answerProblem(wait.request, input);
    if (problem !== undefined) return { problem };
    const value =
      answerStamped({ request: wait.request != null, schemaJson: wait.schema }, input, sender) ??
      input;
    const checked = await runEffect(
      checkOutput(JSON.parse(wait.schema), JSON.stringify(value)),
      signal,
    );
    return Result.isFailure(checked)
      ? {
          problem: `The value does not fit what ${wait.name} waits for. ${rejectionText(checked.failure)}`,
        }
      : { woke: { expired: false, value } };
  }
  const d = definitions.get(tag);
  if (!d) throw new Error("No workflow named " + tag + " is registered.");
  if (op === "hook") {
    const trigger = d.triggers.find((t) => t.kind === "webhook" && t.name === key);
    try {
      const authored = trigger.key?.(input);
      return { key: authored == null ? null : String(authored) };
    } catch (error) {
      return {
        problem: `The key of hook ${key} could not be read from the request: ${text(error)}`,
      };
    }
  }
  const codec = Schema.toCodecJson(d.payload);
  if (op === "prepare") {
    const encoded = await runEffect(
      Schema.encodeUnknownEffect(codec)(
        serialized ? deserialize(Buffer.from(serialized, "base64")) : input,
      ),
      signal,
    );
    const id = await runEffect(
      engineWorkflow(d).executionId({ input: encoded, idempotencyKey: key }),
      signal,
    );
    return { id, input: encoded };
  }
  const payload = await runEffect(Schema.decodeEffect(codec)(input), signal);
  if (op === "cleanup") {
    await runEffect(
      Effect.suspend(() =>
        d.onEnd(payload, { id: runId, outcome: "cancelled", reason: reason ?? undefined }),
      ).pipe(Effect.provideContext(stepContext(invoke, runId, "onEnd"))),
      signal,
    );
    return null;
  }
  const body = Effect.suspend(() => d.body(payload, { id: runId }));
  return runEffect(
    (d.concurrency === undefined
      ? body
      : holding(PLACE_PREFIX + d.name, d.name, d.concurrency, body, true)
    ).pipe(
      Effect.flatMap((value) =>
        d.returns === ANY_JSON
          ? untypedResult(value)
          : Schema.encodeUnknownEffect(Schema.toCodecJson(d.returns))(value).pipe(
              Effect.mapError(
                (e) =>
                  new Error(
                    "The run's result does not fit its returns: " +
                      encodeFailure("the run's result", e, value),
                  ),
              ),
            ),
      ),
      Effect.map((value) => ({ status: "completed", value: value ?? null })),
      Effect.catchIf(
        (error) => error?._tag === "WorkflowStop",
        (stop) =>
          Effect.succeed({
            status: stop.skipped ? "skipped" : "stopped",
            reason: stop.reason,
            value: null,
          }),
      ),
      Effect.tap((end) => cleanup(d, payload, runId, end)),
      executionContext(d, runId, invoke),
    ),
    signal,
  );
}

let nextCallback = 0;
const callbacks = new Map();
function operation(id, signal, data) {
  return new Promise((resolve, reject) => {
    if (signal.aborted) return reject(signal.reason);
    const callback = ++nextCallback;
    const abort = () => {
      callbacks.delete(callback);
      reject(signal.reason);
    };
    callbacks.set(callback, (reply) => {
      signal.removeEventListener("abort", abort);
      if (reply.error !== undefined) reject(new Error(reply.error));
      else resolve(reply.result);
    });
    signal.addEventListener("abort", abort, { once: true });
    respond({ id, callback, operation: data });
  });
}
const lines = createInterface({ input: process.stdin });
lines.on("line", async (line) => {
  const message = JSON.parse(line);
  if (message.callback !== undefined) {
    callbacks.get(message.callback)?.(message);
    callbacks.delete(message.callback);
    return;
  }
  const { id, request, cancel } = message;
  if (message.interrupt) {
    calls.get(id)?.execution.abort();
    return;
  }
  if (cancel) {
    const running = calls.get(id);
    running?.execution.abort();
    running?.transport.abort();
    return;
  }
  const controller = new AbortController();
  const transport = new AbortController();
  calls.set(id, { execution: controller, transport });
  try {
    respond({
      id,
      result: await perform(request, controller.signal, (data) =>
        operation(id, transport.signal, data),
      ),
    });
  } catch (error) {
    respond({ id, error: text(error) });
  } finally {
    transport.abort();
    calls.delete(id);
  }
});
lines.on("close", () => process.exit(0));
