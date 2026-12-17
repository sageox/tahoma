import { Fragment, lazy, Suspense, useEffect, useLayoutEffect, useRef, useState, type CSSProperties, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { api, BADGE_CLASSES, errorMessage, money, span } from "./lib";
import { go } from "./nav";
import { coworkerById, state } from "./state";
import type { AnalyticsDetail, AnalyticsResponse, AnalyticsSummaryRow } from "./types";
import { CoworkerSelect, Dialog, Icon, Picture } from "./ui";
import { plainTitle } from "./words";

const Network = lazy(() => import("./network"));

const ranges: Record<string, string> = {
  "24h": "24 hours",
  "7d": "7 days",
  "30d": "30 days",
  "90d": "90 days",
};

// What started a turn (runs.trigger_kind), as the page names it.
const triggerNames: Record<string, string> = {
  human: "People",
  cron: "Schedules",
  peer: "Other coworkers",
  watch: "Watched channels",
  bot: "Other apps",
  alert: "Alerts",
  webhook: "Webhooks",
};

const num = (n?: number | null): string => (n || 0).toLocaleString();
const plural = (n: number, one: string, many: string): string => num(n) + " " + (n === 1 ? one : many);
const pct = (x?: number | null): string => (x == null ? "–" : (x * 100).toFixed(1) + "%");
const cwName = (id: string): string => coworkerById(id)?.Name || id;

function who(id: string) {
  const c = coworkerById(id);
  return <span className="named"><Picture src={c?.Picture} />{c?.Name ?? id}</span>;
}

// A tool's name with its MCP server's prefix as a label: Claude Code's mcp__linear__get_issue
// and Codex's linear.get_issue are both "linear · get_issue".
const toolName = (t: unknown): string =>
  String(t ?? "?")
    .replace(/^mcp__(.+?)__/, "$1 · ")
    .replace(/^([\w-]+)\.(?=\w)/, "$1 · ");

function Tooltip() {
  const [target, setTarget] = useState<HTMLElement | null>(null);
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    function show(e: Event) {
      setTarget((e.target as Element)?.closest<HTMLElement>("[data-tip]") ?? null);
    }
    addEventListener("pointerover", show, { signal });
    addEventListener("focusin", show, { signal });
    addEventListener("scroll", () => setTarget(null), { passive: true, signal });
    return () => controller.abort();
  }, []);
  useLayoutEffect(() => {
    if (!target) return;
    const tip = ref.current!;
    const r = target.getBoundingClientRect();
    const w = tip.offsetWidth;
    const h = tip.offsetHeight;
    tip.style.left = Math.max(8, Math.min(innerWidth - w - 8, r.left + r.width / 2 - w / 2)) + "px";
    tip.style.top = (r.top > h + 14 ? r.top - h - 6 : r.bottom + 6) + "px";
  }, [target]);
  return target && createPortal(<div className="tip" ref={ref}>{target.dataset.tip}</div>, document.body);
}

type SummaryTotals = Omit<AnalyticsSummaryRow, "coworker" | "cur">;

interface ColBucket {
  b: string;
  ok: number;
  recovered: number;
  bad: number;
  other: number;
  cost: number;
}

const href = (r: string, c: string) =>
  "/analytics" + (r === "7d" ? "" : "/" + r) + (c ? "?coworker=" + encodeURIComponent(c) : "");

