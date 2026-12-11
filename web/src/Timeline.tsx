import { memo, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { Terminal, ShieldCheck, MessageCircleQuestion } from "lucide-react";
import { Button } from "./upstream/components/ui/button";
import { WorkLogButton, WorkLogDetails, WorkLogRow } from "./upstream/components/chat/WorkLog";
import DOMPurify from "dompurify";
import { marked } from "marked";
import {
  type Connection,
  type Fields,
  type Item,
  type Projection,
  type RuntimeRequest,
} from "./protocol";

const Markdown = memo(function Markdown({ text }: { text: string }) {
  const html = useMemo(
    () =>
      DOMPurify.sanitize(marked.parse(text, { async: false }), {
        ALLOWED_TAGS: [
          "p",
          "br",
          "ul",
          "ol",
          "li",
          "pre",
          "code",
          "strong",
          "em",
          "del",
          "blockquote",
          "a",
          "h1",
          "h2",
          "h3",
          "h4",
          "h5",
          "h6",
          "table",
          "thead",
          "tbody",
          "tr",
          "th",
          "td",
          "hr",
        ],
        ALLOWED_ATTR: ["href", "title", "start"],
      }),
    [text],
  );
  return (
    <div
      className="chat-markdown w-full min-w-0 text-sm leading-relaxed wrap-anywhere text-foreground/90"
      dangerouslySetInnerHTML={{ __html: html }}
    />
  );
});
function display(v: unknown) {
  return typeof v === "string" ? v : v == null ? "" : JSON.stringify(v, null, 2);
}
function Tool({ item, client }: { item: Item; client: Connection | null }) {
  const [open, setOpen] = useState(false),
    [detail, setDetail] = useState<Item | null>(null),
    [error, report] = useState("");
  useEffect(() => {
    if (!open || !client) return;
    let live = true;
    report("");
    client
      .call<{ item: Item | null }>("orchestration.getTurnItem", {
        threadId: item.threadId,
        itemId: item.id,
      })
      .then(
        (v) => {
          if (live) setDetail(v.item);
        },
        (e) => {
          if (live) report(e.message);
        },
      );
    return () => {
      live = false;
    };
  }, [open, client, item.id, item.threadId, item.status]);
  const active = detail?.updatedAt === item.updatedAt ? detail : item;
  const body = [
    active.failure?.message,
    active.prompt,
    active.command,
    active.input,
    active.text,
    active.markdown,
    active.diffStr,
    active.output,
    active.result,
  ]
    .map(display)
    .filter(Boolean)
    .join("\n");
  return (
    <section>
      <WorkLogButton
        icon={<Terminal className="size-4" />}
        label={item.title || item.command || item.type.replaceAll("_", " ")}
        trailing={<small className="text-xs text-muted-foreground">{item.status}</small>}
        aria-expanded={open}
        onClick={() => setOpen(!open)}
      />
      {open && (
        <WorkLogDetails>
          <pre className="font-mono text-xs whitespace-pre-wrap">
            {body || error || "No additional output."}
          </pre>
        </WorkLogDetails>
      )}
    </section>
  );
}
function Request({
  item,
  request,
  client,
  enabled,
}: {
  item: Item;
  request?: RuntimeRequest;
  client: Connection | null;
  enabled: boolean;
}) {
  const [answers, setAnswers] = useState<Record<string, string>>({}),
    [busy, setBusy] = useState(false),
    [error, report] = useState("");
  const pending = request?.status === "pending",
    questions = item.questions ?? [],
    isQuestion = item.type === "user_input_request";
  async function respond(fields: Fields) {
    if (!client || !enabled || !pending || busy) return;
    setBusy(true);
    report("");
    try {
      await client.command(item.threadId, "runtime-request.respond", {
        requestId: item.requestId,
        ...fields,
      });
    } catch (e) {
      report((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  return (
    <WorkLogRow
      role="group"
      wrapLabel
      icon={
        isQuestion ? (
          <MessageCircleQuestion className="size-4" />
        ) : (
          <ShieldCheck className="size-4" />
        )
      }
      label={item.command || item.title || (isQuestion ? "Agent question" : "Approval request")}
    >
      <div className="ms-7.5 flex min-w-0 flex-col gap-1 pb-1 text-xs text-muted-foreground">
        {item.reason && <p>{item.reason}</p>}
        {item.prompt && <pre>{item.prompt}</pre>}
        {isQuestion
          ? questions.map((q) => (
              <section className="question" key={q.id}>
                <strong>{q.question}</strong>
                {pending && (
                  <>
                    {q.options?.length ? (
                      <span className="choices">
                        {q.options.map((o) => (
                          <button
                            type="button"
                            disabled={!enabled || busy}
                            aria-pressed={answers[q.id] === o.label}
                            title={o.description}
                            key={o.label}
                            onClick={() => setAnswers({ ...answers, [q.id]: o.label })}
                          >
                            {o.label}
                          </button>
                        ))}
                      </span>
                    ) : null}
                    <input
                      aria-label={q.question}
                      value={answers[q.id] ?? ""}
                      onChange={(e) => setAnswers({ ...answers, [q.id]: e.target.value })}
                      placeholder="Your answer"
                      disabled={!enabled || busy}
                    />
                  </>
                )}
              </section>
            ))
          : null}
        {pending && (
          <div className="flex flex-wrap items-center gap-2">
            <span className="inline-flex items-center gap-1 text-warning">
              {isQuestion ? "Waiting for input" : "Waiting for approval"}
            </span>
            {isQuestion ? (
              <Button
                size="sm-multiline"
                disabled={
                  !enabled ||
                  busy ||
                  !questions.length ||
                  questions.some((q) => !answers[q.id]?.trim())
                }
                onClick={() => respond({ answers })}
              >
                Send answer
              </Button>
            ) : (
              (item.options?.length
                ? item.options
                : [
                    { decision: "decline", label: "Decline" },
                    { decision: "accept", label: "Approve" },
                  ]
              ).map((o) => (
                <Button
                  size="sm-multiline"
                  variant={o.decision === "accept" ? "default" : "outline"}
                  disabled={!enabled || busy}
                  key={o.decision}
                  onClick={() => respond({ decision: o.decision })}
                >
                  {o.label}
                </Button>
              ))
            )}
          </div>
        )}
        {!pending && <span>{request?.status || item.status}</span>}
        {error && <p role="alert">{error}</p>}
      </div>
    </WorkLogRow>
  );
}
export function Timeline({
  p,
  client,
  enabled,
  earlier,
}: {
  p: Projection;
  client: Connection | null;
  enabled: boolean;
  earlier: (cursor: string) => Promise<void>;
}) {
  const box = useRef<HTMLDivElement>(null),
    follow = useRef(true);
  useEffect(() => {
    if (follow.current && box.current) box.current.scrollTop = box.current.scrollHeight;
  }, [p]);
  const [loading, setLoading] = useState(false),
    [error, report] = useState("");
  const heightBefore = useRef(0);
  useLayoutEffect(() => {
    if (heightBefore.current && box.current) {
      box.current.scrollTop += box.current.scrollHeight - heightBefore.current;
      heightBefore.current = 0;
    }
  }, [p.historyCursor]);
  async function load() {
    if (!p.historyCursor || loading) return;
    setLoading(true);
    report("");
    follow.current = false;
    heightBefore.current = box.current?.scrollHeight ?? 0;
    try {
      await earlier(p.historyCursor);
    } catch (e) {
      heightBefore.current = 0;
      report((e as Error).message);
    } finally {
      setLoading(false);
    }
  }
  const msgs = new Map(p.messages.map((m) => [m.id, m]));
  const represented = new Set(p.turnItems.map((i) => i.messageId));
  const rows: Item[] = [
    ...p.turnItems,
    ...p.messages
      .filter((m) => !represented.has(m.id))
      .map((m) => ({
        id: m.id,
        threadId: p.thread.id,
        type: m.role + "_message",
        messageId: m.id,
        status: "",
        updatedAt: m.createdAt,
        startedAt: m.createdAt,
      })),
  ];
  return (
    <div
      className="scroll"
      ref={box}
      onScroll={() => {
        const v = box.current!;
        follow.current = v.scrollHeight - v.scrollTop - v.clientHeight < 90;
      }}
    >
      <div className="transcript">
        {p.historyCursor && (
          <button className="older" disabled={loading || !client} onClick={load}>
            Load earlier messages
          </button>
        )}
        {error && <p role="alert">{error}</p>}
        {rows.map((i) => {
          if (i.type === "user_message" || i.type === "assistant_message") {
            const msg = msgs.get(i.messageId ?? ""),
              text = msg?.text || i.text || "",
              user = i.type === "user_message";
            if (!text) return null;
            return (
              <article
                className={user ? "group @container flex flex-col items-end gap-1" : "min-w-0"}
                key={i.id}
              >
                <h3 className="sr-only">{user ? "You" : "Assistant"}</h3>
                {user ? (
                  <div className="user-text relative min-w-0 max-w-[80%] rounded-2xl bg-message p-3 text-sm text-message-foreground whitespace-pre-wrap wrap-anywhere">
                    {text}
                  </div>
                ) : (
                  <Markdown text={text} />
                )}
              </article>
            );
          }
          if (i.type === "approval_request" || i.type === "user_input_request")
            return (
              <Request
                key={i.id}
                item={i}
                request={p.runtimeRequests.find((r) => r.id === i.requestId)}
                client={client}
                enabled={enabled}
              />
            );
          return <Tool key={i.id} item={i} client={client} />;
        })}
      </div>
    </div>
  );
}
