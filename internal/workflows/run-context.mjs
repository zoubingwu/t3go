// The pinned SDK runs the author's Effects. Go commits the activity results and step projections.
import * as Duration from "effect/Duration";
import * as Context from "effect/Context";
import * as Effect from "effect/Effect";
import * as Option from "effect/Option";
import * as Exit from "effect/Exit";
import {
  WorkflowInputError,
  WorkflowNotRegisteredError,
  WorkflowRunNotFoundError,
} from "t3-workflow-services";
import { WorkflowForge, WorkflowForgeError } from "t3-workflow-forge";
import { serialize } from "node:v8";
import { forStep, Runs, Signals, KeyValues } from "t3-step-services";
import { checkOutput } from "t3-workflow-output";
import * as Result from "effect/Result";
import * as Schema from "effect/Schema";
import { Workflow, WorkflowEngine } from "effect/workflow";
import { claim, END_RETRY, END_STEP, engineWorkflow, RunContext, stepAs } from "t3-workflow-error";

export function cleanup(definition, input, runId, end) {
  if (!definition.onEnd) return Effect.void;
  return stepAs(
    claim(END_STEP, true),
    END_STEP,
    { returns: Schema.Void, retry: END_RETRY },
    definition.onEnd(input, { id: runId, outcome: end.status, reason: end.reason }),
  );
}

const transactionId = Context.Reference("t3go/workflow-store/transaction", {
  defaultValue: () => 0,
});

export function stepContext(invoke, runId, stepName) {
  const query = (method, name, value) =>
    Effect.flatMap(transactionId, (transaction) =>
      Effect.promise(() => invoke({ method: "store." + method, transaction, name, value })),
    );
  const action = (method, name, value) =>
    Effect.flatMap(
      Effect.promise(() => invoke({ method: "runs." + method, name, value })),
      (result) => {
        if (!result?.failure) return Effect.succeed(result);
        if (method !== "start") return Effect.fail(new WorkflowRunNotFoundError({ runId: name }));
        const missing = new WorkflowNotRegisteredError({ workflow: name, version: value.version });
        if (result.failure === missing.message) return Effect.fail(missing);
        return Effect.fail(new WorkflowInputError({ problem: result.failure }));
      },
    );
  const keyValues = {
    get: (key) => Effect.map(query("get", key), (value) => value ?? undefined),
    set: (key, value) => query("set", key, value),
    delete: (key) => query("delete", key),
    list: (prefix) => query("list", prefix),
    transaction: (effect) =>
      Effect.acquireUseRelease(
        query("begin"),
        (id) => Effect.provideService(effect, transactionId, id),
        (id, exit) =>
          Effect.provideService(
            query(Exit.isSuccess(exit) ? "commit" : "rollback"),
            transactionId,
            id,
          ),
      ),
  };
  const current = {
    start: (workflow, input, options) =>
      action("start", workflow, { ...options, serialized: serialize(input).toString("base64") }),
    cancel: (target, reason) => action("cancel", target, { reason }),
    withdraw: (target, wait, { reason }) => action("withdraw", target, { wait, reason }),
    list: (filter) => action("list", "", filter),
    signal: (address, value, options) =>
      Effect.gen(function* () {
        const result = yield* Effect.promise(() =>
          invoke({
            method: "signal.send",
            value: {
              ...address,
              value,
              signalId: options.id,
              ttlMs:
                options.ttl === undefined
                  ? undefined
                  : Duration.toMillis(Duration.fromInputUnsafe(options.ttl)),
            },
          }),
        );
        if (result.failure) return yield* new WorkflowInputError({ problem: result.failure });
        return result.delivery;
      }),
    signalAll: (address, value) =>
      Effect.gen(function* () {
        const waits = yield* Effect.promise(() =>
          invoke({ method: "signal.waits", value: address }),
        );
        const encoded = JSON.stringify(value);
        let count = 0;
        for (const wait of waits) {
          if (Result.isFailure(yield* checkOutput(JSON.parse(wait.schema), encoded))) continue;
          const claimed = yield* Effect.promise(() =>
            invoke({
              method: "signal.wake",
              name: wait.name,
              value: { runId: wait.runId, token: wait.token, value },
            }),
          );
          if (claimed) count++;
        }
        return count;
      }),
  };
  const request = (method, value) =>
    Effect.flatMap(
      Effect.promise(() => invoke({ method, name: stepName, value })),
      (result) =>
        result?.failure
          ? Effect.fail(new WorkflowForgeError({ reason: result.failure }))
          : Effect.succeed(result),
    );
  const forge = {
    issues: {
      list: (query) => request("issues.list", query),
      read: (address) => request("issues.read", { address }),
      comment: (address, body) => Effect.asVoid(request("issues.comment", { address, body })),
      setState: (address, state) => Effect.asVoid(request("issues.setState", { address, state })),
      create: (input) => request("issues.create", input),
    },
    pullRequests: {
      list: (query) => request("pulls.list", query),
      read: (address) => request("pulls.read", { address }),
      comment: (address, body) => Effect.asVoid(request("pulls.comment", { address, body })),
      act: (address, action, options) =>
        Effect.asVoid(request("pulls.act", { address, action, ...options })),
    },
  };
  return forStep(undefined, keyValues, { current }, forge, runId, stepName).pipe(
    Context.pick(KeyValues, Runs, Signals, WorkflowForge),
  );
}