export default function Analytics({ range, cw }: { range?: string; cw: string }) {
  const rKey = range && Object.hasOwn(ranges, range) ? range : "7d";
  const url = "/api/analytics?" + new URLSearchParams({
    range: rKey, coworker: cw, tz: Intl.DateTimeFormat().resolvedOptions().timeZone,
  });
  const [data, setData] = useState<AnalyticsResponse>();
  const [error, setError] = useState("");
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    api<AnalyticsResponse>(url, undefined, signal)
      .then(a => { if (!signal.aborted) setData(a); })
      .catch(e => { if (!signal.aborted) setError(errorMessage(e)); });
    return () => controller.abort();
  }, [url]);

  if (error) return <div className="empty">{error}</div>;
  return <>
    <div className="row analytics-head"><h1 className="grow">Analytics</h1>
      <CoworkerSelect id="ancw" value={cw} onChange={c => go(href(rKey, c))} />
      <div className="tabs">{Object.entries(ranges).map(([r, label]) =>
        <a key={r} href={href(r, cw)} aria-label={label} className={r === rKey ? "on" : ""}>{r}</a>
      )}</div>
    </div>
    <div id="analytics">{data && <Report a={data} rKey={rKey} cw={cw} url={url} />}</div>
  </>;
}

// The server checks which examples the viewer can see. Only fetch them on demand.
function Examples({ url, kind, bucket }: { url: string; kind: string; bucket: string }) {
  const [data, setData] = useState<AnalyticsDetail>();
  const [error, setError] = useState("");
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    api<AnalyticsDetail>(url + "&" + new URLSearchParams({ detail: kind, bucket }), undefined, signal)
      .then(d => { if (!signal.aborted) setData(d); })
      .catch(e => { if (!signal.aborted) setError(errorMessage(e)); });
    return () => controller.abort();
  }, [url, kind, bucket]);
  if (!data) return error || "Loading…";
  return <>
    {data.triggers && <>
      <h3>What started the work?</h3>
      {data.triggers.map(x => <div key={x.kind} className="row">
        <span className="grow">{triggerNames[x.kind] || x.kind}</span>{plural(x.n, "turn", "turns")} · {money(x.cost)}
      </div>)}
    </>}
    <h3>{bucket ? "Highest spend" : "Recent turns"}</h3>
    {data.examples.map(x => <a key={x.id} href={"/conv/" + x.conversation} className="row">{who(x.coworker)}
      <span className="grow">Turn {x.id} · {when(x.created_at)}</span>
      <span className={"badge " + (BADGE_CLASSES[x.state] || "")}>{x.state}</span>
      {kind === "retry" ? plural(x.attempts, "attempt", "attempts") : kind === "slack" ? plural(x.n, "send", "sends") : money(x.cost)}
      <Icon name="chevron-right" />
    </a>)}
    {!data.examples.length && <div className="sub">No examples visible.</div>}
  </>;
}

