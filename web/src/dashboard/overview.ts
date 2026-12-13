// The overview leads with who is needed: each stuck or waiting card is a row in "Needs a
// person", the longest wait first, with Reply (replyBox, lib.ts) and its Slack thread. Then what
// operators must fix, the work that is moving, and the coworkers, a card each. Every word a
// coworker wrote goes on the page as text (el), as on the card (statusCard, lib.ts).

import { newCoworker } from "./coworker";
import {
  $,
  ago,
  api,
  clock,
  el,
  labeled,
  lightOf,
  lights,
  money,
  replyBox,
  statusLight,
  waitFor,
} from "./lib";
import { coworkerById, state } from "./state";
import type {
  BoardRow,
  CoworkerSummary,
  OverviewResponse,
  OverviewTotals,
  Problem,
  StatusStop,
} from "./types";
import { plainTitle } from "./words";

const cwStates: Record<string, (c: CoworkerSummary) => boolean> = {
  running: (c) => c.State === "running",
  queued: (c) => c.State === "queued",
  idle: (c) => c.State === "idle",
  paused: (c) => c.State === "paused",
  failed: (c) => c.Failed24h > 0,
  flagged: (c) => c.Flagged > 0,
};

const segTrack = (stops: StatusStop[]): HTMLSpanElement => {
  const seg = el("span", "seg");
  seg.setAttribute("aria-hidden", "true");
  for (const p of stops)
    seg.append(el("i", p.state === "done" ? "d" : p.state === "now" ? "n" : ""));
  return seg;
};

// stopNow is the stop the work is at, as "Approve · 3 of 5", or "".
function stopNow(stops?: StatusStop[]): string {
  if (!stops?.length) return "";
  let k = stops.findIndex((p) => p.state === "now");
  if (k < 0) {
    let lastDone = -1;
    for (let i = stops.length - 1; i >= 0; i--) {
      if (stops[i].state === "done") {
        lastDone = i;
        break;
      }
    }
    k = Math.max(0, lastDone);
  }
  return `${stops[k].title} · ${k + 1} of ${stops.length}`;
}

const cwFace = (id: string, name: string): HTMLSpanElement => {
  const s = el("span", "cw");
  const src = coworkerById(id)?.Picture;
  if (src) {
    const i = el("img", "pic");
    i.src = src;
    i.alt = "";
    i.referrerPolicy = "no-referrer";
    s.append(i);
  }
  s.append(el("span", "", name));
  return s;
};

// needRow is a stuck or waiting card in "Needs a person": how long it has waited, whom it needs
// for what (its headline when it names nobody), where its stops stand, its coworker, and Reply
// and its Slack thread. The reply box opens under the row.
function needRow(r: BoardRow): HTMLDivElement {
  const st = r.Status;
  const light = lightOf(st);
  const row = el("div", "kr l-" + light);
  const since = r.StatusSince || r.StatusAt;
  row.dataset.id = String(r.ID);
  const ph = el("span", "st");
  ph.append(statusLight(st), el("span", "", `${lights[light]} ${waitFor(Date.now() / 1000 - since)}`));
  const what = el("a", "what");
  what.href = "/conv/" + r.ID;
  what.append(
    el("b", "", st.needs || st.headline),
    el("span", "t2", st.needs ? st.headline : plainTitle(r.Title) || "")
  );
  const kt = el("span", "kt");
  if (st.stops?.length) kt.append(segTrack(st.stops), el("span", "", stopNow(st.stops)));
  const goWrap = el("span", "go");
  if (st.needs) {
    const b = el("button", "primary", "Reply");
    b.type = "button";
    b.onclick = () => {
      if (row.nextElementSibling?.classList.contains("kreply")) {
        row.nextElementSibling.querySelector<HTMLTextAreaElement>("textarea")?.focus();
        return;
      }
      const box = replyBox(
        { conv: r.ID, coworker: r.Name, slack: r.InSlack, where: r.SlackWhere },
        () => box.remove()
      );
      row.after(box);
      box.querySelector<HTMLTextAreaElement>("textarea")?.focus();
    };
    goWrap.append(b);
  }
  if (r.SlackLink) {
    const a = el("a", "slk", st.needs ? "or in Slack ›" : "Open in Slack ›");
    a.href = r.SlackLink;
    a.target = "_blank";
    a.rel = "noopener noreferrer";
    goWrap.append(a);
  }
  row.append(ph, what, kt, cwFace(r.Coworker, r.Name), goWrap);
  return row;
}

