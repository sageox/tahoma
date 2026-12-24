import { Fragment, lazy, useCallback, useEffect, useLayoutEffect, useRef, useState, type CSSProperties, type ReactNode, type RefCallback } from "react";
import { askCalls, pairAsks } from "./handoffs";
import {
  ago, api, clock, clockAt, dur, errorMessage, lightOf, lights, money,
  redirectToLoginIfOIDC, stepOf, stepsShown, toast, useGet, via, waitFor,
} from "./lib";
import { md, mdPage, mdPlain, mdSetNames } from "./markdown";
import type { SkillAction } from "./skill-editor";
import { coworkerById, coworkerName, state } from "./state";
import type {
  ChangeView, CheckBack, ConversationMeta, ConversationResponse, EventData, Handoff,
  Run, RunEventRow, StatusCardData,
} from "./types";
import { Actor, Icon, Logo, Picture, RunBadge, StatusLight, ViewBoundary } from "./ui";
import { plainTitle } from "./words";

const SkillEditor = lazy(() => import("./skill-editor"));

// A handoff (handoffs.go) is one ask_coworker delegation with where its other end is: the
// conversation of the coworker asked, or of the coworker that asked. handStates is what the
// asker's page says of each state, and the badge it says it in.

const handStates: Record<string, [string, string]> = {
  asked: ["warn", "waiting to start"],
  answering: ["run", "working"],
  delegated: ["run", "asked another coworker"],
  answered: ["ok", "answered"],
  returned: ["ok", "answered"],
  failed: ["bad", "couldn't answer"],
};

const handLive = (h: Handoff): boolean => ["asked", "answering", "delegated"].includes(h.State);
// handWhen is how long a handoff has been in its state while that can still change, else when it ended.
const handWhen = (at: number, live: boolean): string =>
  !live || ago(at) === "just now" ? ago(at) : "for " + ago(at).replace(" ago", "");

function handoffRow(h: Handoff) {
  const [cls, label] = handStates[h.State] || ["", h.State];
  const live = handLive(h);
  return <a key={"hand" + h.ID} className="handoff" href={"/conv/" + h.Conversation}>
    <span className="hwho"><Icon name="corner-down-right" /><Picture src={coworkerById(h.Coworker)?.Picture} />Asked {coworkerName(h.Coworker)}</span>
    <span className="hq">{h.Title.replace(/^from [^:]+: /, "")}</span><span className={"badge " + cls}>{label}</span>
    <time className="sub">{handWhen(h.At, live)}</time>
    <Icon name="chevron-right" />
  </a>;
}

// short is a title cut to fit a turn's heading.
const short = (s: string): string => (s.length > 60 ? s.slice(0, 58) + "…" : s);

// handWho heads a turn another coworker started: the one that asked for this conversation
// (verb "asked", then the start of the title of the conversation it asked from) or the one whose
// answer the turn brings back (verb "answered"), linked to that coworker's conversation.
function handWho(h: Handoff, verb: "asked" | "answered") {
  return <><a href={"/conv/" + h.Conversation} title={plainTitle(h.Title)}>
    <Picture src={coworkerById(h.Coworker)?.Picture} />{coworkerName(h.Coworker)} {verb}
  </a>{verb === "asked" && h.Title && " · " + short(plainTitle(h.Title))}</>;
}

interface Turn {
  run: Run;
  events: RunEventRow[];
}

interface Timeline {
  initial: ConversationResponse;
  turns: Turn[];
  hands: Handoff[];
  card: StatusCardData;
  next: string;
  earlier: () => void;
  loading: boolean;
  scroll?: "end" | number;
}

interface TimelineOptions {
  autoScroll?: boolean;
  onStreamUpdate?: (event: "status" | "runs") => void;
}