function Report({ a, rKey, cw, url }: { a: AnalyticsResponse; rKey: string; cw: string; url: string }) {
  const [current, setCurrent] = useState(0);
  const [detail, setDetail] = useState<{ title: string; body: ReactNode; wide?: boolean }>();
  const modal = detail && (
    <Dialog data-page="analytics" aria-labelledby="detail-title" onClose={() => setDetail(undefined)}>
      <div className={"analytics-dialog " + (detail.wide ? "wide network-panel" : "")}>
        <div className="row"><h2 className="grow" id="detail-title">{detail.title}</h2>
          <button onClick={() => setDetail(undefined)}>Done</button>
        </div>
        {detail.body}
      </div>
    </Dialog>
  );
  function inspect(kind: string, title: string, note: string, bucket = "") {
    setDetail({ title, body: <>
      <p className="sub">{note}</p>
      <div className="examples"><Examples url={url} kind={kind} bucket={bucket} /></div>
    </> });
  }
  const map = <button id="show-map" onClick={() => setDetail({
    title: "Interaction map", wide: true,
    body: <div id="network"><Suspense fallback={null}><Network data={a} /></Suspense></div>,
  })}>Team map ↗</button>;

  // A column's key: its hour for 24h, else its day.
  const key = (b: string) => (rKey === "24h" ? b : b.slice(0, 10));
  // Without a turn there is no summary row: the counts are 0, and the rates and medians unset.
  const zero: SummaryTotals = {
    conversations: 0,
    recovered: 0,
    turns: 0,
    succeeded: 0,
    failed: 0,
    cost: 0,
    seconds: 0,
    people: 0,
    peer: 0,
  };
  const total = (cur: boolean): SummaryTotals => ({
    ...zero,
    ...a.summary.find((s: AnalyticsSummaryRow) => !s.coworker && s.cur === cur),
  });
  const t = total(true);
  const was = total(false);
  const peak = a.peak[0];

  const summary = <>
    <div className="sub">Last {ranges[rKey]} compared with the previous period · {a.tz}</div>
    <div className="tiles">
      {tile(num(t.conversations), "Conversations", change(t.conversations, was.conversations, 0))}
      {tile(num(t.people), "People asking", change(t.people, was.people, 1))}
      {tile(pct(rate(t)), "Turn success", change(rate(t), rate(was), 1, true))}
      {tile(money(t.cost), "Spend", change(t.cost, was.cost, 0))}
    </div>
  </>;
  if (!t.turns) return <>
    {summary}<div className="empty">No turns in the last {ranges[rKey]}. {map}</div>{modal}
  </>;

  // Columns: each day's or hour's turns by outcome.
  const cols = new Map<string, ColBucket>(
    a.buckets.map((b) => [key(b), { b, recovered: 0, ok: 0, bad: 0, other: 0, cost: 0 }])
  );
  for (const x of a.columns) {
    const col = cols.get(key(x.bucket));
    if (col) {
      col.ok = x.succeeded - x.recovered;
      col.recovered = x.recovered;
      col.bad = x.failed;
      col.other = x.n - x.succeeded - x.failed;
      col.cost = x.cost;
    }
  }

  // A column's label: under it, short (14:00, Tue 24, Nov 24); in the text, with the weekday and month.
  const label = (b: string, long = false): string => {
    if (rKey === "24h") return b.slice(11) + ":00";
    const d = new Date(b.slice(0, 10) + "T12:00Z");
    const f = (o: Intl.DateTimeFormatOptions) => d.toLocaleDateString(undefined, { timeZone: "UTC", ...o });
    return long
      ? f({ weekday: "short", month: "short", day: "numeric" })
      : rKey === "7d"
        ? f({ weekday: "short" }) + " " + d.getUTCDate()
        : f({ month: "short", day: "numeric" });
  };
  const colList = [...cols.values()];
  const busiest = colList.reduce((x, c) => (turns(c) > turns(x) ? c : x));
  const h = a.highlight;
  const question = h ? plainTitle(h.title.replace(/^from [^:]+: /, "")) : "";
  const highlights = [
    {
      title: `${label(busiest.b, true)} was busiest with ${plural(turns(busiest), "turn", "turns")}.`,
      detail: peak ? `Up to ${plural(peak.n, "turn", "turns")} ran at once, ${when(peak.at)}.` : "",
    },
  ];
  const lead = a.triggers[0];
  if (lead && t.turns > 1)
    highlights.push({
      title: `${triggerNames[lead.kind] || lead.kind} started ${num(lead.n)} of ${num(t.turns)} turns.`,
      detail: `${plural(t.conversations, "conversation", "conversations")} · ${money(t.cost / t.turns)} per turn`,
    });
  if (h)
    highlights.unshift({
      title: `${cwName(h.asked)} answered ${plural(h.n, "question", "questions")} from ${cwName(h.asker)}.`,
      detail: question,
    });

  function replay() {
    if (!h) return;
    setDetail({ title: "Handoff replay", body: <>
      <div className="ridge">{flight(h)}</div>
      <h3>{question}</h3>
      <a className="row" href={"/conv/" + h.conversation}>{when(h.sent)} · {who(h.asker)} asked {who(h.asked)} <Icon name="chevron-right" /></a>
      <a className="row" href={"/conv/" + h.parent}>{when(h.returned)} · Answer returned in {span(h.returned - h.sent)} <Icon name="chevron-right" /></a>
    </> });
  }

  const issues = [
    {
      kind: "slack",
      color: "warn",
      n: a.slack[0].n,
      title: "Unconfirmed Slack sends",
      note: "Check Slack before resending. The message may already be there.",
    },
    {
      kind: "failed",
      color: "bad",
      n: t.failed,
      title: "Failed turns",
      note: "See recurring errors and the latest affected conversations.",
    },
    {
      kind: "retry",
      color: "ok",
      n: t.recovered,
      title: "Succeeded after retry",
      note: "These turns took more than one attempt. Each counts as one success.",
    },
  ];
  function showIssue(x: typeof issues[number]) {
    if (x.kind !== "failed") return inspect(x.kind, x.title, x.note);
    setDetail({ title: x.title, body: <>
      <p className="sub">Top errors, linked to the latest visible turn for each.</p>
      <div className="errs">{a.errors.map((e, i) =>
        <a key={i} href={"/conv/" + e.conversation}>
          <span className="badge bad">{num(e.n)}</span><code>{e.error || "no error recorded"}</code>{who(e.coworker)}
        </a>)}
        {!a.errors.length && "No examples visible."}
      </div>
    </> });
  }

  // The coworkers, busiest first.
  const spark: Record<string, Record<string, number>> = {};
  for (const s of a.spark) (spark[s.coworker] ||= {})[key(s.bucket)] = s.n;
  const rows = [
    ...new Set([
      ...(cw ? [cw] : state.coworkers.map((c) => c.ID)),
      ...a.summary.filter((s) => s.coworker && s.cur).map((s) => s.coworker),
    ]),
  ]
    .map((id) => ({
      ...zero,
      ...a.summary.find((s) => s.coworker === id && s.cur),
      id,
    }))
    .sort((x, y) => y.turns - x.turns);

  return <>
    {modal}
    <Tooltip />
    <section className="recap"><div className="ridge" aria-hidden="true">{h && flight(h, current !== 0)}</div>
      <div className="recap-copy">
        <div className="row"><div className="k">Team highlight · {ranges[rKey]}</div>
          {highlights.length > 1 && <button className="btn-xs btn-subtle" id="next-highlight"
            aria-label="Next highlight" onClick={() => setCurrent((current + 1) % highlights.length)}>
            Next <Icon name="chevron-right" />
          </button>}
        </div>
        <div aria-live="polite"><h2>{highlights[current].title}</h2><p>{highlights[current].detail}</p></div>
        <div className="row">
          {h && <button id="replay" className="primary" hidden={current !== 0} onClick={replay}><Icon name="play" /> Replay handoff</button>}
          {map}
        </div>
      </div>
    </section>
    {summary}
    <div className="panels">
      <Activity t={t} hourly={rKey === "24h"} cols={colList} label={label}
        inspect={(c, note) => inspect("bucket", "Activity", note, c.b)} />
      <section className="panel attention"><h2>Worth a look</h2>
        {issues.map(x => <button key={x.kind} className="row" data-issue={x.kind} disabled={!x.n} onClick={() => showIssue(x)}>
          <span className={"badge " + x.color}>{num(x.n)}</span>
          <span className="grow">{x.title}<small>{x.n ? x.note.split(".")[0] : "None in this period"}</small></span>
          {!!x.n && <Icon name="chevron-right" />}
        </button>)}
      </section>
      <section className="panel wide roster"><h2>Coworkers</h2>
        <div className="sub">{cw ? "Open coworker" : "Choose a coworker to filter the page"} · Median turn {span(t.p50)} · p90 {span(t.p90)}</div>
        <div className="table-scroll" role="region" aria-label="Coworkers" tabIndex={0}><table><tbody>
          <tr><th>Coworker</th><th className="num">Conversations</th><th className="num">Turns</th><th aria-label="Activity"></th>
            <th className="num">Success</th><th className="num">Median turn</th><th className="num">After retry</th>
            <th className="num">Spend</th><th className="num">People</th></tr>
          {rows.map(x => <tr key={x.id}>
            <td><a href={cw ? "/c/" + x.id : href(rKey, x.id)}>{who(x.id)}</a></td>
            <td className="num">{num(x.conversations)}</td><td className="num">{num(x.turns)}</td>
            <td>{sparkline(a.buckets.map(b => spark[x.id]?.[key(b)] || 0))}</td>
            <td className="num">{pct(rate(x))}</td><td className="num">{span(x.p50)}</td>
            <td className="num">{num(x.recovered)}</td><td className="num">{money(x.cost)}</td><td className="num">{num(x.people)}</td>
          </tr>)}
        </tbody></table></div>
      </section>
    </div>
    <Explore a={a} cw={cw} />
  </>;
}

