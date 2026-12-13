// The Analytics page: what the coworkers did in the last 24 hours, 7, 30 or 90 days, against
// the same span before it. /api/analytics counts it all; this file draws it.

import { $, api, coworkerSelect, el, esc, js, money, pic, span, tableBox } from "./lib";
import { go } from "./nav";
import { coworkerById, state } from "./state";
import type { AnalyticsResponse, AnalyticsSummaryRow } from "./types";
import { plainName } from "./words";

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
const plural = (n: number, one: string, many: string): string =>
  num(n) + " " + (n === 1 ? one : many);
const pct = (x?: number | null): string => (x == null ? "–" : (x * 100).toFixed(1) + "%");
const hours = (s?: number | null): string =>
  (s || 0) < 36000 ? ((s || 0) / 3600).toFixed(1) : num(Math.round((s || 0) / 3600));

// who is a coworker's picture and name, or its id once it is gone from the sidebar.
const who = (id: string): string => {
  const c = coworkerById(id);
  return `<span class="named">${c ? pic(c.Picture) + esc(c.Name) : esc(id)}</span>`;
};

// A tool's name with its MCP server's prefix as a label: Claude Code's mcp__linear__get_issue
// and Codex's linear.get_issue are both "linear · get_issue".
const toolName = (t: unknown): string =>
  String(t ?? "?")
    .replace(/^mcp__(.+?)__/, "$1 · ")
    .replace(/^([\w-]+)\.(?=\w)/, "$1 · ");

let tip: HTMLDivElement | null = null;

function showTip(e: Event): void {
  if (!tip) return;
  const target = (e.target as Element | null)?.closest<HTMLElement>("[data-tip]");
  if (!(tip.hidden = !target)) {
    tip.textContent = target!.dataset.tip || "";
    const r = target!.getBoundingClientRect();
    const w = tip.offsetWidth;
    const h = tip.offsetHeight;
    tip.style.left = Math.max(8, Math.min(innerWidth - w - 8, r.left + r.width / 2 - w / 2)) + "px";
    tip.style.top = (r.top > h + 14 ? r.top - h - 6 : r.bottom + 6) + "px";
  }
}

export function initTooltip(): void {
  tip = Object.assign(el("div", "tip"), { hidden: true });
  document.body.append(tip);
  addEventListener("pointerover", showTip);
  addEventListener("focusin", showTip);
  addEventListener("scroll", () => {
    if (tip) tip.hidden = true;
  }, { passive: true });
}

type SummaryTotals = Omit<AnalyticsSummaryRow, "coworker" | "cur">;

interface BoardRow extends SummaryTotals {
  id: string;
  coworker?: string;
}

interface ColBucket {
  b: string;
  ok: number;
  bad: number;
  other: number;
  cost: number;
}