// The subscription owns the event buffer, cursors and timers. Publish a snapshot
// at most once per frame, with updates for the same run or handoff folded together.
function useTimeline(id: number, opts?: TimelineOptions) {
  const autoScroll = opts?.autoScroll ?? true;
  const onStreamUpdateRef = useRef(opts?.onStreamUpdate);
  onStreamUpdateRef.current = opts?.onStreamUpdate;
  const [view, setView] = useState<Timeline>();
  const [error, setError] = useState("");
  useEffect(() => {
    const url = "/api/conversations/" + id;
    const controller = new AbortController();
    const { signal } = controller;
    const runs = new Map<number, Run>();
    const events = new Map<number, RunEventRow[]>();
    const seen = new Set<number>();
    const hands = new Map<string, Handoff>();
    let initial: ConversationResponse;
    let card: StatusCardData;
    let next: string;
    let after: number;
    let from: number;
    let stream: EventSource | undefined;
    let loading = false;
    let frame = 0;
    let timer: ReturnType<typeof setInterval>;
    let scroll: ReturnType<typeof setTimeout>;

    function add(rs?: Run[], evs?: RunEventRow[], hs?: Handoff[]) {
      for (const r of rs || []) {
        // Stream updates omit unchanged prompts and results.
        const prev = runs.get(r.ID);
        runs.set(r.ID, prev ? { ...prev, ...r, Prompt: r.Prompt || prev.Prompt, Result: r.Result || prev.Result } : r);
      }
      for (const e of evs || []) {
        if (seen.has(e.RowID)) continue;
        seen.add(e.RowID);
        if (!events.has(e.Run)) events.set(e.Run, []);
        events.get(e.Run)!.push(e);
      }
      for (const h of hs || []) hands.set(h.Kind + h.ID, h);
    }

    function publish(previousHeight?: number) {
      if (signal.aborted) return;
      cancelAnimationFrame(frame);
      frame = 0;
      const atEnd = innerHeight + scrollY >= document.body.scrollHeight - 80;
      // A turn that continues a request after work_in belongs beside its first run.
      const turns = [...runs.values()]
        .sort((a, b) => (a.Continues || a.ID) - (b.Continues || b.ID) || a.ID - b.ID)
        .map(run => ({ run, events: [...(events.get(run.ID) || [])].sort((a, b) => a.RowID - b.RowID) }));
      setView({ initial, turns, hands: [...hands.values()], card, next, earlier, loading,
        scroll: previousHeight ?? (autoScroll && atEnd ? "end" : undefined) });
    }

    function soon() {
      if (!frame) frame = requestAnimationFrame(() => publish());
    }

    // Reopen from the oldest loaded turn after paging or returning to the tab.
    // EventSource resumes with Last-Event-ID on its own automatic reconnects.
    function listen() {
      stream?.close();
      stream = undefined;
      if (document.hidden || signal.aborted || state.leaving) return;
      const loaded = [...runs.values()];
      const known = loaded.reduce((m, r) => Math.max(m, r.ID), 0);
      const open = loaded.filter(r => r.State === "queued" || r.State === "running").map(r => r.ID).join(",");
      const es = new EventSource(url + `/stream?after=${after}&from=${from}&known=${known}${open ? "&open=" + open : ""}`);
      stream = es;
      let initialRuns = true;
      let initialStatus = true;
      function on<T>(event: string, receive: (data: T) => void) {
        es.addEventListener(event, m => {
          if (es !== stream || signal.aborted) return;
          receive(JSON.parse((m as MessageEvent).data));
          soon();
        });
      }
      on<RunEventRow>("ev", e => {
        after = Math.max(after, e.RowID);
        add([], [e]);
      });
      on<Record<string, string>>("names", mdSetNames);
      on<Run[]>("runs", rs => {
        add(rs);
        if (initialRuns) initialRuns = false;
        else onStreamUpdateRef.current?.("runs");
      });
      on<StatusCardData>("status", data => {
        card = data;
        if (initialStatus) initialStatus = false;
        else onStreamUpdateRef.current?.("status");
      });
      on<Handoff[]>("handoffs", hs => {
        hands.clear(); // a deleted coworker's handoff disappears
        add([], [], hs);
      });
      let checkingAuth = false;
      es.onerror = async () => {
        if (es !== stream || es.readyState !== EventSource.CLOSED || state.authMode !== "oidc" || state.leaving || checkingAuth) return;
        checkingAuth = true;
        try {
          const r = await fetch("/api/overview", { credentials: "same-origin", signal });
          if (es === stream && !signal.aborted && redirectToLoginIfOIDC(r)) es.close();
        } catch {
          // A dropped connection alone doesn't mean sign-in expired.
        } finally {
          checkingAuth = false;
        }
      };
    }

    async function earlier() {
      if (!next || loading) return;
      loading = true;
      setView(v => v && { ...v, loading: true, scroll: undefined });
      try {
        const p = await api<ConversationResponse>(url + "?before=" + encodeURIComponent(next), undefined, signal);
        if (signal.aborted) return;
        add(p.runs, p.events, p.handoffs);
        next = p.next;
        from = p.runs?.at(-1)?.ID || from;
        mdSetNames(p.names);
        loading = false;
        publish(document.body.scrollHeight);
        listen();
      } catch (e) {
        if (signal.aborted) return;
        loading = false;
        setView(v => v && { ...v, loading: false, scroll: undefined });
        toast(errorMessage(e));
      }
    }

    api<ConversationResponse>(url, undefined, signal).then(d => {
      if (signal.aborted) return;
      initial = card = d;
      next = d.next;
      after = d.after;
      from = d.runs?.at(-1)?.ID || 0;
      mdSetNames(d.names);
      add(d.runs, d.events, d.handoffs);
      publish();
      listen();
      document.addEventListener("visibilitychange", listen, { signal });
      timer = setInterval(soon, 30000); // relative times and expired approvals
      if (autoScroll) scroll = setTimeout(() => scrollTo(0, document.body.scrollHeight), 300);
    }).catch(e => { if (!signal.aborted) setError(errorMessage(e)); });
    return () => {
      controller.abort();
      stream?.close();
      stream = undefined;
      clearInterval(timer);
      clearTimeout(scroll);
      cancelAnimationFrame(frame);
    };
  }, [id, autoScroll]);

  useLayoutEffect(() => {
    if (view?.scroll === "end") scrollTo(0, document.body.scrollHeight);
    else if (typeof view?.scroll === "number") scrollBy(0, document.body.scrollHeight - view.scroll);
  }, [view]);
  return { view, error };
}

