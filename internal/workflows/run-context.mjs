// The pinned SDK runs the author's Effects. Go commits the activity results and step projections.
import * as Context from "effect/Context";
import * as Effect from "effect/Effect";
import * as Exit from "effect/Exit";
import { KeyValues } from "t3-step-services";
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

export function stepContext(invoke) {
  const query = (method, name, value) =>
    Effect.flatMap(transactionId, (transaction) =>
      Effect.promise(() => invoke({ method: "store." + method, transaction, name, value })),
    );
  return Context.make(KeyValues, {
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
  });
}

export function executionContext(definition, runId, invoke) {
  const call = (method, name, value, attempt) =>
    Effect.promise(() => invoke({ method, name, value, attempt }));
  const store = {
    run: () => call("run"),
    stepStarted: (_, name, kind) => call("start", name, kind),
    // A successful step and its display value are committed together with its journal entry.
    stepEnded: (_, name, status, detail) =>
      status === "completed" ? Effect.void : call("fail", name, detail),
    stepResult: () => Effect.void,
    runPaused: (_, reason, held) => call("pause", "", { reason, held }),
    runTitle: (_, title) => call("title", "", title),
    runTags: (_, tags) => call("tags", "", tags),
  };
  const run = {
    runId,
    workflow: definition.name,
    store,
    names: new Set(),
    forStep: () => stepContext(invoke),
    inFlight: { track: (_, effect) => Effect.uninterruptible(effect) },
    placesFreed: Effect.void,
  };
  const engine = {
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