const turns = (c: ColBucket) => c.ok + c.recovered + c.bad + c.other;

function Activity({ t, hourly, cols, label, inspect }: {
  t: SummaryTotals;
  hourly: boolean;
  cols: ColBucket[];
  label: (b: string, long?: boolean) => string;
  inspect: (c: ColBucket, note: string) => void;
}) {
  const [spend, setSpend] = useState(false);
  const max = Math.max(...cols.map(c => spend ? c.cost : turns(c)));
  const ticks = axis(max, spend ? 0.01 : 1);
  const top = ticks[ticks.length - 1];
  const every = Math.ceil(cols.length / 7);
  const title = (c: ColBucket) => `${label(c.b, true)} · ${plural(turns(c), "turn", "turns")} · ${money(c.cost)}`;
  const tip = (c: ColBucket) =>
    `${title(c)}\n${c.ok} succeeded first try, ${c.recovered} after retry, ${c.bad} failed, ${c.other} other`;
  const other = t.turns - t.succeeded - t.failed;
  return <section className="panel">
    <div className="row"><h2 className="grow">Activity</h2>
      <button id="turns-mode" aria-pressed={!spend} onClick={() => setSpend(false)}>Turns</button>
      <button id="spend-mode" aria-pressed={spend} onClick={() => setSpend(true)}>Spend</button>
    </div>
    <div className="sub">{plural(t.turns, "turn", "turns")} · Success excludes cancelled and unfinished turns.</div>
    <div id="activity">
      <div className="chart">
        {ticks.map(v => <div key={v} className="gl" style={{ bottom: (v / top) * 100 + "%" }}>
          <span>{spend ? "$" + Number(v.toFixed(2)) : num(v)}</span>
        </div>)}
        <div className="cols">{cols.map(c => {
          const bars: [string, number][] = spend
            ? [["first", c.cost]]
            : [["first", c.ok], ["ok", c.recovered], ["bad", c.bad], ["other", c.other]];
          const note = tip(c);
          return <button key={c.b} className="col" aria-label={note} data-tip={note}
            disabled={!turns(c)} onClick={() => inspect(c, note)}>
            {bars.filter(([, v]) => v).map(([k, v]) => <i key={k} className={k} style={{ height: (v / top) * 100 + "%" }} />)}
          </button>;
        })}</div>
      </div>
      <div className="xaxis">{cols.map((c, i) =>
        <span key={c.b} className={i % (2 * every) ? "" : "major"}>{i % every ? "" : label(c.b)}</span>
      )}</div>
      <div className="legend">{spend
        ? <span><i className="first" />{money(t.cost)} total · {money(t.cost / t.turns)} per turn</span>
        : <>
          <span><i className="first" />First try {num(t.succeeded - t.recovered)}</span>
          <span><i className="ok" />After retry {num(t.recovered)}</span>
          <span><i className="bad" />Failed {num(t.failed)}</span>
          {other > 0 && <span><i className="other" />Cancelled or unfinished {num(other)}</span>}
        </>}
      </div>
      <select aria-label={"Show activity details for a " + (hourly ? "time" : "date")} value=""
        onChange={e => {
          if (!e.target.value) return;
          const c = cols[Number(e.target.value)];
          inspect(c, tip(c));
        }}>
        <option value="">Choose {hourly ? "an hour" : "a day"} for details</option>
        {cols.map((c, i) => !!turns(c) && <option key={c.b} value={i}>{title(c)}</option>)}
      </select>
    </div>
  </section>;
}

