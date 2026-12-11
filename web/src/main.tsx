import { useEffect, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import { ArrowUp, PanelLeftOpen, MessageSquareDashed, Plus, Shield, Square, X } from "lucide-react";
import {
  Connection,
  uid,
  type Config,
  type Model,
  type Item,
  type Projection,
  type Shell,
} from "./protocol";
import {
  configUpdate,
  shellUpdate,
  threadUpdate,
  type ConfigFrame,
  type ShellFrame,
  type ThreadFrame,
} from "./state";
import { ProjectIcon, Models, modelOptions, modes } from "./controls";
import { SettingsPanel, type Preferences } from "./Settings";
import { Timeline } from "./Timeline";
import { useSession } from "./useSession";
import { Pair, AddProject } from "./PairingAndProjects";
import { Sidebar } from "./Sidebar";
import { Button } from "./upstream/components/ui/button";
import { Empty, EmptyHeader, EmptyTitle, EmptyDescription } from "./upstream/components/ui/empty";
import { DraftHeroProjectHeading } from "./upstream/components/chat/DraftHeroProjectHeading";
import {
  ComposerSurface,
  composerMainSurfaceClassName,
} from "./upstream/components/chat/ComposerSurface";
import {
  WorkspaceBreadcrumb,
  WorkspaceBreadcrumbItem,
  WorkspaceBreadcrumbText,
  WorkspaceBreadcrumbSeparator,
} from "./upstream/components/WorkspaceBreadcrumb";
import "@fontsource-variable/inter";
import "./upstream/index.css";
import "./styles.css";

const emptyShell: Shell = { projects: [], threads: [] };
function read<T>(key: string, fallback: T): T {
  try {
    return JSON.parse(localStorage.getItem("t3go." + key) ?? "null") ?? fallback;
  } catch {
    return fallback;
  }
}
function store(key: string, value: unknown) {
  try {
    localStorage.setItem("t3go." + key, JSON.stringify(value));
  } catch {
    /* Storage is optional. */
  }
}
function App() {
  const session = useSession();
  if (session.phase === "pair") return <Pair pair={session.pair} error={session.error} />;
  return (
    <Workspace
      client={session.client}
      permissions={session.permissions}
      connectionError={session.error}
    />
  );
}
function Workspace({
  client,
  permissions,
  connectionError,
}: {
  client: Connection | null;
  permissions: string[];
  connectionError: string;
}) {
  const [shell, setShell] = useState(emptyShell),
    [config, setConfig] = useState<Config | null>(null),
    [p, setP] = useState<Projection | null>(null);
  const [selected, select] = useState(() => read("thread", "")),
    [project, setProject] = useState(() => read("project", ""));
  const [drafts, setDrafts] = useState<Record<string, string>>({}),
    [model, setModel] = useState<Model | null>(null),
    [mode, setMode] = useState("");
  const [panel, setPanel] = useState(""),
    [sidebar, showSidebar] = useState(false),
    [hidden, hideDesktop] = useState(false);
  const [error, report] = useState(""),
    [busy, setBusy] = useState(false),
    [ready, setReady] = useState(false);
  const [prefs, setPrefs] = useState(() =>
    read<Preferences>("preferences", { appearance: "System", sendKey: "Enter" }),
  );
  const submission = useRef<{
    key: string;
    commandId: string;
    messageId: string;
    threadId: string;
  } | null>(null);
  const navigation = useRef(0),
    input = useRef<HTMLTextAreaElement>(null);
  const current = p?.thread.id === selected ? p : null;
  const selectedThread = shell.threads.find((t) => t.id === selected);
  const projectId =
    selectedThread?.projectId ||
    current?.thread.projectId ||
    (shell.projects.some((v) => v.id === project) ? project : shell.projects[0]?.id) ||
    "";
  const folder = shell.projects.find((p) => p.id === projectId);
  const draftKey = selected || "new:" + projectId,
    draft = drafts[draftKey] ?? "";
  const canWrite = !!client && permissions.includes("orchestration:operate");
  const selection =
    current?.thread.modelSelection ||
    model ||
    config?.settings.defaultModelSelection ||
    modelOptions(config?.providers ?? [])[0];
  const runtime =
    current?.thread.runtimeMode ||
    mode ||
    config?.settings.defaultRuntimeMode ||
    "approval-required";
  const run = current?.runs.find((r) => ["preparing", "starting", "running"].includes(r.status));
  const canAct = canWrite && !!config && (!selected || (!!current && ready));
  useEffect(() => {
    const system = matchMedia("(prefers-color-scheme: dark)");
    const apply = () =>
      document.documentElement.classList.toggle(
        "dark",
        prefs.appearance === "Dark" || (prefs.appearance === "System" && system.matches),
      );
    apply();
    system.addEventListener("change", apply);
    store("preferences", prefs);
    return () => system.removeEventListener("change", apply);
  }, [prefs]);
  useEffect(() => {
    store("thread", selected);
    store("project", project);
  }, [selected, project]);
  useEffect(() => {
    if (!client) return;
    const fail = (e: Error) => report(e.message);
    const a = client.subscribe<ShellFrame>(
      "orchestration.subscribeShell",
      {},
      (v) => setShell((s) => v.reduce(shellUpdate, s)),
      fail,
    );
    const b = client.subscribe<ConfigFrame>(
      "subscribeServerConfig",
      { workspaceSnapshotsOnDemand: true },
      (v) => setConfig((c) => v.reduce(configUpdate, c)),
      fail,
    );
    return () => {
      a();
      b();
    };
  }, [client]);
  useEffect(() => {
    setReady(false);
    if (!client || !selected) return;
    return client.subscribe<ThreadFrame>(
      "orchestration.subscribeThread",
      { threadId: selected, acceptBoundedSnapshot: true, acceptPrunedOffWindowMessages: true },
      (v) => {
        setP((old) => v.reduce(threadUpdate, old?.thread.id === selected ? old : null));
        setReady(true);
      },
      (e) => report(e.message),
    );
  }, [client, selected]);
  function open(id: string, proj?: string) {
    if (id && id === selected) {
      showSidebar(false);
      return;
    }
    navigation.current++;
    report("");
    setReady(false);
    setP(null);
    select(id);
    if (proj) setProject(proj);
    setModel(null);
    setMode("");
    showSidebar(false);
  }
  async function action(fn: () => Promise<void>) {
    if (busy) return;
    setBusy(true);
    report("");
    try {
      await fn();
    } catch (e) {
      report((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  async function earlier(cursor: string) {
    const res = await fetch(
      "/api/orchestration/threads/" +
        encodeURIComponent(selected) +
        "/history?" +
        new URLSearchParams({ cursor }),
      { headers: { "x-t3-orchestration-protocol": "2" } },
    );
    if (!res.ok) throw Error("Could not load earlier messages.");
    const page: { items: { item: Item }[]; nextCursor: string | null } = await res.json();
    setP((old) => {
      if (!old || old.thread.id !== selected || old.historyCursor !== cursor) return old;
      const seen = new Set(old.turnItems.map((i) => i.id));
      return {
        ...old,
        historyCursor: page.nextCursor,
        turnItems: [
          ...page.items.map((r) => r.item).filter((i) => !seen.has(i.id)),
          ...old.turnItems,
        ],
      };
    });
  }
  async function send() {
    if (!client || !canAct || !draft.trim() || (!selected && !selection)) return;
    await action(async () => {
      const view = navigation.current;
      const text = draft.trim();
      // Keep the command identity if a reply is lost after the server accepted the send.
      const key = JSON.stringify([
        draftKey,
        text,
        selection?.instanceId,
        selection?.model,
        runtime,
      ]);
      if (submission.current?.key !== key)
        submission.current = {
          key,
          commandId: uid(),
          messageId: uid(),
          threadId: selected || uid(),
        };
      const { commandId, messageId, threadId } = submission.current;
      if (selected)
        await client.command(selected, "message.dispatch", {
          commandId,
          messageId,
          text,
          attachments: [],
          createdBy: "user",
          creationSource: "web",
          dispatchMode: { type: run ? "queue_after_active" : "start_immediately" },
        });
      else {
        const pid =
          projectId ||
          (await client.call<{ projectId: string }>("projects.ensureScratch", {})).projectId;
        await client.call("orchestration.launchThread", {
          commandId,
          threadId,
          projectId: pid,
          title: Array.from(text).slice(0, 70).join(""),
          runtimeMode: runtime,
          interactionMode: "default",
          modelSelection: {
            instanceId: selection!.instanceId,
            model: selection!.model,
            options: selection && "options" in selection ? selection.options : undefined,
          },
          workspaceStrategy: { type: "root" },
          initialMessage: { messageId, text, attachments: [] },
        });
        if (navigation.current === view) open(threadId, pid);
      }
      submission.current = null;
      setDrafts((old) => (old[draftKey] === draft ? { ...old, [draftKey]: "" } : old));
    });
  }
  const permissionPicker = (
    <label className="mode">
      <Shield className="size-3.5" />
      <select
        aria-label="Thread permissions"
        value={runtime}
        disabled={!canAct || busy || !!run}
        onChange={(e) => {
          const value = e.target.value;
          if (!selected) setMode(value);
          else
            void action(async () => {
              await client!.command(selected, "thread.runtime-mode.set", {
                runtimeMode: value,
              });
            });
        }}
      >
        {Object.entries(modes).map(([k, v]) => (
          <option key={k} value={k}>
            {v}
          </option>
        ))}
      </select>
    </label>
  );
  const welcome = !selected && !projectId;
  const scratch = projectId.startsWith("scratch-project:") || folder?.title === "No project";
  function startScratch() {
    if (!client) return;
    void action(async () => {
      const { projectId } = await client.call<{ projectId: string }>("projects.ensureScratch", {});
      open("", projectId);
    });
  }
  return (
    <div
      className={"workspace" + (sidebar ? " mobile-open" : "") + (hidden ? " desktop-hidden" : "")}
    >
      {sidebar && (
        <button className="scrim" aria-label="Close menu" onClick={() => showSidebar(false)} />
      )}
      <Sidebar
        shell={shell}
        environment={config?.environment.label || ""}
        selected={selected}
        open={open}
        canWrite={canWrite}
        setPanel={setPanel}
        close={() => {
          if (matchMedia("(max-width: 767px)").matches) showSidebar(false);
          else hideDesktop(true);
        }}
        newThread={() => {
          if (welcome) startScratch();
          else open("", projectId);
          input.current?.focus();
        }}
      />
      <main className="conversation surface-grain relative flex min-h-0 min-w-0 flex-1 flex-col bg-background">
        <Button
          size="icon-sm"
          variant="ghost-muted"
          className="open-menu"
          aria-label="Open menu"
          onClick={() => {
            hideDesktop(false);
            showSidebar(matchMedia("(max-width: 767px)").matches);
          }}
        >
          <PanelLeftOpen />
        </Button>
        {!welcome && (
          <header className="thread-header flex h-(--workspace-topbar-height) shrink-0 items-center px-5">
            <WorkspaceBreadcrumb ariaLabel="Thread breadcrumb">
              <WorkspaceBreadcrumbItem className="gap-1.5">
                {scratch ? (
                  <MessageSquareDashed className="size-3.5" />
                ) : (
                  <ProjectIcon name={folder?.title || "No project"} className="size-3.5" />
                )}
                <WorkspaceBreadcrumbText>{folder?.title || "No project"}</WorkspaceBreadcrumbText>
              </WorkspaceBreadcrumbItem>
              <WorkspaceBreadcrumbSeparator />
              <WorkspaceBreadcrumbItem current className="shrink">
                <WorkspaceBreadcrumbText>
                  {selectedThread?.title ||
                    current?.thread.title ||
                    (selected ? "Thread" : "New thread")}
                </WorkspaceBreadcrumbText>
              </WorkspaceBreadcrumbItem>
            </WorkspaceBreadcrumb>
          </header>
        )}
        {error && (
          <div className="notice" role="alert">
            {error}
            <button className="icon" aria-label="Dismiss error" onClick={() => report("")}>
              <X />
            </button>
          </div>
        )}
        {!client && (
          <div className="notice" role="status">
            {connectionError || "Connecting to server…"}
          </div>
        )}
        {welcome ? (
          <Empty size="hero">
            <div className="w-full max-w-lg px-8 py-12">
              <EmptyHeader className="max-w-none">
                <EmptyTitle>What should we work on?</EmptyTitle>
                <EmptyDescription>Add a project, or start without one.</EmptyDescription>
                <div className="mt-6 flex justify-center gap-2">
                  <Button size="sm" disabled={!canWrite} onClick={() => setPanel("project")}>
                    <Plus className="size-4" />
                    Add project
                  </Button>
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={!canWrite || busy}
                    onClick={startScratch}
                  >
                    <MessageSquareDashed className="size-4" />
                    Start without a project
                  </Button>
                </div>
              </EmptyHeader>
            </div>
          </Empty>
        ) : (
          <>
            {current ? (
              <Timeline
                key={current.thread.id}
                p={current}
                client={client}
                enabled={canAct}
                earlier={earlier}
              />
            ) : (
              selected && (
                <div className="flex-1 p-4 text-sm text-muted-foreground">Opening thread…</div>
              )
            )}
            <div className={"chat-composer-lane composer-wrap" + (!selected ? " hero" : "")}>
              <div className="relative mx-auto w-full max-w-(--chat-content-max-width)">
                {!selected && (
                  <div className="absolute inset-x-0 bottom-full pb-4 text-center">
                    {scratch ? (
                      <>
                        <h1 className="text-2xl font-normal tracking-tight sm:text-3xl">
                          What should we work on?
                        </h1>
                        <p className="mt-2 flex h-6 items-center justify-center text-sm">
                          No project
                        </p>
                      </>
                    ) : (
                      <>
                        <DraftHeroProjectHeading projectName={folder?.title || "Choose a project"}>
                          <label className="relative cursor-pointer font-medium underline decoration-dotted underline-offset-4">
                            {folder?.title || "Choose a project"}
                            <select
                              className="absolute inset-0 w-full cursor-pointer opacity-0"
                              aria-label="Draft project"
                              value={projectId}
                              onChange={(e) => open("", e.target.value)}
                            >
                              {shell.projects.map((p) => (
                                <option key={p.id} value={p.id}>
                                  {p.title}
                                </option>
                              ))}
                            </select>
                          </label>
                        </DraftHeroProjectHeading>
                        <p className="mt-2 flex h-6 items-center justify-center text-sm">
                          <button
                            className="cursor-pointer text-muted-foreground hover:underline"
                            disabled={!canWrite || busy}
                            onClick={startScratch}
                          >
                            or start without a project
                          </button>
                        </p>
                      </>
                    )}
                  </div>
                )}
                <ComposerSurface.Shell contextRow={!selected}>
                  <ComposerSurface.Host>
                    <form
                      className={composerMainSurfaceClassName()}
                      onSubmit={(e) => {
                        e.preventDefault();
                        void send();
                      }}
                    >
                      <div className="relative px-4 pt-3.5 pb-2 sm:pt-4">
                        <textarea
                          ref={input}
                          aria-label="Message"
                          placeholder={
                            selection
                              ? "Ask anything..."
                              : "Enable a provider in Settings to send a message"
                          }
                          value={draft}
                          onChange={(e) => setDrafts({ ...drafts, [draftKey]: e.target.value })}
                          onKeyDown={(e) => {
                            if (
                              e.key === "Enter" &&
                              !e.nativeEvent.isComposing &&
                              !e.shiftKey &&
                              (prefs.sendKey === "Enter" || e.ctrlKey || e.metaKey)
                            ) {
                              e.preventDefault();
                              void send();
                            }
                          }}
                        />
                      </div>
                      <div className="flex min-w-0 flex-nowrap items-center justify-end gap-2 px-2 pb-2">
                        <Models
                          providers={config?.providers ?? []}
                          value={selection}
                          disabled={!canAct || busy || !!run}
                          onChange={(m) => {
                            if (!m) return;
                            const next = { model: m.model, instanceId: m.instanceId };
                            if (!selected) setModel(next);
                            else
                              void action(async () => {
                                await client!.command(selected, "thread.model-selection.set", {
                                  modelSelection: next,
                                });
                              });
                          }}
                        />
                        {selected && permissionPicker}
                        <div className="send-controls">
                          {run && (
                            <button
                              className="icon stop"
                              type="button"
                              aria-label="Stop generation"
                              disabled={!canAct || busy}
                              onClick={() =>
                                action(async () => {
                                  await client!.command(selected, "run.interrupt", {
                                    runId: run.id,
                                  });
                                })
                              }
                            >
                              <Square />
                            </button>
                          )}
                          <button
                            className="send"
                            aria-label={run ? "Queue message" : "Send message"}
                            disabled={!canAct || busy || !draft.trim() || (!selected && !selection)}
                          >
                            <ArrowUp />
                          </button>
                        </div>
                      </div>
                    </form>
                  </ComposerSurface.Host>
                  {!selected && (
                    <ComposerSurface.ContextStrip className="justify-end">
                      {" "}
                      {permissionPicker}
                    </ComposerSurface.ContextStrip>
                  )}
                </ComposerSurface.Shell>
              </div>
            </div>
          </>
        )}
      </main>
      {panel === "settings" && config && (
        <SettingsPanel
          config={config}
          client={client}
          canWrite={permissions.includes("settings:write")}
          prefs={prefs}
          change={setPrefs}
          close={() => setPanel("")}
        />
      )}
      {panel === "project" && client && (
        <AddProject
          canBrowse={permissions.includes("filesystem:read")}
          client={client}
          close={() => setPanel("")}
          select={(id) => open("", id)}
        />
      )}
    </div>
  );
}
createRoot(document.getElementById("root")!).render(<App />);
