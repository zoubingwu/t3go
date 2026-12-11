import { useState } from "react";
import { Connection, uid } from "./protocol";
import { Mark, Modal } from "./controls";

export function Pair({ pair, error }: { pair: (s: string) => Promise<void>; error: string }) {
  const [value, setValue] = useState(""),
    [busy, setBusy] = useState(false),
    [message, report] = useState("");
  return (
    <main className="pair">
      <form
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
        <div className="brand">
          <Mark />
          t3go
        </div>
        <h1>Pair this browser</h1>
        <p>
          Run <code>t3go pair</code> on your server, then enter the one-time code or pairing link.
        </p>
        <label>
          Pairing code or link
          <input
            autoFocus
            required
            autoComplete="off"
            spellCheck={false}
            value={value}
            onChange={(e) => setValue(e.target.value)}
          />
        </label>
        {(message || error) && <p role="alert">{message || error}</p>}
        <button className="primary" disabled={busy || !value.trim()}>
          Connect
        </button>
      </form>
    </main>
  );
}
export function AddProject({
  client,
  close,
  select,
}: {
  client: Connection;
  close: () => void;
  select: (id: string) => void;
}) {
  const [root, setRoot] = useState(""),
    [name, setName] = useState(""),
    [error, report] = useState(""),
    [busy, setBusy] = useState(false);
  return (
    <Modal title="Add project" close={close}>
      <form
        onSubmit={async (e) => {
          e.preventDefault();
          setBusy(true);
          try {
            const id = uid(),
              path = root.trim();
            await client.call("projects.mutate", {
              type: "project.create",
              projectId: id,
              commandId: uid(),
              workspaceRoot: path,
              title: name.trim() || path.split(/[/\\]/).filter(Boolean).pop() || path,
            });
            select(id);
            close();
          } catch (e) {
            report((e as Error).message);
          } finally {
            setBusy(false);
          }
        }}
      >
        <label className="field">
          Workspace path
          <input
            autoFocus
            required
            placeholder="/path/to/project"
            value={root}
            onChange={(e) => setRoot(e.target.value)}
          />
        </label>
        <label className="field">
          Project name
          <input placeholder="Folder name" value={name} onChange={(e) => setName(e.target.value)} />
        </label>
        {error && <p role="alert">{error}</p>}
        <footer>
          <button type="button" onClick={close}>
            Cancel
          </button>
          <button className="primary" disabled={busy || !root.trim()}>
            Add project
          </button>
        </footer>
      </form>
    </Modal>
  );
}