export interface ConversationBodyProps {
  id: number;
  autoScroll?: boolean;
  hideHeader?: boolean;
  hideStatusCard?: boolean;
  readOnly?: boolean;
  onSend?: (text: string) => Promise<void>;
  composerPlaceholder?: string;
  composerNote?: ReactNode;
  onStreamUpdate?: (event: "status" | "runs") => void;
}

export function ConversationBody({
  id,
  autoScroll = true,
  hideHeader = false,
  hideStatusCard = false,
  readOnly = false,
  onSend,
  composerPlaceholder,
  composerNote,
  onStreamUpdate,
}: ConversationBodyProps) {
  const { view, error } = useTimeline(id, { autoScroll, onStreamUpdate });
  const [skill, setSkill] = useState<SkillAction>();
  const closeSkill = useCallback(() => setSkill(undefined), []);
  const [raw, setRaw] = useState(false);
  const reply = useRef<HTMLTextAreaElement>(null);
  const [sending, setSending] = useState(false);
  // A handoff can move a tool into or out of a group. Remember the native
  // disclosure state on detach and restore it when the row mounts again.
  const expanded = useRef(new Set<string>());
  const toolRef = useCallback((element: HTMLDetailsElement | null) => {
    if (!element) return;
    const key = element.dataset.k!;
    const opened = expanded.current;
    element.open = opened.has(key);
    return () => {
      if (element.open) opened.add(key);
      else opened.delete(key);
    };
  }, []);
  if (error) return <div className="empty">{error}</div>;
  if (!view) return null;
  const { initial: d, turns, hands, card } = view;
  const cv = d.conversation;
  const name = coworkerName(cv.Coworker);
  const asker = d.handoffs?.find(h => h.Kind === "from");
  const goalOwnedStandalone = !hideHeader && !!d.goal_id;

  async function send() {
    const box = reply.current!;
    const text = box.value.trim();
    if (!text || sending || readOnly || goalOwnedStandalone) return;
    setSending(true);
    try {
      if (onSend) {
        await onSend(text);
        if (reply.current !== box) return;
        if (box.value.trim() === text) box.value = "";
      } else {
        const r = await api<{ posted?: boolean }>("/api/chat", { conversation: id, text });
        if (reply.current !== box) return;
        if (box.value.trim() === text) box.value = "";
        if (cv.Channel) toast(r.posted ? "Sent, and posted in the Slack thread." : "Sent. It couldn't be posted in the Slack thread.");
      }
    } catch (e) {
      if (reply.current === box) toast("Not sent: " + errorMessage(e), 6000);
    } finally {
      setSending(false);
    }
  }

  // Keep the shared markdown budget in newest-first order even though the
  // oldest turns go at the top. Only md and mdPlain can emit message markup.
  mdPage();
  const rows = turns.slice().reverse().map(turn => renderTurn(turn, hands, cv, raw, setSkill, toolRef)).reverse();
  mdPage(Infinity);
  return <>
    {skill && <ViewBoundary><SkillEditor action={skill} close={closeSkill} /></ViewBoundary>}
    {!hideHeader ? (
      <>
        <div className="row"><a href={"/c/" + cv.Coworker}>← {name}</a></div>
        <div className="row" style={{ marginTop: 6 }}><h1 className="grow">{plainTitle(cv.Title) || "Conversation"}</h1>
          {cv.Channel ? <span className="badge">Slack {d.channel_name || cv.Channel}</span>
            : asker ? <a className="badge" href={"/conv/" + asker.Conversation} title={plainTitle(asker.Title)}>asked by {coworkerName(asker.Coworker)}</a>
            : d.goal_id ? <a className="badge" href={"/goals/" + d.goal_id}>goal #{d.goal_id}</a>
            : <span className="badge">web</span>}
          {cv.SessionID && <span className="badge" title="harness session"><Logo name={cv.Harness} /> {cv.SessionID.slice(0, 12)}</span>}
          <label className="row" style={{ gap: 4, fontSize: 12.5, color: "var(--muted)" }}>
            <input type="checkbox" id="rawt" style={{ width: "auto" }} checked={raw} onChange={e => setRaw(e.target.checked)} /> all events
          </label>
        </div>
        {goalOwnedStandalone && (
          <div className="tile row notice busy" style={{ marginTop: 10 }}>
            <div className="grow">
              This conversation belongs to <b>Goal #{d.goal_id}</b>{d.goal_member ? ` (${d.goal_member})` : ""}.
            </div>
            <a className="btn-link" href={"/goals/" + d.goal_id}>Open goal ›</a>
          </div>
        )}
        <button id="earlier" hidden={!view.next} disabled={view.loading} onClick={view.earlier} style={{ marginTop: 14 }}>Show earlier turns</button>
      </>
    ) : (
      <div className="row goal-tl-bar">
        <button id="earlier" hidden={!view.next} disabled={view.loading} onClick={view.earlier}>Show earlier turns</button>
        <span className="grow" />
        {cv.SessionID && <span className="badge" title="harness session"><Logo name={cv.Harness} /> {cv.SessionID.slice(0, 12)}</span>}
        <label className="row" style={{ gap: 4, fontSize: 12.5, color: "var(--muted)" }}>
          <input type="checkbox" id="rawt" style={{ width: "auto" }} checked={raw} onChange={e => setRaw(e.target.checked)} /> all events
        </label>
      </div>
    )}
    <div className="timeline" id="tl">{rows}</div>
    {!hideStatusCard && (
      <>
        <div id="scard"><StatusCard d={card} name={name} reply={() => reply.current?.focus()} /></div>
        <div id="cback">{card.check_back && <CheckBackLine key={card.check_back.due_at} id={id} cb={card.check_back} />}</div>
      </>
    )}
    {goalOwnedStandalone ? (
      <div className="sub" style={{ marginTop: 14 }}>
        Direct chat is disabled for goal conversations. <a href={"/goals/" + d.goal_id}>Open Goal #{d.goal_id}</a> to send a message or decide on open requests.
      </div>
    ) : !readOnly && (
      <div className="composer">
        {composerNote ? <div className="cnote">{composerNote}</div>
          : cv.Channel && <div className="cnote">A reply goes in the Slack thread too, in {d.slack_where || "Slack"}</div>}
        <textarea id="reply" ref={reply} rows={2} placeholder={composerPlaceholder || "Reply…"}
          onKeyDown={e => { if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) void send(); }} />
        <button className="primary" id="send" disabled={sending} onClick={send}><Icon name="send" />Send</button>
      </div>
    )}
  </>;
}

