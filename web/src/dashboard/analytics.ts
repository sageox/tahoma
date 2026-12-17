// The Analytics page: what the coworkers did in the last 24 hours, 7, 30 or 90 days, against
// the same span before it. /api/analytics counts it all; this file draws it.

import {
  $,
  api,
  coworkerSelect,
  el,
  errorMessage,
  esc,
  icon,
  money,
  openModal,
  pic,
  span,
  stateBadge,
  tableBox,
} from "./lib";
import { go } from "./nav";
import { coworkerById, state } from "./state";
import type { AnalyticsDetail, AnalyticsResponse, AnalyticsSummaryRow } from "./types";
import { plainTitle } from "./words";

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
  addEventListener(
    "scroll",
    () => {
      if (tip) tip.hidden = true;
    },
    { passive: true }
  );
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

export async function analytics(range: string | undefined, cw: string): Promise<void> {
  const n = state.navs;
  const rKey = range && Object.hasOwn(ranges, range) ? range : "7d";
  const href = (r: string, c: string) =>
    "/analytics" + (r === "7d" ? "" : "/" + r) + (c ? "?coworker=" + encodeURIComponent(c) : "");
  $<HTMLElement>("#main")!.innerHTML = `<div class="row analytics-head"><h1 class="grow">Analytics</h1>
    ${coworkerSelect("ancw", cw)}
    <div class="tabs">${Object.entries(ranges)
      .map(
        ([r, label]) =>
          `<a href="${href(r, cw)}" aria-label="${label}" class="${r === rKey ? "on" : ""}">${r}</a>`
      )
      .join("")}</div></div><div id="analytics"></div>`;
  const ancw = $<HTMLSelectElement>("#ancw")!;
  ancw.setAttribute("aria-label", "Coworker");
  ancw.onchange = () => go(href(rKey, ancw.value));

  const url =
    "/api/analytics?" +
    new URLSearchParams({
      range: rKey,
      coworker: cw,
      tz: Intl.DateTimeFormat().resolvedOptions().timeZone,
    });
  const a = await api<AnalyticsResponse>(url);
  if (n !== state.navs) return;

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

  const tiles = `<div class="tiles">
      ${tile(num(t.conversations), "Conversations", change(t.conversations, was.conversations, 0))}
      ${tile(num(t.people), "People asking", change(t.people, was.people, 1))}
      ${tile(pct(rate(t)), "Turn success", change(rate(t), rate(was), 1, true))}
      ${tile(money(t.cost), "Spend", change(t.cost, was.cost, 0))}
    </div>`;

  function modal(title: string, body: string, wide = false): HTMLDialogElement {
    return openModal(
      `<div class="analytics-dialog ${wide ? "wide network-panel" : ""}">
      <div class="row"><h2 class="grow" id="detail-title">${esc(title)}</h2>
      <button onclick="this.closest('dialog').close()">Done</button></div>${body}</div>`,
      { page: "analytics", labelBy: "detail-title" }
    );
  }

  async function showNetwork(): Promise<void> {
    const m = modal("Interaction map", '<div id="network"></div>', true);
    const { drawNetwork } = await import("./network");
    if (m.open) await drawNetwork($<HTMLElement>("#network", m)!, a, state.coworkers);
  }

  const map = '<button id="show-map">Team map ↗</button>';
  const comparison = `<div class="sub">Last ${ranges[rKey]} compared with the previous period · ${esc(a.tz)}</div>`;
  if (!t.turns) {
    $<HTMLElement>("#analytics")!.innerHTML =
      comparison + tiles + `<div class="empty">No turns in the last ${ranges[rKey]}. ${map}</div>`;
    $("#show-map")!.onclick = showNetwork;
    return;
  }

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
  const heat: number[][] = Array.from({ length: 7 }, () => Array<number>(24).fill(0));
  for (const x of a.heat) heat[x.day - 1][x.hour] = x.n;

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
  const turns = (c: ColBucket) => c.ok + c.recovered + c.bad + c.other;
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
  const hero = `<section class="recap"><div class="ridge" aria-hidden="true">${h ? flight(h) : ""}</div>
    <div class="recap-copy"><div class="row"><div class="k">Team highlight · ${ranges[rKey]}</div>
    ${highlights.length > 1 ? `<button class="btn-xs btn-subtle" id="next-highlight" aria-label="Next highlight">Next ${icon("chevron-right")}</button>` : ""}</div>
    <div aria-live="polite"><h2></h2><p></p></div>
    <div class="row">${h ? `<button id="replay" class="primary">${icon("play")} Replay handoff</button>` : ""}${map}</div></div>
  </section>`;

  // Ask for conversation links only on demand. The server checks visibility for each example.
  async function inspect(kind: string, title: string, note: string, bucket = ""): Promise<void> {
    const m = modal(title, `<p class="sub">${esc(note)}</p><div class="examples">Loading…</div>`);
    const box = $(".examples", m)!;
    try {
      const d = await api<AnalyticsDetail>(url + "&" + new URLSearchParams({ detail: kind, bucket }));
      if (!m.open) return;
      box.innerHTML =
        (d.triggers
          ? `<h3>What started the work?</h3>${d.triggers
              .map(
                (x) =>
                  `<div class="row"><span class="grow">${esc(triggerNames[x.kind] || x.kind)}</span>${plural(x.n, "turn", "turns")} · ${money(x.cost)}</div>`
              )
              .join("")}`
          : "") +
        `<h3>${bucket ? "Highest spend" : "Recent turns"}</h3>` +
        (d.examples
          .map(
            (x) => `<a href="/conv/${x.conversation}" class="row">${who(x.coworker)}
          <span class="grow">Turn ${x.id} · ${when(x.created_at)}</span>${stateBadge(x.state)}
          ${kind === "retry" ? plural(x.attempts, "attempt", "attempts") : kind === "slack" ? plural(x.n, "send", "sends") : money(x.cost)}
          ${icon("chevron-right")}</a>`
          )
          .join("") || '<div class="sub">No examples visible.</div>');
    } catch (e) {
      box.textContent = errorMessage(e);
    }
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
  const attention = `<section class="panel attention"><h2>Worth a look</h2>${issues
    .map(
      (x) =>
        `<button class="row" data-issue="${x.kind}" ${x.n ? "" : "disabled"}><span class="badge ${x.color}">${num(x.n)}</span>
    <span class="grow">${x.title}<small>${x.n ? x.note.split(".")[0] : "None in this period"}</small></span>
    ${x.n ? icon("chevron-right") : ""}</button>`
    )
    .join("")}</section>`;

  function drawChart(spend: boolean): void {
    const value = (c: ColBucket) => (spend ? c.cost : turns(c));
    const max = Math.max(...colList.map(value));
    const ticks = axis(max, spend ? 0.01 : 1);
    const top = ticks[ticks.length - 1];
    const every = Math.ceil(cols.size / 7);
    const legend = spend
      ? `<span><i class="first"></i>${money(t.cost)} total · ${money(t.cost / t.turns)} per turn</span>`
      : `<span><i class="first"></i>First try ${num(t.succeeded - t.recovered)}</span>
      <span><i class="ok"></i>After retry ${num(t.recovered)}</span>
      <span><i class="bad"></i>Failed ${num(t.failed)}</span>
      ${t.turns > t.succeeded + t.failed ? `<span><i class="other"></i>Cancelled or unfinished ${num(t.turns - t.succeeded - t.failed)}</span>` : ""}`;
    const chart = $("#activity")!;
    chart.innerHTML = `<div class="chart">
      ${ticks.map((v) => `<div class="gl" style="bottom:${(v / top) * 100}%"><span>${spend ? "$" + Number(v.toFixed(2)) : num(v)}</span></div>`).join("")}
      <div class="cols">${colList
        .map((c) => {
          const tip = `${label(c.b, true)} · ${plural(turns(c), "turn", "turns")} · ${money(c.cost)}\n${c.ok} succeeded first try, ${c.recovered} after retry, ${c.bad} failed, ${c.other} other`;
          const bars: [string, number][] = spend
            ? [["first", c.cost]]
            : [
                ["first", c.ok],
                ["ok", c.recovered],
                ["bad", c.bad],
                ["other", c.other],
              ];
          return `<button class="col" aria-label="${esc(tip)}" data-tip="${esc(tip)}" ${turns(c) ? "" : "disabled"}>
          ${bars
            .filter(([, v]) => v)
            .map(([k, v]) => `<i class="${k}" style="height:${(v / top) * 100}%"></i>`)
            .join("")}</button>`;
        })
        .join("")}</div></div>
      <div class="xaxis">${colList.map((c, i) => `<span class="${i % (2 * every) ? "" : "major"}">${i % every ? "" : esc(label(c.b))}</span>`).join("")}</div>
      <div class="legend">${legend}</div>
      <select aria-label="Show activity details for a ${rKey === "24h" ? "time" : "date"}">
        <option value="">Choose ${rKey === "24h" ? "an hour" : "a day"} for details</option>
        ${colList.map((c, i) => (turns(c) ? `<option value="${i}">${esc(label(c.b, true))} · ${plural(turns(c), "turn", "turns")} · ${money(c.cost)}</option>` : "")).join("")}
      </select>`;
    const buttons = chart.querySelectorAll<HTMLButtonElement>(".col");
    const picker = $<HTMLSelectElement>("select", chart)!;
    picker.onchange = () => {
      if (picker.value) buttons[Number(picker.value)].click();
      picker.value = "";
    };
    buttons.forEach((button, i) => {
      const c = colList[i];
      button.onclick = () => inspect("bucket", "Activity", button.dataset.tip!, c.b);
    });
    $("#turns-mode")!.setAttribute("aria-pressed", String(!spend));
    $("#spend-mode")!.setAttribute("aria-pressed", String(spend));
  }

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

  const board = tableBox(
    "Coworkers",
    `<th>Coworker</th><th class="num">Conversations</th><th class="num">Turns</th><th aria-label="Activity"></th><th class="num">Success</th><th class="num">Median turn</th><th class="num">After retry</th><th class="num">Spend</th><th class="num">People</th>`,
    rows
      .map(
        (x) => `<tr><td><a href="${esc(cw ? "/c/" + x.id : href(rKey, x.id))}">${who(x.id)}</a></td><td class="num">${num(x.conversations)}</td><td class="num">${num(x.turns)}</td>
        <td>${sparkline(a.buckets.map((b) => spark[x.id]?.[key(b)] || 0))}</td><td class="num">${pct(rate(x))}</td><td class="num">${span(x.p50)}</td>
        <td class="num">${num(x.recovered)}</td><td class="num">${money(x.cost)}</td><td class="num">${num(x.people)}</td></tr>`
      )
      .join("")
  );

  const toolCalls = a.tools[0]?.total;
  $<HTMLElement>("#analytics")!.innerHTML =
    hero +
    comparison +
    tiles +
    `<div class="panels">
    <section class="panel"><div class="row"><h2 class="grow">Activity</h2>
      <button id="turns-mode">Turns</button><button id="spend-mode">Spend</button></div>
      <div class="sub">${plural(t.turns, "turn", "turns")} · Success excludes cancelled and unfinished turns.</div>
      <div id="activity"></div></section>
    ${attention}
    <section class="panel wide roster"><h2>Coworkers</h2><div class="sub">${cw ? "Open coworker" : "Choose a coworker to filter the page"} · Median turn ${span(t.p50)} · p90 ${span(t.p90)}</div>${board}</section>
    </div>
    <details class="explore"><summary>Explore timing, triggers, channels and tools</summary><div class="panels">
    <section class="panel"><h2>When they work</h2><div class="sub">Turns by weekday and hour, in ${esc(a.tz)}.</div>${heatmap}</section>
    <section class="panel"><h2>What starts a turn</h2><div class="sub">Who or what asked.</div>${bars(a.triggers.map((x) => ({ label: esc(triggerNames[x.kind] || x.kind), n: x.n })))}</section>
    <section class="panel"><h2>Where</h2><div class="sub">Slack channels by turns; DMs are counted together.</div>
      ${bars(a.channels.map((x) => ({ label: esc(x.name), n: x.n })))}</section>
    <section class="panel"><h2>Coworkers asking coworkers</h2><div class="sub">Turns one coworker started for another: asked, mentioned or answered.</div>
      ${bars(
        a.pairs
          .filter((x) => !cw || x.asked === cw)
          .slice(0, 10)
          .map((x) => ({ label: `${who(x.asker)} → ${who(x.asked)}`, n: x.n }))
      )}</section>
    <section class="panel"><h2>Tools</h2><div class="sub">${toolCalls ? `${num(toolCalls)} calls in retained events only. Most used tools and their top callers:` : "The tools turns called."}</div>
      ${bars(a.tools.map((x) => ({ label: `<code>${esc(toolName(x.tool))}</code>`, sub: who(x.coworker), n: x.n })))}</section>
    <section class="panel"><h2>Longest and costliest turns</h2>${
      a.records
        .map(
          (x) =>
            `<a class="row" href="/conv/${x.conversation}">${x.record === "longest" ? "Longest" : "Costliest"} · ${who(x.coworker)} · ${x.record === "longest" ? span(x.seconds) : money(x.cost)}</a>`
        )
        .join("") || '<div class="empty">No finished turns.</div>'
    }</section>
    </div></details>`;

  $("#show-map")!.onclick = showNetwork;
  let current = 0;
  function showHighlight(): void {
    $(".recap h2")!.textContent = highlights[current].title;
    $(".recap p")!.textContent = highlights[current].detail;
    if (h) {
      $(".recap .flight")!.hidden = current !== 0;
      $("#replay")!.hidden = current !== 0;
    }
  }
  showHighlight();
  $("#next-highlight")?.addEventListener("click", () => {
    current = (current + 1) % highlights.length;
    showHighlight();
  });
  if (h)
    $("#replay")!.onclick = () => {
      modal(
        "Handoff replay",
        `<div class="ridge">${flight(h)}</div>
      <h3>${esc(question)}</h3><a class="row" href="/conv/${h.conversation}">${when(h.sent)} · ${who(h.asker)} asked ${who(h.asked)} ${icon("chevron-right")}</a>
      <a class="row" href="/conv/${h.parent}">${when(h.returned)} · Answer returned in ${span(h.returned - h.sent)} ${icon("chevron-right")}</a>`
      );
    };
  for (const x of issues) {
    $(`[data-issue="${x.kind}"]`)!.onclick = () => {
      if (x.kind !== "failed") return inspect(x.kind, x.title, x.note);
      modal(
        x.title,
        `<p class="sub">Top errors, linked to the latest visible turn for each.</p><div class="errs">
        ${a.errors.map((e) => `<a href="/conv/${e.conversation}"><span class="badge bad">${num(e.n)}</span><code>${esc(e.error || "no error recorded")}</code>${who(e.coworker)}</a>`).join("") || "No examples visible."}</div>`
      );
    };
  }
  $("#turns-mode")!.onclick = () => drawChart(false);
  $("#spend-mode")!.onclick = () => drawChart(true);
  drawChart(false);
}

function flight(h: NonNullable<AnalyticsResponse["highlight"]>): string {
  const avatar = (id: string) =>
    `<span>${pic(coworkerById(id)?.Picture) || esc(cwName(id).slice(0, 1))}</span>`;
  return `<div class="flight" aria-hidden="true">${avatar(h.asker)}
    <svg viewBox="0 0 200 72" fill="none" stroke="currentColor" stroke-width="2">
      <path d="M0 65Q100 -45 200 65" stroke-dasharray="4 5"/>
      <path class="plane" d="M-14 -9L15 0 -14 9 -8 0ZM-8 0H15" fill="var(--panel)" stroke-linejoin="round" transform="translate(100 10)"/>
    </svg>${avatar(h.asked)}</div>`;
}

const rate = (x: { succeeded: number; failed: number }): number | null =>
  x.succeeded + x.failed ? x.succeeded / (x.succeeded + x.failed) : null;

const tile = (v: string, k: string, extra = ""): string =>
  `<div class="tile"><div class="k">${k}</div><div class="v">${v}</div>${extra}</div>`;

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
function axis(max: number, minimum: number): number[] {
  const raw = Math.max(max, minimum) / 4;
  const p = 10 ** Math.floor(Math.log10(raw));
  const step = Math.max(minimum, [1, 2, 5, 10].map((m) => m * p).find((s) => s >= raw) ?? 1);
  return Array.from({ length: Math.ceil(Math.max(max, minimum) / step) + 1 }, (_, i) => i * step);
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
