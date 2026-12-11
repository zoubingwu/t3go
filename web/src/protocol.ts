export type Fields = Record<string, unknown>;
export type Model = {
  instanceId: string;
  model: string;
  options?: { id: string; value: unknown }[];
};
export type Project = { id: string; title: string; workspaceRoot: string };
export type Thread = {
  id: string;
  projectId: string;
  title: string;
  updatedAt: string;
  modelSelection?: Model;
  runtimeMode?: string;
  pendingRuntimeRequest?: { id: string };
};
export type Message = {
  id: string;
  role: string;
  text: string;
  createdAt: string;
  streaming?: boolean;
};
export type Run = { id: string; status: string; ordinal: number; error?: string };
export type RuntimeRequest = { id: string; status: string; kind: string };
export type Question = {
  id: string;
  question: string;
  options?: { label: string; description?: string }[];
};
export type Item = {
  id: string;
  type: string;
  status: string;
  threadId: string;
  runId?: string;
  title?: string;
  text?: string;
  startedAt?: string;
  updatedAt: string;
  requestId?: string;
  messageId?: string;
  command?: string;
  failure?: { message?: string };
  prompt?: string;
  reason?: string;
  output?: unknown;
  input?: unknown;
  result?: unknown;
  markdown?: string;
  diffStr?: string;
  questions?: Question[];
  options?: { decision: string; label: string }[];
};
export type Projection = {
  historyCursor?: string | null;
  thread: Thread;
  messages: Message[];
  runs: Run[];
  turnItems: Item[];
  runtimeRequests: RuntimeRequest[];
  visibleTurnItems: { item: Item }[];
};
export type Provider = {
  instanceId: string;
  displayName: string;
  enabled: boolean;
  installed: boolean;
  models: { slug: string; name?: string }[];
};
export type Settings = {
  environmentName: string;
  defaultRuntimeMode: string;
  defaultModelSelection: Model | null;
  keepAwakeWhileAgentsWork: boolean;
  continueThreadsAfterServerUpdate: boolean;
};
export type Config = {
  environment: { label: string; serverVersion: string };
  providers: Provider[];
  settings: Settings;
};
export type Shell = { projects: Project[]; threads: Thread[] };

export function uid() {
  return [...crypto.getRandomValues(new Uint8Array(16))]
    .map((n) => n.toString(16).padStart(2, "0"))
    .join("");
}

export async function post<T>(path: string, payload?: Fields): Promise<T> {
  const res = await fetch(path, {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", "x-t3-orchestration-protocol": "2" },
    body: JSON.stringify(payload ?? {}),
  });
  if (!res.ok)
    throw new Error(
      res.status === 401
        ? "Pairing expired. Use a new pairing code."
        : "Request failed (" + res.status + ").",
    );
  return res.json();
}

type Listener = {
  chunk?: (values: unknown[]) => void;
  finish: (value: unknown) => void;
  fail: (error: Error) => void;
};
function failure(value: unknown): string {
  if (typeof value === "string") return value;
  if (Array.isArray(value)) return failure(value[0]);
  if (value && typeof value === "object") {
    const v = value as Fields;
    for (const key of ["message", "reason", "error", "defect", "failure", "cause", "causes"]) {
      const candidate = Array.isArray(v[key]) ? v[key][0] : v[key];
      if (candidate) return failure(candidate);
    }
  }
  return "The server could not complete the request.";
}

export class Connection {
  private pending = new Map<number, Listener>();
  private next = 0;
  private constructor(private ws: WebSocket) {
    ws.onmessage = ({ data }) => {
      const f = JSON.parse(data);
      const entry = this.pending.get(f.requestId);
      if (!entry) return;
      if (f._tag === "Chunk") {
        entry.chunk?.(f.values);
        ws.send(JSON.stringify({ _tag: "Ack", requestId: f.requestId }));
      } else if (f._tag === "Exit") {
        this.pending.delete(f.requestId);
        if (f.exit._tag === "Success") entry.finish(f.exit.value);
        else entry.fail(Error(failure(f.exit.cause)));
      }
    };
    ws.addEventListener("close", () => {
      for (const entry of this.pending.values())
        if (!entry.chunk) entry.fail(Error("Disconnected. Check the thread before retrying."));
      this.pending.clear();
    });
  }
  static async open() {
    const { ticket } = await post<{ ticket: string }>("/api/auth/websocket-ticket/rpc");
    const url = new URL("/ws", location.href);
    url.protocol = location.protocol === "https:" ? "wss:" : "ws:";
    url.search = new URLSearchParams({ orchestrationProtocol: "2", wsTicket: ticket }).toString();
    const ws = new WebSocket(url);
    await new Promise<void>((resolve, reject) => {
      ws.onopen = () => resolve();
      ws.onerror = () => reject(Error("Could not connect to the server."));
    });
    return new Connection(ws);
  }
  onClose(callback: () => void) {
    this.ws.addEventListener("close", callback, { once: true });
  }
  close() {
    this.ws.close();
  }
  private request(tag: string, payload: Fields, entry: Listener) {
    if (this.ws.readyState !== WebSocket.OPEN) throw Error("Disconnected from server.");
    const id = ++this.next;
    this.pending.set(id, entry);
    this.ws.send(JSON.stringify({ _tag: "Request", id, tag, payload, headers: [] }));
    return id;
  }
  call<T>(tag: string, payload: Fields): Promise<T> {
    return new Promise((resolve, reject) =>
      this.request(tag, payload, { finish: (value) => resolve(value as T), fail: reject }),
    );
  }
  subscribe<T>(
    tag: string,
    payload: Fields,
    chunk: (frames: T[]) => void,
    fail: (error: Error) => void,
  ) {
    const id = this.request(tag, payload, {
      chunk: (values) => chunk(values as T[]),
      finish: () => {},
      fail,
    });
    return () => {
      if (this.pending.delete(id) && this.ws.readyState === WebSocket.OPEN)
        this.ws.send(JSON.stringify({ _tag: "Interrupt", requestId: id }));
    };
  }
  command(threadId: string, type: string, data: Fields) {
    return this.call("orchestration.dispatchCommand", {
      type,
      threadId,
      commandId: uid(),
      ...data,
    });
  }
}
