import { useEffect, useRef, useState } from "react";
import { ArrowLeft, ArrowUp, ArrowDown, Folder } from "lucide-react";
import { Connection, uid } from "./protocol";
import { Modal } from "./controls";

import { Button } from "./upstream/components/ui/button";
import { Input } from "./upstream/components/ui/input";
import { StandalonePage, StandalonePageHeader } from "./upstream/components/ui/standalone-page";

export function Pair({ pair, error }: { pair: (s: string) => Promise<void>; error: string }) {
  const [value, setValue] = useState(""),
    [busy, setBusy] = useState(false),
    [message, report] = useState("");
  return (
    <StandalonePage>
      <StandalonePageHeader
        title="Pair with this environment"
        description="Enter a pairing token to start a session with this environment."
      />
      <form
        className="mt-6 space-y-4"
        onSubmit={async (e) => {
          e.preventDefault();
          setBusy(true);
          try {
            await pair(value);
          } catch (e) {
            report((e as Error).message);
          } finally {
            setBusy(false);
          }
        }}
      >
        <div className="space-y-2">
          <label htmlFor="pairing-token" className="block text-sm font-medium">
            Pairing token
          </label>
          <Input
            id="pairing-token"
            nativeInput
            placeholder="Paste a one-time token or pairing link"
            autoFocus
            required
            autoComplete="off"
            spellCheck={false}
            value={value}
            onChange={(e) => setValue(e.target.value)}
          />
        </div>
        {(message || error) && <p role="alert">{message || error}</p>}
        <div className="flex flex-wrap gap-2">
          <Button size="sm" type="submit" disabled={busy || !value.trim()}>
            {busy ? "Pairing..." : "Continue"}
          </Button>
          <Button size="sm" variant="outline" onClick={() => location.reload()}>
            Reload app
          </Button>
        </div>
      </form>
      <div className="mt-6 rounded-lg border border-border/70 bg-background/55 px-3 py-3 text-xs leading-relaxed text-muted-foreground">
        Run <code>t3go pair</code> on your server to get a one-time token or pairing link.
      </div>
    </StandalonePage>
  );
}
type FolderList = { parentPath: string; entries: { name: string; fullPath: string }[] };
export function AddProject({
  client,
  close,
  select,
  canBrowse,
}: {
  client: Connection;
  close: () => void;
  select: (id: string) => void;
  canBrowse: boolean;
}) {
  const [path, setPath] = useState(canBrowse ? "~/" : ""),
    [listing, setListing] = useState<FolderList | null>(null);
  const [active, setActive] = useState(-1),
    [error, report] = useState(""),
    [busy, setBusy] = useState(false);
  const input = useRef<HTMLInputElement>(null),
    list = useRef<HTMLDivElement>(null);
  useEffect(() => {
    let live = true;
    setListing(null);
    setActive(-1);
    report("");
    if (!canBrowse || !path.trim()) return;
    const timer = setTimeout(() => {
      client.call<FolderList>("filesystem.browse", { partialPath: path }).then(
        (x) => {
          if (live) setListing(x);
        },
        (e) => {
          if (live) report(e.message);
        },
      );
    }, 100);
    return () => {
      live = false;
      clearTimeout(timer);
    };
  }, [client, canBrowse, path]);
  const dirs = listing?.entries ?? [];
  function enterFolder(fullPath: string) {
    setPath(fullPath + (fullPath.includes("\\") ? "\\" : "/"));
    input.current?.focus();
  }
  async function add() {
    if (!path.trim() || busy) return;
    setBusy(true);
    report("");
    try {
      const raw = path.trim();
      const root = canBrowse
        ? (
            await client.call<FolderList>("filesystem.browse", {
              partialPath: /[\\/]$/.test(raw) ? raw : raw + "/",
            })
          ).parentPath
        : raw;
      const projectId = uid();
      await client.call("projects.mutate", {
        type: "project.create",
        projectId,
        commandId: uid(),
        workspaceRoot: root,
        title: root.split(/[/\\]/).filter(Boolean).pop() || root,
      });
      select(projectId);
      close();
    } catch (e) {
      report((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  return (
    <Modal title="Add project" close={close}>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          void add();
        }}
      >
        <div className="flex h-12 items-center gap-2 px-2.5">
          <Button size="icon-xs" variant="ghost-muted" aria-label="Close" onClick={close}>
            <ArrowLeft />
          </Button>
          <input
            ref={input}
            className="min-w-0 flex-1 text-sm outline-none"
            aria-label="Workspace path"
            autoFocus
            placeholder="/path/to/project"
            value={path}
            onChange={(e) => setPath(e.target.value)}
            onKeyDown={(e) => {
              if ((e.key === "ArrowDown" || e.key === "ArrowUp") && dirs.length) {
                e.preventDefault();
                const next =
                  (active + (e.key === "ArrowDown" ? 1 : -1) + dirs.length) % dirs.length;
                setActive(next);
                list.current?.children[next]?.scrollIntoView({ block: "nearest" });
              }
              if (e.key === "Enter" && active >= 0 && dirs[active]) {
                e.preventDefault();
                enterFolder(dirs[active].fullPath);
              }
            }}
          />
          <Button size="xs" type="submit" variant="outline" disabled={!path.trim() || busy}>
            Add <kbd>Enter</kbd>
          </Button>
        </div>
        {canBrowse && (
          <div className="max-h-[45dvh] overflow-auto p-2">
            <h3 className="px-2 py-1.5 text-xs font-medium text-muted-foreground">Directories</h3>
            <div ref={list}>
              {dirs.map((d, i) => (
                <button
                  type="button"
                  key={d.fullPath}
                  className="flex h-8 w-full cursor-pointer items-center gap-2 rounded-md px-2 text-start text-sm hover:bg-accent data-active:bg-accent"
                  aria-pressed={active === i}
                  data-active={active === i || undefined}
                  onClick={() => enterFolder(d.fullPath)}
                >
                  <Folder className="size-4 text-muted-foreground" />
                  {d.name}
                </button>
              ))}
            </div>
          </div>
        )}
        {error && (
          <p className="px-4 py-2" role="alert">
            {error}
          </p>
        )}
        <footer className="flex items-center gap-1 border-t bg-muted/60 px-4 py-2.5 text-xs text-muted-foreground">
          {canBrowse && (
            <>
              <kbd>
                <ArrowUp className="size-3" />
              </kbd>
              <kbd>
                <ArrowDown className="size-3" />
              </kbd>
              Navigate
            </>
          )}
          <kbd className="ms-2">Esc</kbd>Close
        </footer>
      </form>
    </Modal>
  );
}
