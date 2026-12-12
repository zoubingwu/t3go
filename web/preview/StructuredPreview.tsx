import { parseDelimitedPreview } from "@t3tools/shared/delimitedPreview";
import { useState } from "react";
import { FileSurfaceNotice } from "./fileSurfaceChrome";

export function TablePreview({ text, delimiter }: { text: string; delimiter: "," | "\t" }) {
  const { rows, truncated } = parseDelimitedPreview(text, delimiter);
  return (
    <>
      {truncated && (
        <FileSurfaceNotice>Partial table. Switch to source to see more.</FileSurfaceNotice>
      )}
      <div className="min-h-0 overflow-auto">
        <table className="w-full border-separate border-spacing-0 text-left text-sm tabular-nums">
          <tbody>
            {rows.map((row, i) => {
              const Cell = i === 0 ? "th" : "td";
              return (
                <tr key={i} className="hover:bg-muted/40">
                  <td className="w-10 border-b px-3 text-right font-mono text-xs text-muted-foreground">
                    {i || ""}
                  </td>
                  {row.map((value, j) => (
                    <Cell
                      key={j}
                      className="max-w-96 border-b px-4 py-3 whitespace-pre-wrap wrap-anywhere first:pl-3 [&:is(th)]:sticky [&:is(th)]:top-0 [&:is(th)]:bg-muted"
                    >
                      {value}
                    </Cell>
                  ))}
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
    </>
  );
}

type Entry = [string, unknown];

function childrenOf(value: object): Entry[] {
  if (!(value instanceof Element)) return Object.entries(value);
  const entries: Entry[] = Array.from(value.attributes, (a) => ["@" + a.name, a.value]);
  for (const child of value.childNodes) {
    if (child instanceof Element) entries.push([child.tagName, child]);
    else if (child.textContent?.trim()) entries.push([child.nodeName, child.textContent]);
  }
  return entries;
}

function Branch({ label, value, depth }: { label: string; value: unknown; depth: number }) {
  const [open, setOpen] = useState(depth < 2);
  const [limit, setLimit] = useState(80);
  const key = <span className="font-medium text-sky-700 dark:text-sky-300">{label}</span>;
  if (typeof value !== "object" || value === null) {
    return (
      <div className="pl-4">
        {key} <span className="text-muted-foreground">=</span>{" "}
        <span
          className={
            typeof value === "string"
              ? "text-emerald-700 dark:text-emerald-300"
              : "text-violet-600 dark:text-violet-300"
          }
        >
          {JSON.stringify(value)}
        </span>
      </div>
    );
  }
  const entries = childrenOf(value);
  const count = Array.isArray(value) ? "[" + entries.length + "]" : "{ " + entries.length + " }";
  return (
    <details open={open} onToggle={(event) => setOpen(event.currentTarget.open)}>
      <summary className="cursor-pointer rounded hover:bg-muted">
        {key} <span className="text-muted-foreground">{count}</span>
      </summary>
      {open && (
        <div className="ml-1.5 border-l pl-4">
          {entries.slice(0, limit).map(([k, v], i) => (
            <Branch key={i} label={k} value={v} depth={depth + 1} />
          ))}
          {entries.length > limit && (
            <button className="cursor-pointer underline" onClick={() => setLimit(limit + 80)}>
              Show more
            </button>
          )}
        </div>
      )}
    </details>
  );
}

function parseTree(text: string, format: "json" | "jsonl" | "xml"): Entry | null {
  try {
    if (format === "xml") {
      if (/<!DOCTYPE/i.test(text)) return null;
      const doc = new DOMParser().parseFromString(text, "application/xml");
      if (doc.querySelector("parsererror")) return null;
      return [doc.documentElement.tagName, doc.documentElement];
    }
    if (format === "jsonl")
      return [
        "JSON Lines",
        text
          .split(/\r?\n/)
          .filter((line) => line.trim())
          .map((line) => JSON.parse(line)),
      ];
    return ["JSON", JSON.parse(text)];
  } catch {
    return null;
  }
}

export function TreePreview({ text, format }: { text: string; format: "json" | "jsonl" | "xml" }) {
  const root = parseTree(text, format);
  if (!root)
    return (
      <>
        <FileSurfaceNotice>Could not display the tree. Showing source.</FileSurfaceNotice>
        <pre className="overflow-auto p-4 text-xs">{text}</pre>
      </>
    );
  return (
    <div className="min-h-0 overflow-auto p-5 font-mono text-sm leading-7 whitespace-pre">
      <Branch label={root[0]} value={root[1]} depth={0} />
    </div>
  );
}
