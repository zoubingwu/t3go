import { useEffect, useState } from "react";
import { FileSurfaceLoading, FileSurfaceNotice } from "./fileSurfaceChrome";

export function VideoPreview({
  src,
  name,
  onError,
}: {
  src: string;
  name: string;
  onError: () => void;
}) {
  const [file, setFile] = useState<File>();
  const [track, setTrack] = useState<string>();
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    if (!file) return;
    const url = URL.createObjectURL(file.slice(0, file.size, "text/vtt"));
    setTrack(url);
    setFailed(false);
    return () => URL.revokeObjectURL(url);
  }, [file]);
  return (
    <>
      <div className="flex min-h-0 flex-1 items-center justify-center bg-black">
        <video
          controls
          playsInline
          src={src}
          aria-label={name}
          className="max-h-full max-w-full"
          onError={(event) => {
            if (event.target === event.currentTarget) onError();
          }}
        >
          {track && (
            <track
              key={track}
              default
              kind="captions"
              label={file?.name}
              src={track}
              onError={() => setFailed(true)}
            />
          )}
        </video>
      </div>
      <label className="flex cursor-pointer items-center gap-2 truncate px-4 py-2 text-xs">
        <span className="font-medium underline underline-offset-2">Add WebVTT captions</span>
        <input
          type="file"
          className="sr-only"
          accept=".vtt,text/vtt"
          onChange={(event) => setFile(event.target.files?.[0])}
        />
        {failed ? "Could not load captions." : file?.name}
      </label>
    </>
  );
}

export function PdfPreview({ src, name }: { src: string; name: string }) {
  const inline =
    navigator.pdfViewerEnabled &&
    !/iPhone|iPad|iPod/.test(navigator.userAgent) &&
    !(navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1);
  return (
    <>
      <a
        className="self-end px-3 py-2 text-xs underline"
        target="_blank"
        rel="noopener noreferrer"
        href={src}
      >
        Open PDF in new tab
      </a>
      {inline && <iframe title={name} src={src} className="min-h-0 flex-1 border-0" />}
    </>
  );
}

const byteLimit = 4096;
async function hexDump(src: string, signal: AbortSignal) {
  const response = await fetch(src, { signal, headers: { Range: "bytes=0-" + byteLimit } });
  const reader = response.body?.getReader();
  if (!reader || !response.ok) throw new Error();
  const bytes = new Uint8Array(byteLimit + 1);
  let size = 0;
  try {
    while (size < bytes.length) {
      const { done, value } = await reader.read();
      if (done) break;
      const part = value.subarray(0, bytes.length - size);
      bytes.set(part, size);
      size += part.length;
    }
  } finally {
    await reader.cancel();
  }
  const lines = [];
  for (let i = 0; i < Math.min(size, byteLimit); i += 16) {
    const row = Array.from(bytes.subarray(i, Math.min(i + 16, size)));
    const hex = row.map((b) => b.toString(16).padStart(2, "0")).join(" ");
    const ascii = row.map((b) => (b >= 32 && b < 127 ? String.fromCharCode(b) : ".")).join("");
    lines.push(i.toString(16).padStart(8, "0") + "    " + hex.padEnd(47) + "    " + ascii);
  }
  return { text: lines.join("\n"), truncated: size > byteLimit };
}

export function HexPreview({ src }: { src: string }) {
  const [result, setResult] = useState<{ text: string; truncated: boolean }>();
  useEffect(() => {
    const controller = new AbortController();
    void hexDump(src, controller.signal).then(setResult, () => {
      if (!controller.signal.aborted) setResult({ text: "Could not read file.", truncated: false });
    });
    return () => controller.abort();
  }, [src]);
  if (!result) return <FileSurfaceLoading />;
  return (
    <>
      {result.truncated && <FileSurfaceNotice>Showing the first 4 KiB.</FileSurfaceNotice>}
      <pre className="overflow-auto p-5 font-mono text-xs leading-6">
        {result.text || "Empty file"}
      </pre>
    </>
  );
}
