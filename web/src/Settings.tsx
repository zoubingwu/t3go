import { useState } from "react";
import { Modal, Models, modes } from "./controls";
import { type Config, type Connection, type Settings as ServerSettings } from "./protocol";

export type Preferences = { appearance: string; sendKey: string };
export function SettingsPanel({
  config,
  client,
  canWrite,
  prefs,
  change,
  close,
}: {
  config: Config;
  client: Connection | null;
  canWrite: boolean;
  prefs: Preferences;
  change: (p: Preferences) => void;
  close: () => void;
}) {
  const [settings, set] = useState(config.settings),
    [saving, save] = useState(false),
    [error, report] = useState("");
  async function submit() {
    save(true);
    report("");
    try {
      const patch = Object.fromEntries(
        Object.entries(settings).filter(
          ([key, value]) =>
            JSON.stringify(value) !== JSON.stringify(initial[key as keyof ServerSettings]),
        ),
      );
      if (Object.keys(patch).length) {
        if (!client) throw Error("Reconnect before saving environment settings.");
        await client.call("server.updateSettings", { patch });
      }
      change(local);
      close();
    } catch (e) {
      report(String(e instanceof Error ? e.message : e));
    } finally {
      save(false);
    }
  }
  const [initial] = useState(config.settings),
    [local, setLocal] = useState(prefs);
  return (
    <Modal
      title="Settings"
      close={() => {
        if (!saving) close();
      }}
    >
      <form
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <h3>This browser</h3>
        <label className="field">
          Appearance
          <select
            value={local.appearance}
            onChange={(e) => setLocal({ ...local, appearance: e.target.value })}
          >
            {["System", "Light", "Dark"].map((x) => (
              <option key={x}>{x}</option>
            ))}
          </select>
        </label>
        <label className="field">
          Send message with
          <select
            value={local.sendKey}
            onChange={(e) => setLocal({ ...local, sendKey: e.target.value })}
          >
            <option>Enter</option>
            <option>Ctrl / ⌘ + Enter</option>
          </select>
        </label>
        <fieldset disabled={!canWrite || !client || saving}>
          <legend>Environment</legend>
          <label className="field">
            Environment name
            <input
              value={settings.environmentName}
              placeholder={config.environment.label}
              onChange={(e) => set({ ...settings, environmentName: e.target.value })}
            />
          </label>
          <label className="field">
            Default model
            <Models
              providers={config.providers}
              value={settings.defaultModelSelection}
              allowDefault
              onChange={(m) =>
                set({
                  ...settings,
                  defaultModelSelection: m && { instanceId: m.instanceId, model: m.model },
                })
              }
            />
          </label>
          <label className="field">
            New thread permissions
            <select
              value={settings.defaultRuntimeMode}
              onChange={(e) => set({ ...settings, defaultRuntimeMode: e.target.value })}
            >
              {Object.entries(modes).map(([k, v]) => (
                <option key={k} value={k}>
                  {v}
                </option>
              ))}
            </select>
          </label>
          <label className="check">
            <input
              type="checkbox"
              checked={settings.keepAwakeWhileAgentsWork}
              onChange={(e) => set({ ...settings, keepAwakeWhileAgentsWork: e.target.checked })}
            />
            Keep awake while agents work
          </label>
          <label className="check">
            <input
              type="checkbox"
              checked={settings.continueThreadsAfterServerUpdate}
              onChange={(e) =>
                set({ ...settings, continueThreadsAfterServerUpdate: e.target.checked })
              }
            />
            Continue threads after server updates
          </label>
        </fieldset>
        {error && <p role="alert">{error}</p>}
        <footer>
          <button type="button" onClick={close} disabled={saving}>
            Cancel
          </button>
          <button className="primary" disabled={saving}>
            Save settings
          </button>
        </footer>
      </form>
    </Modal>
  );
}
