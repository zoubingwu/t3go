import { useEffect, useState } from "react";
import { Connection, post } from "./protocol";
type Session = { authenticated: boolean; permissions?: string[] };
const token = new URLSearchParams(location.hash.slice(1)).get("token");
if (token) history.replaceState(null, "", location.pathname + location.search);
export function useSession() {
  const [client, setClient] = useState<Connection | null>(null),
    [permissions, allow] = useState<string[]>([]);
  const [phase, setPhase] = useState<"connecting" | "pair" | "online">("connecting"),
    [error, report] = useState("");
  const [attempt, bump] = useState(0);
  useEffect(() => {
    let disposed = false,
      current: Connection | null = null,
      timer: ReturnType<typeof setTimeout>,
      delay = 500;
    async function connect() {
      try {
        const session: Session = await fetch("/api/auth/session", { cache: "no-store" }).then((r) =>
          r.json(),
        );
        if (disposed) return;
        if (!session.authenticated) {
          setPhase("pair");
          return;
        }
        const connected = await Connection.open();
        if (disposed) {
          connected.close();
          return;
        }
        current = connected;
        delay = 500;
        setClient(current);
        allow(session.permissions ?? []);
        setPhase("online");
        report("");
        connected.onClose(() => {
          if (!disposed) {
            setClient(null);
            setPhase("connecting");
            timer = setTimeout(connect, delay);
          }
        });
      } catch (e) {
        if (!disposed) {
          setPhase("connecting");
          report((e as Error).message);
          timer = setTimeout(connect, delay);
          delay = Math.min(delay * 2, 10000);
        }
      }
    }
    async function start() {
      if (token && !attempt) {
        try {
          await post("/api/auth/browser-session", { credential: token });
        } catch (e) {
          if (!disposed) report((e as Error).message);
        }
      }
      if (!disposed) await connect();
    }
    void start();
    return () => {
      disposed = true;
      clearTimeout(timer);
      current?.close();
    };
  }, [attempt]);
  async function pair(value: string) {
    let credential = value.trim();
    if (credential.includes("#"))
      credential = new URLSearchParams(credential.split("#")[1]).get("token") || "";
    await post("/api/auth/browser-session", { credential });
    history.replaceState(null, "", "/");
    report("");
    setPhase("connecting");
    bump((x) => x + 1);
  }
  return { client, phase, permissions, error, pair };
}