// movingCard is a card with work going on: its headline, where its stops stand, and what is next.
function movingCard(r: BoardRow): HTMLAnchorElement {
  const st = r.Status;
  const a = el("a", "ka l-moving");
  a.href = "/conv/" + r.ID;
  const km = el("div", "km");
  const right = el("span", "r");
  km.append(statusLight(st), el("span", "st", "Moving"), el("span", "", "· updated " + ago(r.StatusAt)));
  right.append(cwFace(r.Coworker, r.Name));
  km.append(right);
  a.append(km, el("div", "kl", st.headline));
  const kt = el("div", "kt");
  if (st.stops?.length) kt.append(segTrack(st.stops), el("span", "", stopNow(st.stops)));
  else kt.append(el("span", "", plainTitle(r.Title) || ""));
  a.append(kt);
  if (st.next) {
    const n = labeled("kn one", "Next", st.next);
    if (st.who) n.append(el("span", "swho", st.who));
    a.append(n);
  }
  return a;
}

// operatorItems is what someone who runs Tahoma must look at: the open problems Tahoma
// found in failed turns, turns flagged for a credential, coworkers whose Slack app is not
// working, and turns that failed in the last day, each linked to where it is dealt with.
function operatorItems(
  cws: CoworkerSummary[],
  t: OverviewTotals,
  problems?: Problem[]
): Array<[string, string]> {
  const items: Array<[string, string]> = [];
  const plural = (n: number, one: string, many: string) => `${n} ${n === 1 ? one : many}`;
  const times = (n: number) => (n === 1 ? "once" : n === 2 ? "twice" : n + " times");
  const detail = (p: Problem) =>
    p.Kind === "stalled"
      ? plural(p.Failures, "turn", "turns") + " waiting to start"
      : p.Kind === "disk_low"
        ? `${p.Failures}% used`
        : "Happened " + times(p.Failures) + " since " + clock(p.OpenedAt);
  for (const p of problems || [])
    items.push([p.Href, `${p.Words}. ${detail(p)}. Whose move: ${p.Whose}.`]);
  if (t.flagged)
    items.push(["/runs/flagged", plural(t.flagged, "turn was", "turns were") + " flagged for a credential"]);
  for (const c of cws)
    if (c.Slack === "needs_reinstall") items.push(["/c/" + c.ID, `${c.Name}'s Slack app needs reinstalling`]);
  if (t.failed24h)
    items.push(["/runs/failed", plural(t.failed24h, "turn", "turns") + " failed in the last 24 hours"]);
  return items;
}

const STATE_CARD_WORDS: Record<string, string> = {
  running: "At work",
  queued: "Starting",
  paused: "Paused",
};

// coworkerCard is a coworker as a small card: its picture, name and state, then what it is
// working on or when it last worked and, at its foot, its turns that failed in the last day
// and those flagged for a credential that no one has marked reviewed, however old.
function coworkerCard(c: CoworkerSummary): HTMLAnchorElement {
  const a = el("a", "cwc " + c.State);
  a.href = "/c/" + c.ID;
  const h = el("div", "h");
  if (c.Picture) {
    const i = el("img", "pic");
    i.src = c.Picture;
    i.alt = "";
    i.referrerPolicy = "no-referrer";
    h.append(i);
  } else {
    h.append(el("span", "pic ini", [...(c.Name || c.ID)][0]?.toUpperCase() || ""));
  }
  const word = STATE_CARD_WORDS[c.State] || "Idle";
  const dot = el("span", "dot " + c.State);
  const st = el("span", "st");
  st.append(dot, word);
  h.append(el("span", "nm", c.Name || c.ID), st);
  const what =
    c.State === "running"
      ? plainTitle(c.Doing) || "Working"
      : c.State === "queued"
        ? "About to start"
        : c.State === "paused"
          ? "Paused: it takes no turns until someone resumes it."
          : c.LastActive
            ? "Last worked " + ago(c.LastActive)
            : "It hasn't worked yet.";
  const w = el("div", "w", what);
  w.title = what;
  a.append(h, w);
  const tags: Array<[string, string]> = [];
  if (c.Failed24h)
    tags.push([
      `${c.Failed24h} failed in 24h`,
      `${c.Failed24h} turn${c.Failed24h === 1 ? "" : "s"} failed in the last 24 hours`,
    ]);
  if (c.Flagged)
    tags.push([
      `${c.Flagged} flagged`,
      `${c.Flagged} turn${c.Flagged === 1 ? " was" : "s were"} flagged for a credential and not yet reviewed`,
    ]);
  if (tags.length) {
    const f = el("div", "f");
    f.append(
      ...tags.map(([t, long]) => {
        const g = el("span", "tag bad", t);
        g.title = long;
        return g;
      })
    );
    a.append(f);
  }
  return a;
}