export function executionContext(definition, runId, invoke) {
  const call = (method, name, value, attempt) =>
    Effect.promise(() => invoke({ method, name, value, attempt }));
  const journaledSteps = new Set();
  const store = {
    run: () => call("run"),
    stepStarted: (_, name, kind) => {
      if (kind === "step") journaledSteps.add(name);
      return call("start", name, kind);
    },
    // A successful step and its display value are committed together with its journal entry.
    stepEnded: (_, name, status, detail) =>
      status !== "completed"
        ? call("fail", name, detail)
        : !journaledSteps.has(name)
          ? call("wait.end", name, detail)
          : Effect.void,
    stepResult: (_, name, value) =>
      !journaledSteps.has(name) ? call("wait.result", name, value) : Effect.void,
    stepDetail: (_, name, detail) => call("wait.detail", name, detail),
    waitOpened: (wait) => call("wait.open", wait.name, wait),
    waitReopened: (_, name, token) => call("wait.reopen", name, token),
    waitClosed: (_, name) => call("wait.close", name),
    runResumed: () => call("wait.resume"),
    runStatus: (_, status, detail) => call("wait.status", status, detail),
    mailNext: (addresses, passed) =>
      Effect.map(
        call("wait.next", "", { addresses, passed: [...passed] }),
        (row) => row ?? undefined,
      ),
    mailDeliver: (signalId, _, name, woke) => call("wait.deliver", name, { signalId, woke }),
    mailDelete: (id) => call("wait.deleteMail", id),
    runPaused: (_, reason, held) => call("pause", "", { reason, held }),
    runSubject: (_, subject) => call("subject", "", subject),
    referenceNoted: () => Effect.void,
    runTitle: (_, title) => call("title", "", title),
    runTags: (_, tags) => call("tags", "", tags),
  };
  const run = {
    runId,
    workflow: definition.name,
    store,
    names: new Set(),
    forStep: (name) => stepContext(invoke, runId, name),
    inFlight: { track: (_, effect) => Effect.uninterruptible(effect) },
    placeAsked: (name, pool, size) => call("pool.ask", name, { pool, size }),
    placeLeft: (name) => call("pool.leave", name),
    // Go grants freed places in the transaction that pauses or ends their owner.
    placesFreed: Effect.void,
  };
  const engine = {
    scheduleClock: (_, { clock }) =>
      call("clock", clock.name, Math.ceil(Date.now() + Duration.toMillis(clock.duration))),
    deferredResult: (deferred) =>
      Effect.map(call("await", deferred.name), (value) => Option.some(Exit.succeed(value))),
    // Delivery commits the durable deferred and its receipt together.
    deferredDone: () => Effect.void,
    activityExecute(activity, attempt) {
      const codec = Schema.toCodecJson(activity.successSchema);
      const execute = Effect.gen(function* () {
        const saved = yield* call("load", activity.name, undefined, attempt);
        if (saved !== null) return yield* Schema.decodeEffect(codec)(saved.value);
        const value = yield* activity.execute;
        const encoded = yield* Schema.encodeEffect(codec)(value);
        yield* call("save", activity.name, encoded, attempt);
        return value;
      });
      const activityWork = activity.name.startsWith("step/")
        ? Effect.uninterruptible(execute)
        : execute;
      return Effect.map(Effect.exit(activityWork), (exit) => new Workflow.Complete({ exit }));
    },
  };
  return (effect) =>
    Effect.scoped(
      Effect.flatMap(Effect.scope, (scope) =>
        effect.pipe(
          Effect.provideService(RunContext, run),
          Effect.provideService(WorkflowEngine.WorkflowEngine, engine),
          Effect.provideService(
            WorkflowEngine.WorkflowInstance,
            WorkflowEngine.WorkflowInstance.initial(engineWorkflow(definition), runId, { scope }),
          ),
        ),
      ),
    );
}
