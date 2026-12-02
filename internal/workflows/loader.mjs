// Workflow modules run in a child process. The Go server owns their files and durable state.
import { writeFileSync } from "node:fs";
import { basename } from "node:path";
import { pathToFileURL } from "node:url";
import { text } from "t3-workflow-error";
import * as sdk from "t3-workflow-api";

const [filename, name, resultFile, generation] = process.argv.slice(2);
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
writeFileSync(resultFile, JSON.stringify(result));
process.exit(0);