export async function analytics(range: string | undefined, cw: string): Promise<void> {
  const n = state.navs;
  const rKey = range && Object.hasOwn(ranges, range) ? range : "7d";
  const href = (r: string, c: string) =>
    "/analytics" + (r === "7d" ? "" : "/" + r) + (c ? "?coworker=" + encodeURIComponent(c) : "");
  $<HTMLElement>("#main")!.innerHTML = `<h1>Analytics</h1><div class="sub">What the coworkers did in the last ${ranges[rKey]}, against the ${ranges[rKey]} before.</div>
    <div class="tabs">${Object.entries(ranges)
      .map(([r, label]) => `<a href="${href(r, cw)}" class="${r === rKey ? "on" : ""}">${label}</a>`)
      .join("")}</div>
    <div class="filters">${coworkerSelect("ancw", cw)}</div><div id="analytics"></div>`;
  const ancw = $<HTMLSelectElement>("#ancw");
  if (ancw) ancw.onchange = (e) => go(href(rKey, (e.target as HTMLSelectElement).value));

  const a = await api<AnalyticsResponse>(
    "/api/analytics?" +
      new URLSearchParams({
        range: rKey,
        coworker: cw,
        tz: Intl.DateTimeFormat().resolvedOptions().timeZone,
      })
  );
  if (n !== state.navs) return;

  // A column's key: its hour for 24h, else its day.
  const key = (b: string) => (rKey === "24h" ? b : b.slice(0, 10));
  // Without a turn there is no summary row: the counts are 0, and the rates and medians unset.
  const zero: SummaryTotals = {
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

  const tiles = `<div class="tiles">
      ${tile(num(t.turns), "turns", change(t.turns, was.turns, 0))}
      ${tile(pct(rate(t)), "of finished turns succeeded", change(rate(t), rate(was), 1, true))}
      ${tile(money(t.cost), "spend", change(t.cost, was.cost, 0))}
      ${tile(hours(t.seconds) + " h", t.seconds >= 144000 ? `worked, ${(t.seconds / 144000).toFixed(1)} forty-hour weeks` : "worked", change(t.seconds, was.seconds, 0))}
      ${tile(num(t.people), "people asked them", change(t.people, was.people, 1))}
      ${tile(span(t.p50), `median turn, p90 ${span(t.p90)}`, change(t.p50, was.p50, -1))}
    </div>`;

  const network = '<section class="panel wide network-panel"><h2>Interaction map</h2><div id="network"></div></section>';
  async function showNetwork(): Promise<void> {
    const elNet = $<HTMLElement>("#network");
    if (!elNet) return;
    const { drawNetwork } = await import("./network");
    if (elNet.isConnected) await drawNetwork(elNet, a, state.coworkers);
  }

  if (!t.turns) {
    $<HTMLElement>("#analytics")!.innerHTML =
      tiles + `<div class="empty">No turns in the last ${ranges[rKey]}.</div>` + network;
    return showNetwork();
  }

  // Columns: each day's or hour's turns by outcome.
  const cols = new Map<string, ColBucket>(
    a.buckets.map((b) => [key(b), { b, ok: 0, bad: 0, other: 0, cost: 0 }])
  );
  for (const x of a.columns) {
    const col = cols.get(key(x.bucket));
    if (col) {
      col.ok = x.succeeded;
      col.bad = x.failed;
      col.other = x.n - x.succeeded - x.failed;
      col.cost = x.cost;
    }
  }
  const heat: number[][] = Array.from({ length: 7 }, () => Array<number>(24).fill(0));
  for (const x of a.heat) heat[x.day - 1][x.hour] = x.n;

  // A column's label: under it, short (14:00, Tue 24, Nov 24); in the text, with the weekday and month.
  const label = (b: string, long = false): string => {
    if (rKey === "24h") return b.slice(11) + ":00";
    const d = new Date(b.slice(0, 10) + "T12:00Z");
    const f = (o: Intl.DateTimeFormatOptions) =>
      d.toLocaleDateString(undefined, { timeZone: "UTC", ...o });
    return long
      ? f({ weekday: "short", month: "short", day: "numeric" })
      : rKey === "7d"
        ? f({ weekday: "short" }) + " " + d.getUTCDate()
        : f({ month: "short", day: "numeric" });
  };
  const colList = [...cols.values()];
  const sum = (k: "ok" | "bad" | "other") => colList.reduce((s, c) => s + c[k], 0);
  const busiest = colList.reduce((x, c) =>
    c.ok + c.bad + c.other > x.ok + x.bad + x.other ? c : x
  );
  const ticks = axis(busiest.ok + busiest.bad + busiest.other);
  const top = ticks[ticks.length - 1];
  const every = Math.ceil(cols.size / 7);

  const chart = `<div class="chart" role="group" aria-label="Turns per ${rKey === "24h" ? "hour" : "day"}; the busiest, ${esc(label(busiest.b, true))}, had ${busiest.ok + busiest.bad + busiest.other}">
      ${ticks.map((v) => `<div class="gl" style="bottom:${(v / top) * 100}%"><span>${num(v)}</span></div>`).join("")}
      <div class="cols">${colList
        .map(
          (c) => `<div class="col" tabindex="0" data-tip="${esc(
            `${plural(c.ok + c.bad + c.other, "turn", "turns")}, ${label(c.b, true)}\n${c.ok} succeeded, ${c.bad} failed, ${c.other} other · ${money(c.cost)}`
          )}">${(
            [
              ["ok", c.ok],
              ["bad", c.bad],
              ["other", c.other],
            ] as const
          )
            .filter(([, v]) => v)
            .map(([k, v]) => `<i class="${k}" style="height:${(v / top) * 100}%"></i>`)
            .join("")}</div>`
        )
        .join("")}</div>
    </div>
    <div class="xaxis">${colList
      .map(
        (c, i) =>
          `<span class="${i % (2 * every) ? "" : "major"}">${i % every ? "" : esc(label(c.b))}</span>`
      )
      .join("")}</div>
    <div class="legend"><span><i class="ok"></i>Succeeded ${num(sum("ok"))}</span><span><i class="bad"></i>Failed ${num(sum("bad"))}</span><span><i class="other"></i>Cancelled or not finished ${num(sum("other"))}</span></div>`;

  // The heatmap: turns by weekday and hour, Monday first.
  const days = ["Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"];
  const hmax = Math.max(...heat.flat()) || 1;
  const hh = (h: number) => String(h).padStart(2, "0");
  const hot = heat
    .flatMap((row, d) => row.map((v, h) => ({ v, d, h })))
    .reduce((x, c) => (c.v > x.v ? c : x));
  const heatmap = `<div class="heat" role="img" aria-label="Turns by weekday and hour; the busiest hour is ${days[hot.d]} ${hh(hot.h)}:00">
      ${heat
        .map(
          (row, d) =>
            `<span>${days[d]}</span>${row
              .map(
                (v, h) =>
                  `<i style="--v:${v ? (0.15 + (0.85 * v) / hmax).toFixed(2) : 0}" data-tip="${plural(v, "turn", "turns")}, ${days[d]} ${hh(h)}:00–${hh(h + 1)}:00"></i>`
              )
              .join("")}`
        )
        .join("")}
      <span></span>${heat[0].map((_, h) => `<b>${h % 6 ? "" : hh(h)}</b>`).join("")}
    </div>
    <div class="legend">Busiest: ${days[hot.d]} ${hh(hot.h)}:00–${hh(hot.h + 1)}:00, ${plural(hot.v, "turn", "turns")}<span class="grow"></span>
      <span class="scale">Fewer ${[0, 0.25, 0.5, 0.75, 1]
        .map((v) => `<i style="--v:${0.15 + 0.85 * v}"></i>`)
        .join("")} More</span></div>`;

  // The coworkers, busiest first; with every coworker, the ones without a turn too.
  const spark: Record<string, Record<string, number>> = {};
  for (const s of a.spark) (spark[s.coworker] ||= {})[key(s.bucket)] = s.n;
  const rows: BoardRow[] = [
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

  const board = tableBox(
    "Coworkers",
    `<th>Coworker</th><th class="num">Turns</th><th></th><th class="num">Succeeded</th><th class="num">Median turn</th><th class="num">Hours worked</th><th class="num">Spend</th><th class="num">People</th>`,
    rows
      .map(
        (x) => `<tr class="click" onclick="go(${js("/c/" + x.id)})"><td>${who(x.id)}</td><td class="num">${num(x.turns)}</td>
        <td>${sparkline(a.buckets.map((b) => spark[x.id]?.[key(b)] || 0))}</td><td class="num">${pct(rate(x))}</td><td class="num">${span(x.p50)}</td>
        <td class="num">${hours(x.seconds)}</td><td class="num">${money(x.cost)}</td><td class="num">${num(x.people)}</td></tr>`
      )
      .join("")
  );

  // Standouts: the coworker ahead on each count (for a rate or a median, of those with five or
  // more finished turns), and the window's longest and costliest turns.
  const worked = rows.filter((x) => x.turns);
  const finished = (x: BoardRow) => x.succeeded + x.failed >= 5 && x.p50 != null;
  const best = (score: (x: BoardRow) => number, ok: (x: BoardRow) => boolean = () => true) =>
    worked.filter(ok).reduce<BoardRow | null>((b, x) => (b && score(b) >= score(x) ? b : x), null);

  function award<T extends { coworker?: string; id?: string }>(
    title: string,
    x: T | null | undefined,
    figure: string | ((item: T) => string),
    link?: string
  ): string {
    if (!x) return "";
    const targetId = x.coworker || x.id || "";
    return `<a class="award" href="${link || "/c/" + esc(targetId)}"><div class="k">${title}</div>
      <div class="name">${who(targetId)}</div><div class="v">${typeof figure === "function" ? figure(x) : figure}</div></a>`;
  }

  const record = (name: string) => a.records.find((x) => x.record === name);
  const awards: string[] =
    worked.length < 2
      ? []
      : [
          award("Busiest", best((x) => x.turns), (x) => plural(x.turns, "turn", "turns")),
          award("Most reliable", best((x) => rate(x) ?? -1, finished), (x) => `${pct(rate(x))} succeeded`),
          award("Quickest", best((x) => -(x.p50 ?? 0), finished), (x) => `${span(x.p50)} median turn`),
          award("Most people", best((x) => x.people, (x) => x.people > 0), (x) => plural(x.people, "person", "people") + " asked it"),
          award("Most asked by coworkers", best((x) => x.peer, (x) => x.peer > 0), (x) => plural(x.peer, "turn", "turns")),
        ];
  for (const [name, title, figure] of [
    ["longest", "Longest turn", (x: AnalyticsResponse["records"][number]) => span(x.seconds)],
    ["costliest", "Costliest turn", (x: AnalyticsResponse["records"][number]) => money(x.cost)],
  ] as const) {
    const x = record(name);
    if (x) {
      awards.push(
        award(
          title,
          x,
          `${figure(x)} · ${esc(x.prompt.replace(/\s+/g, " ").slice(0, 60))}`,
          "/conv/" + x.conversation
        )
      );
    }
  }

  const toolCalls = a.tools[0]?.total;
  $<HTMLElement>("#analytics")!.innerHTML =
    tiles +
    `<div class="panels">
    ${network}
    <section class="panel wide"><h2>Turns</h2><div class="sub">Per ${rKey === "24h" ? "hour" : "day"}, by when each was asked. The busiest was ${esc(label(busiest.b, true))}, with ${num(busiest.ok + busiest.bad + busiest.other)}${peak ? `; at most ${peak.n} ran at once, ${when(peak.at)}` : ""}.</div>${chart}</section>
    <section class="panel"><h2>When they work</h2><div class="sub">Turns by weekday and hour, in ${esc(a.tz)}.</div>${heatmap}</section>
    <section class="panel"><h2>What starts a turn</h2><div class="sub">Who or what asked.</div>${bars(a.triggers.map((x) => ({ label: esc(triggerNames[x.kind] || x.kind), n: x.n })))}</section>
    <section class="panel wide"><h2>Coworkers</h2>${board}</section>
    ${awards.join("") ? `<section class="panel wide"><h2>Standouts</h2><div class="awards">${awards.join("")}</div></section>` : ""}
    <section class="panel"><h2>Who asks</h2><div class="sub">The people who started the most turns, and whom they asked most.</div>
      ${bars(a.people.map((x) => ({ label: esc(plainName(x.name)), sub: who(x.coworker), n: x.n })))}</section>
    <section class="panel"><h2>Where</h2><div class="sub">Slack channels by turns; DMs are counted together.</div>
      ${bars(a.channels.map((x) => ({ label: esc(x.name), n: x.n })))}</section>
    <section class="panel"><h2>Coworkers asking coworkers</h2><div class="sub">Turns one coworker started for another: asked, mentioned or answered.</div>
      ${bars(a.pairs.filter((x) => !cw || x.asked === cw).slice(0, 10).map((x) => ({ label: `${who(x.asker)} → ${who(x.asked)}`, n: x.n })))}</section>
    <section class="panel"><h2>Tools</h2><div class="sub">${toolCalls ? `${num(toolCalls)} tool calls, ${(toolCalls / t.turns).toFixed(1)} a turn. The most called, and who called each most:` : "The tools turns called."}</div>
      ${bars(a.tools.map((x) => ({ label: `<code>${esc(toolName(x.tool))}</code>`, sub: who(x.coworker), n: x.n })))}</section>
    ${a.errors.length ? `<section class="panel wide"><h2>What fails</h2><div class="sub">Failed turns by the first line of their error; each links to the latest.</div><div class="errs">
      ${a.errors.map((x) => `<a href="/conv/${x.conversation}"><span class="badge bad">${num(x.n)}</span><code>${esc(x.error || "no error recorded")}</code>${who(x.coworker)}</a>`).join("")}</div></section>` : ""}
  </div>`;
  await showNetwork();
}

