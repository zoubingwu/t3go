import type {
  Config,
  Item,
  Message,
  Project,
  Projection,
  Provider,
  Run,
  RuntimeRequest,
  Settings,
  Shell,
  Thread,
} from "./protocol";

function upsert<T extends { id: string }>(rows: T[], row: T) {
  const index = rows.findIndex((r) => r.id === row.id);
  if (index < 0) return [...rows, row];
  const next = rows.slice();
  next[index] = row;
  return next;
}
export type ShellFrame =
  | { kind: "snapshot"; snapshot: Shell; resolvedRepositoryIdentityRoots?: string[] }
  | { kind: "project.updated"; project: Project }
  | { kind: "thread.updated"; thread: Thread; location: string }
  | { kind: "thread.removed"; threadId: string; location: string }
  | { kind: "project.removed"; projectId: string };
export function shellUpdate(s: Shell, f: ShellFrame): Shell {
  switch (f.kind) {
    case "snapshot":
      return f.resolvedRepositoryIdentityRoots
        ? { ...s, projects: f.snapshot.projects.reduce(upsert, s.projects) }
        : f.snapshot;
    case "project.updated":
      return { ...s, projects: upsert(s.projects, f.project) };
    case "thread.updated":
      return f.location === "archived" ? s : { ...s, threads: upsert(s.threads, f.thread) };
    case "thread.removed":
      return f.location === "archived"
        ? s
        : { ...s, threads: s.threads.filter((t) => t.id !== f.threadId) };
    case "project.removed":
      return { ...s, projects: s.projects.filter((p) => p.id !== f.projectId) };
    default:
      return s;
  }
}
export type ConfigFrame =
  | { type: "snapshot"; config: Config }
  | { type: "providerStatuses"; payload: { providers: Provider[] } }
  | { type: "settingsUpdated"; payload: { settings: Settings } };
export function configUpdate(c: Config | null, f: ConfigFrame) {
  if (f.type === "snapshot") return f.config;
  if (c && f.type === "providerStatuses") return { ...c, providers: f.payload.providers };
  if (c && f.type === "settingsUpdated") return { ...c, settings: f.payload.settings };
  return c;
}
export type ThreadFrame =
  | { kind: "snapshot"; historyCursor?: string; projection: Projection }
  | { kind: "event"; event: { type: string; payload: unknown } };
export function threadUpdate(p: Projection | null, f: ThreadFrame): Projection | null {
  if (f.kind === "snapshot") {
    const visible = f.projection.visibleTurnItems.map((row) => row.item);
    const ids = new Set(visible.map((item) => item.id));
    return {
      ...f.projection,
      historyCursor: f.historyCursor,
      turnItems: [...visible, ...f.projection.turnItems.filter((item) => !ids.has(item.id))],
    };
  }
  if (!p || f.kind !== "event") return p;
  const v = f.event.payload;
  switch (f.event.type) {
    case "message.updated":
      return { ...p, messages: upsert(p.messages, v as Message) };
    case "turn-item.updated":
      return { ...p, turnItems: upsert(p.turnItems, v as Item) };
    case "runtime-request.updated":
      return { ...p, runtimeRequests: upsert(p.runtimeRequests, v as RuntimeRequest) };
    case "run.created":
    case "run.updated":
      return { ...p, runs: upsert(p.runs, v as Run) };
    case "thread.model-selection-updated":
    case "thread.provider-switched":
    case "thread.runtime-mode-updated":
    case "thread.metadata-updated":
      return { ...p, thread: { ...p.thread, ...(v as Thread) } };
    default:
      return p;
  }
}
