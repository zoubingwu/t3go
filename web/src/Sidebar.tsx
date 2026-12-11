import { useState } from "react";
import {
  Folder,
  Laptop,
  Clock3,
  PanelLeftClose,
  Plus,
  Search,
  Settings,
  SquarePen,
} from "lucide-react";
import { ProjectIcon } from "./controls";
import { Button } from "./upstream/components/ui/button";
import type { Shell } from "./protocol";

const row =
  "flex h-9 w-full min-w-0 cursor-pointer items-center gap-2.5 rounded-(--control-radius) px-2.5 text-start text-sm text-sidebar-foreground hover:bg-sidebar-row-hover";
export function Sidebar({
  shell,
  selected,
  open,
  canWrite,
  setPanel,
  newThread,
  close,
  environment,
}: {
  environment: string;
  shell: Shell;
  selected: string;
  open: (id: string, project: string) => void;
  canWrite: boolean;
  setPanel: (name: string) => void;
  newThread: () => void;
  close: () => void;
}) {
  const [query, search] = useState(""),
    [scope, setScope] = useState(""),
    [menu, setMenu] = useState(false);
  const project = shell.projects.find((p) => p.id === scope);
  const threads = shell.threads
    .filter(
      (t) =>
        (!project || t.projectId === project.id) &&
        t.title.toLowerCase().includes(query.toLowerCase()),
    )
    .sort((a, b) => b.updatedAt.localeCompare(a.updatedAt));
  return (
    <aside
      data-app-sidebar=""
      className="side surface-grain flex min-h-0 flex-col border-e bg-sidebar text-sidebar-foreground"
    >
      <header className="flex h-(--workspace-topbar-height) shrink-0 items-center gap-2 px-2">
        <Button size="icon-sm" variant="ghost-muted" aria-label="Close sidebar" onClick={close}>
          <PanelLeftClose />
        </Button>
        <span className="text-sm font-medium tracking-tight">t3go</span>
      </header>
      <div className="relative flex items-center gap-0 px-2 py-2">
        <label className="flex h-8 min-w-0 flex-1 items-center gap-2 rounded-md px-2 py-1.5 text-sm font-medium text-sidebar-muted-foreground hover:bg-sidebar-row-hover focus-within:ring-1 focus-within:ring-ring/70">
          <Search className="size-4 shrink-0" />
          <input
            className="min-w-0 flex-1 outline-none"
            aria-label="Search threads"
            type="search"
            placeholder="Search"
            value={query}
            onChange={(e) => search(e.target.value)}
          />
        </label>
        {!!shell.projects.length && (
          <Button
            size="icon-sm"
            variant="ghost-muted"
            aria-label="Project scope"
            aria-expanded={menu}
            onClick={() => setMenu(!menu)}
          >
            <Folder />
          </Button>
        )}
        <Button
          size="icon-sm"
          variant="ghost-muted"
          aria-label="New thread"
          disabled={!canWrite}
          onClick={() => (project ? open("", project.id) : newThread())}
        >
          <SquarePen />
        </Button>
        {menu && (
          <>
            <button
              aria-label="Close project picker"
              className="fixed inset-0 z-10 cursor-default"
              onClick={() => setMenu(false)}
            />
            <div className="dropdown-glass absolute inset-x-2 top-full z-20 rounded-xl border p-1">
              {[{ id: "", title: "All projects" }, ...shell.projects].map((p) => (
                <button
                  key={p.id}
                  className={row}
                  onClick={() => {
                    setScope(p.id);
                    setMenu(false);
                  }}
                >
                  <Folder className="size-4" />
                  {p.title}
                </button>
              ))}
              <button
                className={row}
                disabled={!canWrite}
                onClick={() => {
                  setMenu(false);
                  setPanel("project");
                }}
              >
                <Plus className="size-4" />
                Add project
              </button>
            </div>
          </>
        )}
      </div>
      <nav aria-label="Threads" className="min-h-0 flex-1 overflow-auto px-2 pt-0.5">
        {!threads.length && (
          <div className="flex flex-col items-center gap-2 px-2 py-6 text-center text-xs text-muted-foreground/60">
            {query
              ? "No matching threads"
              : shell.projects.length
                ? "No threads yet"
                : "No projects yet"}
            {!shell.projects.length && (
              <button
                className="inline-flex cursor-pointer items-center gap-1.5 rounded-md border border-sidebar-border px-2.5 py-1 text-2xs font-medium text-sidebar-muted-foreground hover:bg-sidebar-row-hover"
                disabled={!canWrite}
                onClick={() => setPanel("project")}
              >
                <Plus className="size-3" />
                Add project
              </button>
            )}
          </div>
        )}
        {threads.map((t) => {
          const projectName =
            shell.projects.find((p) => p.id === t.projectId)?.title || "No project";
          const stamp = new Date(t.updatedAt),
            mins = Math.max(0, Math.floor((Date.now() - stamp.getTime()) / 60000));
          const time =
            mins < 1
              ? "now"
              : mins < 60
                ? mins + "m"
                : mins < 1440
                  ? Math.floor(mins / 60) + "h"
                  : stamp.toLocaleDateString();
          return (
            <div key={t.id} className="list-none py-0.5">
              <button
                className="group/sidebar-row relative w-full cursor-pointer overflow-hidden rounded-md text-left outline-none select-none hover:bg-sidebar-row-hover focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring aria-[current=page]:bg-sidebar-row-active light:aria-[current=page]:ring-1 light:aria-[current=page]:ring-inset light:aria-[current=page]:ring-sidebar-border/70"
                aria-label={t.title}
                aria-current={t.id === selected ? "page" : undefined}
                onClick={() => open(t.id, t.projectId)}
              >
                <div className="relative z-10 px-(--sidebar-row-content-inset) py-(--sidebar-content-inset)">
                  <div className="flex h-5 min-w-0 items-center gap-1.5 text-xs text-secondary-label">
                    <ProjectIcon name={projectName} />
                    <span className="min-w-0 flex-1 truncate">{projectName}</span>
                    {t.pendingRuntimeRequest ? (
                      <span className="text-warning">Needs approval</span>
                    ) : (
                      <>
                        <Clock3 className="size-3" />
                        <time dateTime={t.updatedAt}>{time}</time>
                      </>
                    )}
                  </div>
                  <div className="mt-1 min-w-0 truncate text-sm font-medium">{t.title}</div>
                  <div className="flex h-5 items-center gap-1.5 text-xs text-secondary-label">
                    <Laptop className="size-3.5" />
                    <span className="truncate">{environment}</span>
                  </div>
                </div>
              </button>
            </div>
          );
        })}
      </nav>
      <div className="p-2">
        <Button
          size="icon-sm"
          variant="ghost-muted"
          aria-label="Settings"
          title="Settings"
          onClick={() => setPanel("settings")}
        >
          <Settings />
        </Button>
      </div>
    </aside>
  );
}