function Explore({ a, cw }: { a: AnalyticsResponse; cw: string }) {
  const toolCalls = a.tools[0]?.total;
  const heat = Array.from({ length: 7 }, () => Array<number>(24).fill(0));
  for (const x of a.heat) heat[x.day - 1][x.hour] = x.n;
  // The heatmap: turns by weekday and hour, Monday first.
  const days = ["Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"];
  const hmax = Math.max(...heat.flat()) || 1;
  const hh = (h: number) => String(h).padStart(2, "0");
  const hot = heat
    .flatMap((row, d) => row.map((v, h) => ({ v, d, h })))
    .reduce((x, c) => (c.v > x.v ? c : x));
  const intensity = (v: number) => ({ "--v": v } as CSSProperties);
  return <details className="explore"><summary>Explore timing, triggers, channels and tools</summary>
    <div className="panels">
      <section className="panel"><h2>When they work</h2><div className="sub">Turns by weekday and hour, in {a.tz}.</div>
        <div className="heat" role="img" aria-label={`Turns by weekday and hour; the busiest hour is ${days[hot.d]} ${hh(hot.h)}:00`}>
          {heat.map((row, d) => <Fragment key={d}>
            <span>{days[d]}</span>
            {row.map((v, h) => <i key={h} style={intensity(v ? +(0.15 + (0.85 * v) / hmax).toFixed(2) : 0)}
              data-tip={`${plural(v, "turn", "turns")}, ${days[d]} ${hh(h)}:00–${hh(h + 1)}:00`} />)}
          </Fragment>)}
          <span></span>{heat[0].map((_, h) => <b key={h}>{h % 6 ? "" : hh(h)}</b>)}
        </div>
        <div className="legend">Busiest: {days[hot.d]} {hh(hot.h)}:00–{hh(hot.h + 1)}:00, {plural(hot.v, "turn", "turns")}
          <span className="grow"></span>
          <span className="scale">Fewer {[0, 0.25, 0.5, 0.75, 1].map(v => <i key={v} style={intensity(0.15 + 0.85 * v)} />)} More</span>
        </div>
      </section>
      <section className="panel"><h2>What starts a turn</h2><div className="sub">Who or what asked.</div>
        {bars(a.triggers.map(x => ({ label: triggerNames[x.kind] || x.kind, n: x.n })))}
      </section>
      <section className="panel"><h2>Where</h2><div className="sub">Slack channels by turns; DMs are counted together.</div>
        {bars(a.channels.map(x => ({ label: x.name, n: x.n })))}
      </section>
      <section className="panel"><h2>Coworkers asking coworkers</h2>
        <div className="sub">Turns one coworker started for another: asked, mentioned or answered.</div>
        {bars(a.pairs.filter(x => !cw || x.asked === cw).slice(0, 10)
          .map(x => ({ label: <>{who(x.asker)} → {who(x.asked)}</>, n: x.n })))}
      </section>
      <section className="panel"><h2>Tools</h2>
        <div className="sub">{toolCalls ? `${num(toolCalls)} calls in retained events only. Most used tools and their top callers:` : "The tools turns called."}</div>
        {bars(a.tools.map(x => ({ label: <code>{toolName(x.tool)}</code>, sub: who(x.coworker), n: x.n })))}
      </section>
      <section className="panel"><h2>Longest and costliest turns</h2>
        {a.records.map(x =>
          <a key={x.record} className="row" href={"/conv/" + x.conversation}>
            {x.record === "longest" ? "Longest" : "Costliest"} · {who(x.coworker)} · {x.record === "longest" ? span(x.seconds) : money(x.cost)}
          </a>)}
        {!a.records.length && <div className="empty">No finished turns.</div>}
      </section>
    </div>
  </details>;
}

