import { useState, type ReactNode } from "react";
import { MessageSquareText, Palette, Search, Settings2, X } from "lucide-react";
import { Modal, Models, modes } from "./controls";
import type { Config, Connection, Settings } from "./protocol";
import { Button } from "./upstream/components/ui/button";
import { Input } from "./upstream/components/ui/input";
import { Switch } from "./upstream/components/ui/switch";
import { SettingsGroup } from "./upstream/components/settings/SettingsGroup";
import { WorkspacePageContainer } from "./upstream/components/WorkspacePageContainer";
import {
  WorkspaceBreadcrumb,
  WorkspaceBreadcrumbItem,
  WorkspaceBreadcrumbSeparator,
} from "./upstream/components/WorkspaceBreadcrumb";

export type Preferences = { appearance: string; sendKey: string };
const sections = [
  { name: "General", icon: Settings2 },
  { name: "Appearance", icon: Palette },
  { name: "Chat", icon: MessageSquareText },
] as const;

function Row({
  title,
  description,
  children,
}: {
  title: string;
  description: string;
  children: ReactNode;
}) {
  return (
    <div
      data-slot="settings-row"
      className="group/settings-row @container/settings-row rounded-xl px-3 py-3 sm:px-4"
    >
      <div className="flex flex-col gap-3 @min-[32rem]/settings-row:grid @min-[32rem]/settings-row:grid-cols-[minmax(0,1fr)_auto] @min-[32rem]/settings-row:items-center @min-[32rem]/settings-row:gap-8">
        <div className="min-w-0 flex-1 space-y-1">
          <h3 className="text-sm font-medium text-foreground">{title}</h3>
          <p className="max-w-2xl text-pretty text-xs leading-normal text-muted-foreground">
            {description}
          </p>
        </div>
        {children}
      </div>
    </div>
  );
}
function Group({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section className="space-y-2.5">
      <h2 className="flex min-h-7 items-center px-3 text-base font-semibold sm:px-4">{title}</h2>
      <SettingsGroup>{children}</SettingsGroup>
    </section>
  );
}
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
  const [section, select] = useState<string>("General"),
    [query, search] = useState(""),
    [name, setName] = useState(config.settings.environmentName);
  const [saving, save] = useState(false),
    [error, report] = useState("");
  const disabled = !client || !canWrite || saving;
  async function update(patch: Partial<Settings>) {
    if (!client || !canWrite) return;
    save(true);
    report("");
    try {
      await client.call("server.updateSettings", { patch });
    } catch (e) {
      report((e as Error).message);
    } finally {
      save(false);
    }
  }
  const s = config.settings;
  return (
    <Modal title="Settings" wide close={close}>
      <div className="relative flex h-full min-h-0 flex-1">
        <nav
          aria-label="Settings sections"
          className="flex w-60 shrink-0 flex-col gap-2 border-e bg-sidebar p-2 text-sidebar-foreground max-md:w-14"
        >
          <label className="flex h-8 items-center gap-2 rounded-md px-2 py-1.5 text-sm font-medium text-sidebar-muted-foreground hover:bg-sidebar-row-hover max-md:hidden">
            <Search className="size-4 shrink-0" />
            <input
              type="search"
              className="min-w-0 flex-1 outline-none"
              aria-label="Search settings sections"
              placeholder="Search"
              value={query}
              onChange={(e) => search(e.target.value)}
            />
          </label>
          <div className="space-y-1">
            {sections
              .filter((e) => e.name.toLowerCase().includes(query.toLowerCase()))
              .map(({ name, icon: Icon }) => (
                <button
                  key={name}
                  aria-label={name}
                  title={name}
                  aria-current={section === name ? "page" : undefined}
                  className="flex h-8 w-full cursor-pointer items-center gap-2.5 rounded-(--control-radius) px-2.5 text-sm font-medium text-sidebar-muted-foreground hover:bg-sidebar-row-hover aria-[current=page]:bg-sidebar-row-active aria-[current=page]:text-sidebar-foreground"
                  onClick={() => select(name)}
                >
                  <Icon className="size-4 shrink-0" />
                  <span className="max-md:sr-only">{name}</span>
                </button>
              ))}
          </div>
        </nav>
        <div className="flex min-h-0 min-w-0 flex-1 flex-col">
          <header className="flex h-12 shrink-0 items-center gap-3 border-b ps-5 pe-2">
            <WorkspaceBreadcrumb ariaLabel="Settings breadcrumb">
              <WorkspaceBreadcrumbItem>Settings</WorkspaceBreadcrumbItem>
              <WorkspaceBreadcrumbSeparator />
              <WorkspaceBreadcrumbItem current>{section}</WorkspaceBreadcrumbItem>
            </WorkspaceBreadcrumb>
            <Button
              size="icon-sm"
              variant="ghost-muted"
              className="ms-auto"
              aria-label="Close"
              onClick={close}
            >
              <X />
            </Button>
          </header>
          <div className="topbar-scroll-fade scrollbar-gutter-both min-h-0 flex-1 overflow-y-auto">
            <WorkspacePageContainer className="gap-8">
              {section === "General" && (
                <>
                  <Group title="Environment">
                    <Row title="Environment name" description="The name shown for this server.">
                      <Input
                        aria-label="Environment name"
                        size="sm"
                        nativeInput
                        value={name}
                        disabled={disabled}
                        placeholder={config.environment.label}
                        onChange={(e) => setName(e.target.value)}
                        onBlur={() => {
                          if (name !== s.environmentName) void update({ environmentName: name });
                        }}
                        onKeyDown={(e) => {
                          if (e.key === "Enter") e.currentTarget.blur();
                        }}
                      />
                    </Row>
                  </Group>
                  <Group title="Server">
                    <Row
                      title="Keep awake while agents work"
                      description="Keep this machine awake while an agent is running."
                    >
                      <Switch
                        size="sm"
                        aria-label="Keep awake while agents work"
                        disabled={disabled}
                        checked={s.keepAwakeWhileAgentsWork}
                        onCheckedChange={(v) => void update({ keepAwakeWhileAgentsWork: v })}
                      />
                    </Row>
                    <Row
                      title="Continue threads after server updates"
                      description="Resume active threads when this server finishes updating."
                    >
                      <Switch
                        size="sm"
                        aria-label="Continue threads after server updates"
                        disabled={disabled}
                        checked={s.continueThreadsAfterServerUpdate}
                        onCheckedChange={(v) =>
                          void update({ continueThreadsAfterServerUpdate: v })
                        }
                      />
                    </Row>
                  </Group>
                </>
              )}
              {section === "Appearance" && (
                <Group title="Theme">
                  <Row
                    title="Appearance"
                    description="Use the system appearance or choose a light or dark interface."
                  >
                    <select
                      aria-label="Appearance"
                      value={prefs.appearance}
                      onChange={(e) => change({ ...prefs, appearance: e.target.value })}
                    >
                      {["System", "Light", "Dark"].map((v) => (
                        <option key={v}>{v}</option>
                      ))}
                    </select>
                  </Row>
                </Group>
              )}
              {section === "Chat" && (
                <>
                  <Group title="Composer">
                    <Row
                      title="Send message with"
                      description="Choose the keyboard shortcut for sending a message."
                    >
                      <select
                        aria-label="Send message with"
                        value={prefs.sendKey}
                        onChange={(e) => change({ ...prefs, sendKey: e.target.value })}
                      >
                        <option>Enter</option>
                        <option>Ctrl / ⌘ + Enter</option>
                      </select>
                    </Row>
                  </Group>
                  <Group title="Thread defaults">
                    <Row title="Default model" description="Model used when starting a thread.">
                      <Models
                        providers={config.providers}
                        allowDefault
                        disabled={disabled}
                        value={s.defaultModelSelection}
                        onChange={(m) =>
                          void update({
                            defaultModelSelection: m && {
                              instanceId: m.instanceId,
                              model: m.model,
                            },
                          })
                        }
                      />
                    </Row>
                    <Row
                      title="New thread permissions"
                      description="Permission mode for new threads on this server."
                    >
                      <select
                        aria-label="New thread permissions"
                        value={s.defaultRuntimeMode}
                        disabled={disabled}
                        onChange={(e) => void update({ defaultRuntimeMode: e.target.value })}
                      >
                        {Object.entries(modes).map(([k, v]) => (
                          <option key={k} value={k}>
                            {v}
                          </option>
                        ))}
                      </select>
                    </Row>
                  </Group>
                </>
              )}
              {error && <p role="alert">{error}</p>}
            </WorkspacePageContainer>
          </div>
        </div>
      </div>
    </Modal>
  );
}