export default function Conversation({ id }: { id: number }) {
  return <ConversationBody id={id} />;
}

export function renderTurn(
  { run: r, events }: Turn, hands: Handoff[], cv: ConversationMeta, raw: boolean,
  save: (action: SkillAction) => void, toolRef?: RefCallback<HTMLDetailsElement>
) {
  const name = coworkerName(cv.Coworker);
  const face = <Picture src={coworkerById(cv.Coworker)?.Picture} />;
  const asks = hands.filter(h => h.Kind === "asked" && h.Run === r.ID).sort((a, b) => a.ID - b.ID);
  const back = hands.find(h => h.Kind === "asked" && h.ReturnRun === r.ID);
  const from = hands.find(h => h.Kind === "from" && h.Run === r.ID);
  function sender() {
    if (r.Continues) return "work_in";
    if (back) return handWho(back, "answered");
    if (from) return handWho(from, "asked");
    switch (r.TriggerKind) {
      case "human": return <Actor actor={r.TriggerUser} />;
      case "cron": return "schedule";
      case "check_back": return "check-back";
      case "alert": return "alert from " + r.TriggerUser;
      case "watch": return "watched message from " + r.TriggerUser;
      case "peer": return coworkerName(r.TriggerUser);
      case "webhook": return "webhook " + r.TriggerUser;
      case "goal":
        if (!r.TriggerUser || r.TriggerUser === "goal") return "goal";
        if (r.TriggerUser.startsWith("web:") || r.TriggerUser.startsWith("dev:")) return <Actor actor={r.TriggerUser} />;
        return "goal · " + r.TriggerUser;
      default: return r.TriggerUser;
    }
  }
  const files = (r.Files || []).map(f => f.name || f.id).join(", ");
  const prompt = md(r.Prompt);
  const results: Record<string, EventData> = Object.create(null);
  const resultCounts: Record<string, number> = Object.create(null);
  const answers: Record<string, string | undefined> = Object.create(null);
  const entries = events.map(e => {
    const x = JSON.parse(e.Data) as EventData;
    if (x.kind === "tool_result" && x.tool_id) {
      results[x.tool_id] = x;
      resultCounts[x.tool_id] = (resultCounts[x.tool_id] || 0) + 1;
    }
    if (x.approval) answers[x.approval] = x.text;
    return { e, row: e.RowID, x };
  });
  const calls = entries.filter(c => c.x.kind === "tool_call");
  const paired = pairAsks(askCalls(calls, results, resultCounts), asks);
  const rowed = new Set(paired.values());
  const rows: ReactNode[] = [];
  let attempt: number | null = null;
  let lastText = "";
  let steps: typeof calls = [];
  function flush() {
    if (steps.length) rows.push(toolSteps(steps, results, r.State === "running", toolRef));
    steps = [];
  }
  for (const { e, row, x } of entries) {
    if (e.Attempt > 0 && attempt !== null && e.Attempt !== attempt) {
      flush();
      rows.push(<div key={"attempt" + row} className="status">— attempt {e.Attempt} —</div>);
    }
    if (e.Attempt > 0) attempt = e.Attempt;
    if (raw) rows.push(rawEvent(e, x));
    // Keep the approval's local draft when the reader switches to all events.
    if (x.kind === "approval") {
      flush();
      rows.push(<Approval key={row} x={x} answer={x.id ? answers[x.id] : undefined} raw={raw} />);
      continue;
    }
    if (raw) continue;
    if (x.kind === "tool_call") {
      const hand = paired.get(row);
      if (hand) {
        flush();
        rows.push(handoffRow(hand));
      } else steps.push({ e, row, x });
      continue;
    }
    if (x.kind === "tool_result" || x.kind === "result" || x.approval ||
        (x.kind === "text" && (!x.text || (r.Quiet && x.text.trim() === "NO_REPLY"))) ||
        (x.quiet && (x.kind === "status" || e.Kind === "status"))) continue;
    flush();
    if (x.kind === "text") {
      lastText = x.text || "";
      rows.push(<div key={row} className="msg"><div className="who">{face}{name}</div>
        <div dangerouslySetInnerHTML={{ __html: md(x.text) }} /></div>);
    } else if (x.kind === "status" || e.Kind === "status") {
      rows.push(<div key={row} className="status" dangerouslySetInnerHTML={{ __html: mdPlain(x.text, x.link) }} />);
    } else if (x.kind === "error") {
      rows.push(<div key={row} className="msg" style={{ borderColor: "var(--bad)" }}><div className="who">error</div>
        <div dangerouslySetInnerHTML={{ __html: mdPlain(x.text, x.link) }} /></div>);
    }
  }
  flush();
  const quiet = r.Quiet && r.Result?.trim() === "NO_REPLY";
  const succeeded = !raw && r.State === "succeeded";
  return <Fragment key={r.ID}>
    <div className="msg user"><div className="who">{sender()} · turn {r.ID}</div>
      <div dangerouslySetInnerHTML={{ __html: prompt }} />
      {files && <div className="sub">attached: {files}</div>}
    </div>
    {rows}
    {!raw && asks.filter(h => !rowed.has(h)).map(handoffRow)}
    {succeeded && (quiet
      ? <div className="status">{name} had nothing to add, so nothing was posted.</div>
      : r.Result && r.Result.trim() !== lastText.trim() && <div className="msg" style={{ borderColor: "var(--ok)" }}>
          <div className="who">{face}{name} · final answer</div>
          <div dangerouslySetInnerHTML={{ __html: md(r.Result) }} />
        </div>)}
    {!raw && r.State === "failed" && <div className="msg" style={{ borderColor: "var(--bad)" }}>
      <div className="who">failed</div><div dangerouslySetInnerHTML={{ __html: mdPlain(r.Error) }} />
    </div>}
    <div className="runfoot">
      <RunBadge state={r.State} />
      <span>r{r.Revision}</span><span>attempt {r.Attempts}</span>
      {!!r.StartedAt && <span>{dur(r.StartedAt, r.EndedAt || null)}</span>}
      {!!r.CostUSD && <span>{money(r.CostUSD)}</span>}
      {!!r.TokensIn && <span>{r.TokensIn.toLocaleString()} in / {(r.TokensOut || 0).toLocaleString()} out</span>}
      {r.SandboxID && <span>{r.SandboxID}</span>}
      {r.Flagged && <span className="badge bad">credential flagged: {r.Flagged}</span>}
      {succeeded && !r.Flagged && r.Result?.trim() && !quiet &&
        <button className="btn-subtle" data-skill-run={r.ID} onClick={() => save({ kind: "answer", answer: r.Result!, conversation: cv })}>
          <Icon name="save" />Save as skill
        </button>}
      {(r.State === "running" || r.State === "queued") &&
        <button data-cancel-run={r.ID} onClick={() => void cancelRun(r.ID)}><Icon name="x" />Cancel</button>}
    </div>
  </Fragment>;
}