const rate = (x: { succeeded: number; failed: number }): number | null =>
  x.succeeded + x.failed ? x.succeeded / (x.succeeded + x.failed) : null;

const tile = (v: string, k: string, extra = ""): string =>
  `<div class="tile"><div class="v">${v}</div><div class="k">${k}</div>${extra}</div>`;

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
): string {
  if (nowVal == null || wasVal == null || (!points && !wasVal)) return "";
  const d = points ? (nowVal - wasVal) * 100 : ((nowVal - wasVal) / wasVal) * 100;
  if (Math.abs(d) < 0.05) return `<div class="d">no change</div>`;
  const by = points
    ? d.toFixed(1).replace("-", "") + " pts"
    : d >= 900
      ? num(Math.round(nowVal / wasVal)) + "×"
      : Math.abs(d).toFixed(Math.abs(d) < 10 ? 1 : 0) + "%";
  return `<div class="d ${good * d > 0 ? "good" : good * d < 0 ? "bad" : ""}">${d > 0 ? "▲" : "▼"} ${by}</div>`;
}

// axis is the chart's gridlines for a highest column of max: 0 to the first multiple of a 1, 2 or
// 5 step at or above max, in at most four steps.
function axis(max: number): number[] {
  const raw = Math.max(max, 1) / 4;
  const p = 10 ** Math.floor(Math.log10(raw));
  const step = Math.max(1, [1, 2, 5, 10].map((m) => m * p).find((s) => s >= raw) ?? 1);
  return Array.from({ length: Math.ceil(Math.max(max, 1) / step) + 1 }, (_, i) => i * step);
}

// bars lists rows {label, sub, n} as bars as long as their share of the longest. label and sub are HTML.
function bars(rows: Array<{ label: string; sub?: string; n: number }>): string {
  if (!rows.length) return `<div class="empty">None in this window.</div>`;
  const max = Math.max(...rows.map((x) => x.n)) || 1;
  return `<div class="bars">${rows
    .map(
      (x) => `<span class="label">${x.label}${x.sub ? `<small>${x.sub}</small>` : ""}</span>
    <span class="bar"><i style="width:${(x.n / max) * 100}%"></i></span><span class="num">${num(x.n)}</span>`
    )
    .join("")}</div>`;
}

function sparkline(vals: number[]): string {
  const max = Math.max(1, ...vals);
  const x = (i: number) => ((i / Math.max(1, vals.length - 1)) * 78 + 1).toFixed(1);
  return `<svg class="spark" viewBox="0 0 80 20" aria-hidden="true"><polyline points="${vals
    .map((v, i) => `${x(i)},${(19 - (v / max) * 17).toFixed(1)}`)
    .join(" ")}"/></svg>`;
}