function section(title: string, ...kids: Node[]): HTMLElement {
  const s = el("section", "ovs");
  const h = el("h2", "", title);
  s.append(h, ...kids);
  return s;
}

export async function overview(): Promise<void> {
  const n = state.navs;
  // Refreshing redraws what changed, never the filter someone is typing in or a reply being written.
  $<HTMLElement>("#main")!.innerHTML = `<h1>Overview</h1><dl class="facts" id="facts">
      <div><dt>Pending requests</dt><dd id="requests">—</dd></div>
      <div><dt>Working now</dt><dd id="working">—</dd></div>
      <div><dt>Turns · 24h</dt><dd id="turns24">—</dd></div>
      <div><dt>Cost · 24h</dt><dd id="cost24">—</dd></div>
    </dl>
    <div id="needs"></div><div id="ops"></div><div id="moving"></div>
    <section class="ovs"><div class="directory"><h2>Coworkers <span id="matches" role="status"></span></h2>
    <div class="filters"><input id="ovq" type="search" placeholder="Filter coworkers…" aria-label="Filter coworkers" title="Search by name, harness, model, sandbox or current work">
      <select id="ovst" aria-label="Coworkers in a state"><option value="">Any state</option><option value="running">Running</option><option value="queued">Queued</option>
        <option value="idle">Idle</option><option value="paused">Paused</option><option value="failed">Failed in 24h</option><option value="flagged">Credential flagged</option></select></div></div>
    <div id="cards"></div></section>`;

  let cws: CoworkerSummary[] = [];
  const drawn: Record<string, string> = {};
  // put replaces what is in place id when key has changed since it was last drawn.
  const put = (id: string, key: string, make: () => Node[]) => {
    if (drawn[id] !== key) {
      drawn[id] = key;
      $<HTMLElement>("#" + id)?.replaceChildren(...make());
    }
  };

  const draw = () => {
    const q = ($<HTMLInputElement>("#ovq")?.value || "").trim().toLowerCase();
    const st = cwStates[$<HTMLSelectElement>("#ovst")?.value || ""];
    const shown = cws.filter(
      (c) =>
        (!st || st(c)) &&
        [c.Name, c.Harness, c.Model, c.TurnModel, c.Sandbox, c.Doing]
          .join(" ")
          .toLowerCase()
          .includes(q)
    );
    const count = $("#matches")!;
    const label = shown.length === cws.length ? String(cws.length) : `${shown.length} of ${cws.length}`;
    if (count.textContent !== label) count.textContent = label;
    put("cards", JSON.stringify([shown, Math.floor(Date.now() / 60000)]), () => {
      if (!shown.length) {
        const empty = el("div", "empty", cws.length ? "No matching coworkers. " : "No coworkers yet. ");
        const action = el("button", "", cws.length ? "Clear filters" : "New coworker");
        action.onclick = cws.length ? () => {
          ovq!.value = ovst!.value = "";
          draw();
          ovq!.focus();
        } : newCoworker;
        empty.append(action);
        return [empty];
      }
      const d = el("div", "cwgrid");
      d.append(...shown.map(coworkerCard));
      return [d];
    });
  };

  const load = async () => {
    const ov = await api<OverviewResponse>("/api/overview");
    const t = ov.totals || {};
    if (n !== state.navs) return;
    if (ov.auth) state.authMode = ov.auth;
    cws = ov.coworkers || [];
    const board = ov.board || [];
    const minute = Math.floor(Date.now() / 60000);
    const needs = board
      .filter((r) => lightOf(r.Status) !== "moving")
      .sort((a, b) => (a.StatusSince || a.StatusAt) - (b.StatusSince || b.StatusAt));
    const moving = board.filter((r) => lightOf(r.Status) === "moving");
    const ops = operatorItems(cws, t, ov.problems);
    // Every stuck or waiting card is an ask, counted from the board's totals: the board lists
    // only each light's newest.
    const bt = ov.board_totals || {};
    const asked = (bt.stuck || 0) + (bt.waiting || 0);
    const working = cws.filter((c) => c.State === "running").length;
    const requests = $("#requests")!;
    requests.textContent = String(asked);
    requests.className = asked ? "warn" : "ok";
    $("#working")!.textContent = `${working} of ${cws.length}`;
    $("#turns24")!.textContent = (t.runs24h || 0).toLocaleString();
    $("#cost24")!.textContent = money(t.cost24h);
    // A row with its reply box open is kept as it is, the draft and its focus too, while the
    // rows around it update; it stays, at the top, even once its card is answered.
    const box = $<HTMLElement>("#needs .kreply");
    const held = box?.previousElementSibling as HTMLElement | null | undefined;
    const focus = document.activeElement;
    put("needs", JSON.stringify([needs, minute, asked, ops.length > 0, held?.dataset.id]), () => {
      if (!needs.length && !held)
        return ops.length ? [] : [el("p", "quiet", "No requests or issues need your attention.")];
      const list = el("div", "krs");
      if (held && box && !needs.some((r) => String(r.ID) === held.dataset.id))
        list.append(held, box);
      for (const r of needs)
        list.append(...(held && box && String(r.ID) === held.dataset.id ? [held, box] : [needRow(r)]));
      const more = asked - needs.length;
      return [
        section(
          "Needs a person",
          list,
          ...(more > 0 ? [el("p", "sub", `${more} older not listed here`)] : [])
        ),
      ];
    });
    if (box && focus && box.contains(focus) && document.activeElement !== focus) {
      const ta = focus as HTMLTextAreaElement;
      const a = ta.selectionStart;
      const b = ta.selectionEnd;
      ta.focus();
      if (a != null && b != null) ta.setSelectionRange(a, b);
    }
    put("ops", JSON.stringify(ops), () => {
      if (!ops.length) return [];
      const strip = el("section", "ops");
      const h = el("h2", "", "For operators");
      const ul = el("ul");
      for (const [href, text] of ops) {
        const li = el("li");
        const a = el("a", "", text);
        a.href = href;
        li.append(a);
        ul.append(li);
      }
      strip.append(h, ul);
      return [strip];
    });
    put("moving", JSON.stringify([moving, minute, bt.moving]), () => {
      if (!moving.length) return [];
      const grid = el("div", "kgrid");
      const more = (bt.moving || 0) - moving.length;
      grid.append(...moving.map(movingCard));
      return [
        section(
          "Moving",
          grid,
          ...(more > 0 ? [el("p", "sub", `${more} older not listed here`)] : [])
        ),
      ];
    });
    draw();
  };

  const ovq = $<HTMLInputElement>("#ovq");
  const ovst = $<HTMLSelectElement>("#ovst");
  if (ovq) ovq.oninput = draw;
  if (ovst) ovst.onchange = draw;
  await load();
  if (n === state.navs && !state.leaving) {
    let onboarded = false;
    try {
      onboarded = !!sessionStorage.getItem("tahoma_onboarded");
    } catch {
      // storage disabled
    }
    if (!onboarded && cws.length <= 1 && cws.every((c) => c.ID === "tahoma")) {
      try {
        sessionStorage.setItem("tahoma_onboarded", "1");
      } catch {
        // storage disabled
      }
      if (!$("dialog[open]")) newCoworker();
    }
  }
  if (n === state.navs) {
    state.timer = setInterval(() => {
      if (!document.hidden && !state.leaving) void load();
    }, 3000);
  }
}