// rawEvent shows one stored event as a row: number, kind, a readable summary and
// time; opening it lists every field, with JSON input formatted and text unescaped.
function rawEvent(e: RunEventRow, x: EventData) {
  // A text event with only a session id is the harness announcing its session.
  const kind = x.kind === "text" && !x.text && x.session_id ? "session" : x.kind || e.Kind;
  const line = (s: unknown) => String(s || "").replace(/\s+/g, " ").trim();
  const summary =
    kind === "tool_call"
      ? `${x.tool || "tool"} ${line(x.input)}`
      : kind === "tool_result"
        ? (x.is_error ? "error: " : "") + (line(x.text) || "(no output)")
        : kind === "result"
          ? `${money(x.cost_usd)} · ${(x.tokens_in || 0).toLocaleString()} in / ${(x.tokens_out || 0).toLocaleString()} out`
          : line(x.text) || x.session_id || "";
  const fields = Object.entries(x)
    .filter(([k]) => k !== "kind")
    .map(([k, v]) => {
      const s = k === "input" ? pretty(String(v ?? "")) : typeof v === "string" ? v : JSON.stringify(v);
      return <Fragment key={k}><dt>{k}</dt><dd>{s.length > 80 || s.includes("\n") ? <pre>{s}</pre> : <code>{s}</code>}</dd></Fragment>;
    });
  const at = e.At ? new Date(e.At).toLocaleTimeString() : "";
  return <details key={"raw" + e.RowID} className={"tool ev " + (x.is_error ? "err" : "")}>
    <summary><span className="seq">#{e.Seq}</span><span className={"kind k-" + kind}>{kind.replace("_", " ")}</span>
      <span className="prev">{summary.slice(0, 220)}</span><span className="at">{at}</span>
    </summary>
    <div className="body"><dl>{fields}</dl></div>
  </details>;
}

