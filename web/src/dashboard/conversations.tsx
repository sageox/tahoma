import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { ago, api, BADGE_CLASSES, errorMessage, lightOf, lights, money, toast } from "./lib";
import { go } from "./nav";
import { Records } from "./records";
import type { ConversationListItem, PagedResponse } from "./types";
import { Icon } from "./ui";
import { plainTitle } from "./words";

export default function Conversations({ id, name, base }: { id: string; name: string; base: string }) {
  const first = useRef<HTMLTextAreaElement>(null);
  const [sending, setSending] = useState(false);
  // Visiting a conversation and going Back restores both the search and the
  // current page without refetching every preceding page.
  const [request, setRequest] = useState(() => ({
    q: String(history.state?.q || ""), cursors: (history.state?.cursors || [""]) as string[], delay: 0,
  }));
  const [page, setPage] = useState<Required<PagedResponse<ConversationListItem>>>();
  const [busy, setBusy] = useState(true);
  const [error, setError] = useState("");
  const { q, cursors } = request;
  const index = cursors.length;

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    setBusy(true);
    setError("");
    const timer = setTimeout(async () => {
      const params = new URLSearchParams({ q, before: cursors.at(-1)!, limit: "10" });
      try {
        const result = await api<PagedResponse<ConversationListItem>>(`${base}/conversations?${params}`, undefined, signal);
        if (signal.aborted) return;
        history.replaceState({ q, cursors }, "");
        setPage({ rows: result.rows || [], next: result.next });
      } catch (e) {
        if (!signal.aborted) setError(errorMessage(e));
      } finally {
        if (!signal.aborted) setBusy(false);
      }
    }, request.delay);
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  }, [base, request]);

  useLayoutEffect(() => {
    const tab = first.current?.closest("#tab");
    if (page && tab && tab.getBoundingClientRect().top < 0) tab.scrollIntoView();
  }, [page]);

  async function start() {
    const text = first.current?.value.trim();
    if (!text || sending) return;
    setSending(true);
    try {
      const r = await api<{ conversation: number }>("/api/chat", { coworker: id, text });
      if (first.current) go("/conv/" + r.conversation);
    } catch (e) {
      if (first.current) toast(errorMessage(e));
    } finally {
      setSending(false);
    }
  }

  const empty = index > 1 ? "No conversations left on this page."
    : q ? `No conversation title has “${q}”.`
    : `No conversations yet. Mention ${name} in Slack or start one above.`;
  return <>
    <div className="composer" style={{ position: "static", paddingTop: 0 }}>
      <textarea id="first" rows={2} ref={first} placeholder={`Start a conversation with ${name}…`}
        onKeyDown={e => {
          if ((e.metaKey || e.ctrlKey) && e.key === "Enter") { e.preventDefault(); void start(); }
        }} />
      <button className="primary" onClick={start} disabled={sending}><Icon name="send" />Send</button>
    </div>
    <div className="filters" id="conv-filters">
      <input id="cq" placeholder="Search conversation titles…" aria-label="Search conversation titles"
        value={q} onChange={e => setRequest({ q: e.target.value, cursors: [""], delay: 250 })} />
      <div id="conv-pages" hidden={!!error || (index === 1 && !page?.next)}>
        <div className="row" role="group" aria-label="Conversation pages">
          <button id="conv-prev" disabled={busy || index === 1}
            onClick={() => setRequest({ q, cursors: cursors.slice(0, -1), delay: 0 })}>Previous</button>
          <span className="sub" role="status">Page {index}</span>
          <button id="conv-next" disabled={busy || !page?.next}
            onClick={() => setRequest({ q, cursors: [...cursors, page!.next], delay: 0 })}>Next</button>
        </div>
      </div>
    </div>
    {error ? <div id="convs"><div className="empty">{error} <button onClick={() => setRequest({ q, cursors, delay: 0 })}>Retry</button></div></div>
      : <Records id="convs" label="Conversations" empty={empty} page={page}>
        <tr><th>Conversation</th><th>Where</th><th className="num">Turns</th><th className="num">Cost</th><th>Last</th><th>Updated</th></tr>
        {page?.rows?.map(v => {
          const light = lightOf(v.Status);
          return <tr key={v.ID} className="click" onClick={() => go("/conv/" + v.ID)}>
            <td className="full">{plainTitle(v.Title) || "(untitled)"}
              <div data-status={v.ID}>{v.Status && <span className="sline">
                <span className={"light l-" + light} role="img" aria-label={lights[light]} title={lights[light]} />
                <span>{v.Status.headline}</span>
              </span>}</div>
            </td>
            <td><span className="badge">{v.Channel ? "Slack " + (v.ChannelName || v.Channel) : "web"}</span></td>
            <td className="num">{v.Runs}</td>
            <td className="num">{money(v.Cost)}</td>
            <td>{v.LastState && <span className={"badge " + (BADGE_CLASSES[v.LastState] || "")}>{v.LastState}</span>}</td>
            <td className="sub">{ago(v.Updated)}</td>
          </tr>;
        })}
      </Records>}
  </>;
}