function flight(h: NonNullable<AnalyticsResponse["highlight"]>, hidden = false) {
  const avatar = (id: string) => {
    const src = coworkerById(id)?.Picture;
    return <span>{src ? <Picture src={src} /> : cwName(id).slice(0, 1)}</span>;
  };
  return <div className="flight" aria-hidden="true" hidden={hidden}>{avatar(h.asker)}
    <svg viewBox="0 0 200 72" fill="none" stroke="currentColor" strokeWidth="2">
      <path d="M0 65Q100 -45 200 65" strokeDasharray="4 5" />
      <path className="plane" d="M-14 -9L15 0 -14 9 -8 0ZM-8 0H15" fill="var(--panel)" strokeLinejoin="round" transform="translate(100 10)" />
    </svg>{avatar(h.asked)}</div>;
}

const rate = (x: { succeeded: number; failed: number }): number | null =>
  x.succeeded + x.failed ? x.succeeded / (x.succeeded + x.failed) : null;

const tile = (v: string, k: string, extra: ReactNode) =>
  <div className="tile"><div className="k">{k}</div><div className="v">{v}</div>{extra}</div>;

// when is a time within the last six days as a weekday and time, and an older one as a date and time.
const when = (at: number): string =>
  new Date(at * 1000).toLocaleString(
    undefined,
    Date.now() / 1000 - at < 6 * 86400
      ? { weekday: "short", hour: "numeric", minute: "2-digit" }
      : { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" }
  );

// change is a tile's change from the window before: in percentage points for a rate (points),
// else as a percentage, or a multiple once it is ten times or more, as when Tahoma had only
// begun in the window before. good is 1 when a rise is good news, -1 when a fall is, 0 when neither.
function change(
  nowVal: number | null | undefined,
  wasVal: number | null | undefined,
  good: number,
  points = false
) {
  if (nowVal == null || wasVal == null || (!points && !wasVal)) return "";
  const d = points ? (nowVal - wasVal) * 100 : ((nowVal - wasVal) / wasVal) * 100;
  if (Math.abs(d) < 0.05) return <div className="d">no change</div>;
  const by = points
    ? d.toFixed(1).replace("-", "") + " pts"
    : d >= 900
      ? num(Math.round(nowVal / wasVal)) + "×"
      : Math.abs(d).toFixed(Math.abs(d) < 10 ? 1 : 0) + "%";
  return <div className={"d " + (good * d > 0 ? "good" : good * d < 0 ? "bad" : "")}>{d > 0 ? "▲" : "▼"} {by}</div>;
}

// axis is the chart's gridlines for a highest column of max: 0 to the first multiple of a 1, 2 or
// 5 step at or above max, in at most four steps.
function axis(max: number, minimum: number): number[] {
  const raw = Math.max(max, minimum) / 4;
  const p = 10 ** Math.floor(Math.log10(raw));
  const step = Math.max(minimum, [1, 2, 5, 10].map((m) => m * p).find((s) => s >= raw) ?? 1);
  return Array.from({ length: Math.ceil(Math.max(max, minimum) / step) + 1 }, (_, i) => i * step);
}

function bars(rows: Array<{ label: ReactNode; sub?: ReactNode; n: number }>) {
  if (!rows.length) return <div className="empty">None in this window.</div>;
  const max = Math.max(...rows.map(x => x.n)) || 1;
  return <div className="bars">{rows.map((x, i) => <Fragment key={i}>
    <span className="label">{x.label}{x.sub && <small>{x.sub}</small>}</span>
    <span className="bar"><i style={{ width: (x.n / max) * 100 + "%" }} /></span>
    <span className="num">{num(x.n)}</span>
  </Fragment>)}</div>;
}

function sparkline(vals: number[]) {
  const max = Math.max(1, ...vals);
  const x = (i: number) => ((i / Math.max(1, vals.length - 1)) * 78 + 1).toFixed(1);
  return <svg className="spark" viewBox="0 0 80 20" aria-hidden="true"><polyline points={vals
    .map((v, i) => `${x(i)},${(19 - (v / max) * 17).toFixed(1)}`)
    .join(" ")} /></svg>;
}