const TOOL_STATE_LABELS: Record<string, string> = {
  ok: "done",
  err: "error",
  run: "running",
  cut: "no result",
};

// Group consecutive calls, keeping the reader's open details keyed by Tahoma's
// row IDs. A harness may reuse tool IDs, including within a single turn.
function toolSteps(
  steps: Array<{ row: number; x: EventData }>,
  results: Record<string, EventData | undefined>,
  running: boolean,
  toolRef?: RefCallback<HTMLDetailsElement>
) {
  function row({ row, x }: typeof steps[number]) {
    const res = x.tool_id ? results[x.tool_id] : undefined;
    const [tool, server] = toolParts(x.tool);
    const st = res ? (res.is_error ? "err" : "ok") : running ? "run" : "cut";
    return <details key={row} className={"tool q " + st} ref={toolRef} data-k={"t" + row}>
      <summary><Icon name="chevron-right" className="icon tchev" />
        <span className="tdot" role="img" aria-label={TOOL_STATE_LABELS[st]} />
        <span className="name">{tool}</span>{server && <span className="srv">{server}</span>}
        <span className="prev">{toolPreview(x.tool, x.input)}</span>
        {st === "err" ? <span className="terr">error</span> : st === "cut" && <span className="tcut">no result</span>}
      </summary>
      <div className="body"><div className="sub">input</div><pre>{pretty(x.input)}</pre>
        {res && <><div className="sub">result</div><pre>{res.text || ""}</pre></>}
      </div>
    </details>;
  }
  if (steps.length === 1) return row(steps[0]);
  const open = running && steps.find(({ x }) => !(x.tool_id && results[x.tool_id]));
  const shown = (open || steps[steps.length - 1]).x;
  const [tool] = toolParts(shown.tool);
  const errs = steps.filter(({ x }) => x.tool_id && results[x.tool_id]?.is_error).length;
  return <details key={"group" + steps[0].row} className={"steps" + (open ? " run" : "")}
    ref={toolRef} data-k={"g" + steps[0].row}>
    <summary><Icon name="chevron-right" className="icon tchev" /><span className="tdot" aria-hidden="true" />
      <span className="n">{steps.length} steps</span>{!!errs && <span className="terr">{errs} failed</span>}
      <span className="prev">{open ? "now: " : "last: "}{tool} {toolPreview(shown.tool, shown.input)}</span>
    </summary>
    <div className="stepsbody">{steps.map(row)}</div>
  </details>;
}

