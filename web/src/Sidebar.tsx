import { useMemo, useState } from "react";
import {
  ChevronDown,
  ChevronRight,
  Folder,
  FolderPlus,
  PanelLeftClose,
  Plus,
  Settings,
  SquarePen,
} from "lucide-react";
import { Mark } from "./controls";
import type { Shell } from "./protocol";

export function Sidebar({
  shell,
  selected,
  sidebar,
  showSidebar,
  open,
  canWrite,
  setPanel,
  environment,
  online,
  newThread,
}: {
  shell: Shell;
  selected: string;
  sidebar: boolean;
  showSidebar: (v: boolean) => void;
  open: (id: string, project: string) => void;
  canWrite: boolean;
  setPanel: (name: string) => void;
  environment?: string;
  online: boolean;
  newThread: () => void;
}) {
  const [collapsed, setCollapsed] = useState<string[]>([]);
  const threads = useMemo(() => {
    const groups = new Map<string, Shell["threads"]>();
    for (const thread of [...shell.threads].sort((a, b) =>
      b.updatedAt.localeCompare(a.updatedAt),
    )) {
      const rows = groups.get(thread.projectId);
      if (rows) rows.push(thread);
      else groups.set(thread.projectId, [thread]);
    }
    return groups;
  }, [shell.threads]);
  return (
    <>
      {sidebar && (
        <button className="scrim" aria-label="Close sidebar" onClick={() => showSidebar(false)} />
      )}
      <aside className={sidebar ? "side shown" : "side"}>
        <header>
          <div className="brand">
            <Mark />
            t3go
          </div>
          <button
            className="icon narrow"
            aria-label="Close menu"
            onClick={() => showSidebar(false)}
          >
            <PanelLeftClose />
          </button>
        </header>
        <button
          className="new"
          onClick={() => {
            newThread();
          }}
        >
          <SquarePen />
          New thread
        </button>
        <div className="side-heading">
          Projects
          <button
            className="icon"
            disabled={!canWrite}
            aria-label="Add project"
            onClick={() => setPanel("project")}
          >
            <FolderPlus />
          </button>
        </div>
        <nav aria-label="Projects and threads">
          {shell.projects.map((project) => {
            const shut = collapsed.includes(project.id);
            return (
              <section key={project.id}>
                <div className="folder">
                  <button
                    aria-expanded={!shut}
                    onClick={() =>
                      setCollapsed((old) =>
                        shut ? old.filter((v) => v !== project.id) : [...old, project.id],
                      )
                    }
                  >
                    {shut ? <ChevronRight /> : <ChevronDown />}
                    <Folder />
                    {project.title}
                  </button>
                  <button
                    className="icon"
                    aria-label={"New thread in " + project.title}
                    onClick={() => open("", project.id)}
                  >
                    <Plus />
                  </button>
                </div>
                {!shut &&
                  (threads.get(project.id) ?? []).map((t) => (
                    <button
                      className={"thread" + (t.id === selected ? " active" : "")}
                      key={t.id}
                      title={t.title}
                      onClick={() => open(t.id, t.projectId)}
                    >
                      <i className={t.pendingRuntimeRequest ? "waiting" : ""} />
                      <span>{t.title || "Untitled thread"}</span>
                    </button>
                  ))}
              </section>
            );
          })}
        </nav>
        <button
          className="settings-link"
          disabled={!environment}
          onClick={() => setPanel("settings")}
        >
          <Settings />
          Settings
        </button>
        <div className="environment">
          <i className={online ? "online" : ""} />
          {environment || "Local environment"}
        </div>
      </aside>
    </>
  );
}
