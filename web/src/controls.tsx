import { useEffect, useRef, type ReactNode } from "react";
import { ChevronDown } from "lucide-react";
import { ProjectMonogram } from "./upstream/components/ProjectMonogram";
import { deriveProjectIdentity } from "./upstream/projectIdentity";
import type { Model, Provider } from "./protocol";

export function ProjectIcon({ name, className }: { name: string; className?: string }) {
  const { monogram, color } = deriveProjectIdentity(name);
  return <ProjectMonogram text={monogram} color={color} className={className} />;
}
export function Modal({
  title,
  close,
  children,
  wide = false,
}: {
  title: string;
  close: () => void;
  children: ReactNode;
  wide?: boolean;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const d = ref.current!;
    d.showModal();
    return () => d.close();
  }, []);
  return (
    <dialog
      className={wide ? "settings-dialog" : "project-dialog dialog-glass"}
      ref={ref}
      onCancel={(e) => {
        e.preventDefault();
        if (document.activeElement instanceof HTMLElement) document.activeElement.blur();
        close();
      }}
      onClick={(e) => {
        if (e.target === e.currentTarget) close();
      }}
      aria-label={title}
    >
      {children}
    </dialog>
  );
}
export const modes: Record<string, string> = {
  auto: "Auto",
  "approval-required": "Supervised",
  "auto-accept-edits": "Auto-accept edits",
  "full-access": "Full access",
};
export function modelOptions(providers: Provider[]) {
  return providers
    .filter((p) => p.enabled && p.installed)
    .flatMap((p) =>
      p.models.map((m) => ({
        instanceId: p.instanceId,
        model: m.slug,
        label: m.name || m.slug,
        provider: p.displayName,
      })),
    );
}
export function Models({
  providers,
  value,
  onChange,
  disabled,
  allowDefault = false,
}: {
  providers: Provider[];
  value?: Model | null;
  onChange: (m: Model | null) => void;
  disabled?: boolean;
  allowDefault?: boolean;
}) {
  const rows = modelOptions(providers);
  if (value && !rows.some((m) => m.instanceId === value.instanceId && m.model === value.model))
    rows.push({ ...value, label: value.model, provider: value.instanceId });
  const key = (m: Model) => JSON.stringify([m.instanceId, m.model]);
  return (
    <span className="select-wrap">
      <select
        aria-label={allowDefault ? "Default model" : "Model"}
        disabled={disabled}
        value={value ? key(value) : ""}
        onChange={(e) => onChange(rows.find((m) => key(m) === e.target.value) ?? null)}
      >
        {(allowDefault || !value) && (
          <option value="">{allowDefault ? "Automatic" : "Choose model"}</option>
        )}
        {[...new Set(rows.map((m) => m.provider))].map((group) => (
          <optgroup key={group} label={group}>
            {rows
              .filter((m) => m.provider === group)
              .map((m) => (
                <option key={key(m)} value={key(m)}>
                  {m.label}
                </option>
              ))}
          </optgroup>
        ))}
      </select>
      <ChevronDown size={13} />
    </span>
  );
}