// toolParts is a tool's name as a person reads it, with the MCP server it came from apart:
// mcp__tahoma__set_status is ["set_status", "tahoma"].
function toolParts(t?: string): [string, string] {
  const s = String(t || "");
  const i = s.startsWith("mcp__") ? s.indexOf("__", 6) : -1; // a server's name is one character or more
  return i > 0 && i + 2 < s.length ? [s.slice(i + 2), s.slice(5, i)] : [s || "tool", ""];
}

// toolPreview is the part of a tool's input that says what the call does: a shell command, a
// file, an address, a search, a headline; else the first text in it, else the input itself.
function toolPreview(_tool?: string, input?: string): string {
  let x: unknown;
  try {
    x = JSON.parse(input || "");
  } catch {
    return String(input || "").slice(0, 200);
  }
  if (!x || typeof x !== "object") return String(input || "").slice(0, 200);
  const rec = x as Record<string, unknown>;
  const keys = [
    "command",
    "file_path",
    "path",
    "notebook_path",
    "url",
    "query",
    "pattern",
    "headline",
    "description",
    "prompt",
    "text",
    "name",
  ];
  const v =
    keys.map((k) => rec[k]).find((val) => typeof val === "string" && val.trim()) ??
    Object.values(rec).find((val) => typeof val === "string" && val.trim());
  const s = typeof v === "string" ? v : String(input ?? ""); // not x again: stringify can throw on deep input
  return s.replace(/\s+/g, " ").trim().slice(0, 200);
}

function pretty(s?: string): string {
  try {
    return JSON.stringify(JSON.parse(s || ""), null, 2);
  } catch {
    return s || "";
  }
}

async function cancelRun(id: number) {
  const n = state.navs;
  try {
    await api(`/api/runs/${id}/cancel`, {});
    if (state.navs === n) toast("Cancelling run " + id);
  } catch (e) {
    if (state.navs === n) toast(errorMessage(e));
  }
}

function Approval({ x, answer, raw }: { x: EventData; answer?: string; raw: boolean }) {
  const [busy, setBusy] = useState(false);
  const draft = useRef("");
  const input = useRef<HTMLInputElement>(null);
  const exp = Number(x.expires_at || 0);
  const open = answer === undefined && exp * 1000 > Date.now();
  useLayoutEffect(() => {
    if (!open) draft.current = "";
    if (input.current) input.current.value = draft.current;
  }, [open, raw]);

  async function respond(yes: boolean) {
    if (!x.id || busy || !open) return;
    const n = state.navs;
    setBusy(true);
    try {
      const r = await api<{ message: string }>("/api/approvals/" + encodeURIComponent(x.id), {
        Yes: yes, Value: yes && x.secret ? input.current?.value : undefined,
      });
      draft.current = "";
      if (input.current) input.current.value = "";
      if (state.navs === n) toast(r.message);
      // The answer comes back on the stream. Keep both buttons disabled until then.
    } catch (e) {
      setBusy(false);
      if (state.navs === n) toast(errorMessage(e));
    }
  }

  if (raw) return null;
  const no = <button type="button" disabled={busy} onClick={() => void respond(false)}>{x.no}</button>;
  return <div className={"approval" + (open ? "" : " done")}>
    <b>{x.title}</b><div className="q">{x.text}</div>
    {open && x.change && x.id && <Change id={x.id} />}
    {answer !== undefined ? <div className="sub">{answer}</div>
      : !open ? <div className="sub">Expired: nothing was done.</div>
      : x.asker !== state.meActor ? <div className="sub">Waiting on <Actor actor={x.asker} />.</div>
      : x.secret ? <form className="row" onSubmit={e => { e.preventDefault(); void respond(true); }}>
          <input type="password" autoComplete="off" required data-id={x.id} aria-label={x.title}
            placeholder="Paste it here" ref={input} onChange={e => { draft.current = e.target.value; }} />
          <button className={x.style} disabled={busy}>{x.yes}</button>{no}
        </form>
      : <div className="row">
          <button className={x.style} disabled={busy} onClick={() => void respond(true)}>{x.yes}</button>{no}
        </div>}
  </div>;
}

// Show the whole change beside Confirm. Keep values as text, including file contents.
function Change({ id }: { id: string }) {
  const [retry, setRetry] = useState(0);
  const { data, error } = useGet<ChangeView>("/api/approvals/" + encodeURIComponent(id), retry);
  return <details open>
    <summary>The whole change</summary>
    <div className="chg" data-id={id}>
      {error ? <div className="sub">{error} <button onClick={() => setRetry(retry + 1)}>Retry</button></div>
        : !data ? "Loading…" : <>
          {data.stale && <div className="sub">{data.stale}</div>}
          <table><tbody>{data.changes?.map((c, i) =>
            <tr key={i}><th>{c.Field}</th><td>
              {c.Old && <><pre>{c.Old}</pre><div className="sub">↓</div></>}<pre>{c.New}</pre>
            </td></tr>
          )}</tbody></table>
        </>}
    </div>
  </details>;
}

