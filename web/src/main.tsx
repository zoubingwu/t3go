import { useEffect, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import { ArrowUp, Folder, Menu, MessagesSquare, SlidersHorizontal, Square, X } from "lucide-react";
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
import { Models, modelOptions, modes } from "./controls";
import { SettingsPanel, type Preferences } from "./Settings";
import { Timeline } from "./Timeline";
import { useSession } from "./useSession";
import { Pair, AddProject } from "./PairingAndProjects";
import { Sidebar } from "./Sidebar";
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
    [sidebar, showSidebar] = useState(false);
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
    document.documentElement.dataset.theme = prefs.appearance.toLowerCase();
    store("preferences", prefs);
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
  return (
    <div className="workspace">
      <Sidebar
        shell={shell}
        selected={selected}
        sidebar={sidebar}
        showSidebar={showSidebar}
        open={open}
        canWrite={canWrite}
        setPanel={setPanel}
        environment={config?.environment.label}
        online={!!client}
        newThread={() => {
          open("", projectId);
          input.current?.focus();
        }}
      />
      <main className="conversation">
        <header className="top">
          <button className="icon narrow" aria-label="Open menu" onClick={() => showSidebar(true)}>
            <Menu />
          </button>
          <Folder />
          <span>{folder?.title || "Workspace"}</span>
          <b>/</b>
          <strong>
            {selectedThread?.title || current?.thread.title || (selected ? "Thread" : "New thread")}
          </strong>
        </header>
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
        {current ? (
          <Timeline
            key={current.thread.id}
            p={current}
            client={client}
            enabled={canAct}
            earlier={earlier}
          />
        ) : (
          <div className="empty">
            <MessagesSquare />
            <h1>{selected ? "Opening thread…" : "Start a thread"}</h1>
            {!selected && (
              <p>
                {folder
                  ? "Work with your agent in " + folder.title + "."
                  : "Send a message to start in a scratch workspace."}
              </p>
            )}
          </div>
        )}
        <div className="composer-wrap">
          <form
            className="composer"
            onSubmit={(e) => {
              e.preventDefault();
              void send();
            }}
          >
            <textarea
              ref={input}
              aria-label="Message"
              placeholder="Message your agent…"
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
            <div className="composer-bar">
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
              <label className="mode">
                <SlidersHorizontal />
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
              <div className="send-controls">
                {run && (
                  <button
                    className="icon stop"
                    type="button"
                    aria-label="Stop generation"
                    disabled={!canAct || busy}
                    onClick={() =>
                      action(async () => {
                        await client!.command(selected, "run.interrupt", { runId: run.id });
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
          {!selected && config && !selection && (
            <p className="hint">
              Install and sign in to a provider on the server to start a thread.
            </p>
          )}
        </div>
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
        <AddProject client={client} close={() => setPanel("")} select={(id) => open("", id)} />
      )}
    </div>
  );
}
createRoot(document.getElementById("root")!).render(<App />);
