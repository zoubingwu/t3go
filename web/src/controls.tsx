import { useEffect, useRef, type ReactNode } from "react";
import { ChevronsUpDown, X } from "lucide-react";
import * as stylex from "@stylexjs/stylex";
import type { Model, Provider } from "./protocol";

const styles = stylex.create({
  mark: {
    display: "inline-grid",
    placeItems: "center",
    backgroundColor: "#226653",
    color: "#fff",
    borderRadius: 7,
    width: 28,
    height: 28,
    fontFamily: "monospace",
    fontWeight: 700,
    fontSize: 16,
    letterSpacing: "-0.08em",
  },
  modalHeader: { display: "flex", alignItems: "center", justifyContent: "space-between", gap: 16 },
});
export function Mark() {
  return (
    <span aria-hidden="true" {...stylex.props(styles.mark)}>
      ›_
    </span>
  );
}
export function Modal({
  title,
  close,
  children,
}: {
  title: string;
  close: () => void;
  children: ReactNode;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const d = ref.current!;
    d.showModal();
    return () => d.close();
  }, []);
  return (
    <dialog
      ref={ref}
      onCancel={(e) => {
        e.preventDefault();
        close();
      }}
      onClick={(e) => {
        if (e.target === e.currentTarget) close();
      }}
      aria-label={title}
    >
      <section className="modal">
        <header {...stylex.props(styles.modalHeader)}>
          <h2>{title}</h2>
          <button className="icon" aria-label="Close" onClick={close}>
            <X />
          </button>
        </header>
        {children}
      </section>
    </dialog>
  );
}
export const modes: Record<string, string> = {
  auto: "Auto",
  "approval-required": "Ask for approval",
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
      <ChevronsUpDown size={13} />
    </span>
  );
}