function CheckBackLine({ id, cb }: { id: number; cb: CheckBack }) {
  const [cancelled, setCancelled] = useState(false);
  const [busy, setBusy] = useState(false);
  if (cancelled) return null;
  const at = new Date(cb.due_at * 1000);
  const today = at.toDateString() === new Date().toDateString();
  const when = at.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" }) +
    (today ? "" : " " + at.toLocaleDateString([], { weekday: "short" }));
  async function cancel() {
    const n = state.navs;
    setBusy(true);
    try {
      await api(`/api/conversations/${id}/check-back/cancel`, {});
      setCancelled(true);
      if (n === state.navs) toast("Check-back cancelled");
    } catch (e) {
      setBusy(false);
      if (n === state.navs) toast("Not cancelled: " + errorMessage(e), 6000);
    }
  }
  return <div className="cback"><Icon name="history" />
    <span className="grow"><b>Checking back at {when}</b>, until {cb.until}<span className="sub">{cb.note}</span></span>
    <button id="cbcancel" disabled={busy} onClick={cancel}><Icon name="x" />Cancel</button>
  </div>;
}

function StatusCard({ d, name, reply }: { d: StatusCardData; name: string; reply: () => void }) {
  const [shown, setShown] = useState(stepsShown);
  const st = d.status;
  const a = d.status_answer;
  const since = d.status_since || d.status_at || 0;
  // A minute's slack for the card that followed an answer.
  const after = !st && d.status_last ? d.status_last.at : since;
  const answered = a && a.at + 60 >= after && <div className="kq">
    <Icon name="circle-check" />
    <span>Nobody is needed now. {a.name
      ? `${a.name} answered ${via(a.via)} ${clockAt(a.at)}, after ${waitFor(Math.max(60, a.at - a.since))}.`
      : `It needed ${a.needs.replace(/[.\s]+$/, "")}, until ${clockAt(a.at)}.`}</span>
  </div>;
  if (!st) {
    const last = d.status_last;
    return last && <div className="ka full gone l-done">
      <div className="km"><Icon name="circle-check" /><span className="st">Done</span>
        <span>· {name || "The coworker"} cleared its card {clockAt(last.at)}</span>
      </div>
      <div className="ks">Last said: {last.headline}</div>{answered}
    </div>;
  }
  const light = lightOf(st);
  const step = stepOf(st.stops);
  const x = d.status_reply;
  function toggle() {
    setShown(!shown);
    try {
      localStorage.setItem("card.steps", shown ? "hidden" : "shown");
    } catch {
      // Storage disabled.
    }
  }
  return <div className={"ka full l-" + light}>
    <div className="km">
      <StatusLight light={light} />
      <span className="st">{lights[light]}{light !== "moving" && " " + waitFor(Date.now() / 1000 - since)}</span>
      {light === "moving" && <span>· updated {ago(d.status_at)}</span>}
      {step && <span>· step {step.progress}</span>}
      <span className="r">
        <span>since {clock(since)}</span>
        {step && <><span>·</span><button className="lnk" type="button" onClick={toggle}>{shown ? "Hide steps" : "Show steps"}</button></>}
      </span>
    </div>
    <div className="kl">{st.needs || st.headline}</div>
    {st.needs && st.headline && <div className="ks">{st.headline}</div>}
    {!!st.stops?.length && <ol className="stops" hidden={!shown} style={{ "--stops": st.stops.length } as CSSProperties}>
      {st.stops.map((p, i) => {
        const status = ["done", "now", "next"].includes(p.state) ? p.state : "next";
        return <li key={i} className={"is-" + status} aria-current={status === "now" ? "step" : undefined}>
          <span className="pip" role="img" aria-label={status} /><span className="stitle">{p.title}</span>
          {p.sub && <span className="ssub">{p.sub}</span>}
        </li>;
      })}
    </ol>}
    {!st.needs ? answered : x && <div className="kq rep"><Icon name="message-square" />
      <span>{x.name} replied {via(x.via)} {clockAt(x.at)} · still waiting</span></div>}
    {(st.next || st.who) && <div className="kn"><span className="slabel">Next</span><span>{st.next}</span>
      {st.who && <span className="swho">{st.who}</span>}</div>}
    {st.needs && <div className="kact"><button className="primary" type="button" onClick={reply}>Reply</button></div>}
  </div>;
}
