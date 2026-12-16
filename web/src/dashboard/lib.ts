import { state } from "./state";
import type {
  LightState,
  PagedResponse,
  Pager,
  Status,
  StatusCardData,
  StatusStop,
} from "./types";

export const $ = <T extends Element = HTMLElement>(s: string, root: ParentNode = document): T | null =>
  root.querySelector<T>(s);

const ESC_MAP: Record<string, string> = {
  "&": "&amp;",
  "<": "&lt;",
  ">": "&gt;",
  '"': "&quot;",
  "'": "&#39;",
};

export const esc = (s: unknown): string =>
  String(s ?? "").replace(/[&<>"']/g, (c) => ESC_MAP[c]);

// js quotes a value as a JS string for an inline handler: onclick="f(${js(x)})".
export const js = (s: unknown): string => esc(JSON.stringify(String(s ?? "")));

export const money = (n?: number | null): string =>
  "$" + (n || 0).toFixed((n || 0) >= 100 ? 0 : 2);

export const ago = (t?: number | null): string => {
  if (!t) return "never";
  const s = Date.now() / 1000 - t;
  if (s < 60) return "just now";
  if (s < 3600) return Math.floor(s / 60) + "m ago";
  if (s < 86400) return Math.floor(s / 3600) + "h ago";
  return Math.floor(s / 86400) + "d ago";
};

// span is a length of time in seconds, as 45s, 3m 20s or 2h 5m.
export const span = (s?: number | null): string =>
  s == null
    ? "–"
    : s < 60
      ? Math.round(s) + "s"
      : s < 3600
        ? Math.floor(s / 60) + "m " + Math.round(s % 60) + "s"
        : Math.floor(s / 3600) + "h " + Math.floor((s % 3600) / 60) + "m";

export const dur = (a?: number | null, b?: number | null): string =>
  a ? span((b || Date.now() / 1000) - a) : "";

export const onCtrlEnter = (el: EventTarget, fn: () => void): void =>
  el.addEventListener("keydown", (e) => {
    const ke = e as KeyboardEvent;
    if (ke.key === "Enter" && (ke.metaKey || ke.ctrlKey)) fn();
  });

export const tableBox = (label: string, head: string, body: string): string =>
  `<div class="table-scroll" role="region" aria-label="${esc(label)}" tabindex="0"><table><tr>${head}</tr>${body}</table></div>`;

const BADGE_CLASSES: Record<string, string> = {
  succeeded: "ok",
  failed: "bad",
  running: "run",
  queued: "queued",
  cancelled: "",
};

export const stateBadge = (s: string): string =>
  `<span class="badge ${BADGE_CLASSES[s] || ""}">${esc(s)}</span>`;

// pic is an <img> of a coworker's Slack picture from its link (Picture in /api/overview), or ""
// without one. no-referrer keeps the dashboard's address out of the request to Slack.
export const pic = (src?: string | null): string =>
  src ? `<img class="pic" src="${esc(src)}" alt="" referrerpolicy="no-referrer">` : "";

// logo is a harness, sandbox, or service and its detail (model or image), if any: its logo in
// logos.svg, with the name as the tooltip, then the detail; or, when it has no logo, "opencode · glm-5".
const logos: Record<string, string> = {
  claude: "claude",
  codex: "openai",
  e2b: "e2b",
  nitro: "aws",
  AWS: "aws",
  Tailscale: "tailscale",
};

export function logo(name: string, detail?: string | null): string {
  const id = logos[name];
  if (!id) return esc(name) + (detail ? " · " + esc(detail) : "");
  return (
    `<svg class="logo ${id}" role="img"><title>${esc(name)}</title><use href="/logos.svg#${id}"></use></svg>` +
    (detail ? " " + esc(detail) : "")
  );
}

// icon is the Lucide icon with this id in icons.svg, hidden from screen readers: the label beside
// it says what it means. cls is its class: "icon" beside a button's or link's label.
export const icon = (id: string, cls = "icon"): string =>
  `<svg class="${cls}" aria-hidden="true" focusable="false"><use href="/icons.svg#${id}"></use></svg>`;

export function redirectToLoginIfOIDC(r: Response): boolean {
  if (
    r.status === 401 &&
    (state.authMode === "oidc" || r.headers.get("X-Tahoma-Auth") === "oidc") &&
    !state.leaving
  ) {
    state.leaving = true;
    location.assign("/auth/login?next=" + encodeURIComponent(location.pathname + location.search));
    return true;
  }
  return false;
}

export async function apiText(path: string): Promise<string> {
  const r = await fetch(path);
  if (redirectToLoginIfOIDC(r)) {
    throw new Error("sign-in required");
  }
  const t = await r.text();
  if (!r.ok) {
    throw new Error(t || `HTTP ${r.status}`);
  }
  return t;
}

export async function api<T = unknown>(path: string, body?: unknown): Promise<T> {
  const r = await fetch(
    path,
    body === undefined
      ? {}
      : { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) }
  );
  if (redirectToLoginIfOIDC(r)) {
    throw new Error("sign-in required");
  }
  const t = await r.text();
  let j: unknown;
  try {
    j = JSON.parse(t);
  } catch {
    j = t;
  }
  if (!r.ok) {
    const errMsg =
      j && typeof j === "object" && "error" in j && typeof (j as { error: unknown }).error === "string"
        ? (j as { error: string }).error
        : t;
    throw new Error(errMsg);
  }
  return j as T;
}

// A conversation's status card (the Tahoma set_status tool): where its coworker says the work
// stands and what it needs from a person. A coworker wrote every word of it, so each goes on
// the page as text (el sets textContent), never as HTML: markup in a status shows as the
// characters it is. el is a new element with a class and a text.
export function el<K extends keyof HTMLElementTagNameMap>(
  tag: K,
  cls?: string,
  text?: unknown
): HTMLElementTagNameMap[K] {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text != null) e.textContent = String(text);
  return e;
}

// The lights, most urgent first; only they are colored: red, yellow, green.
export const lights: Record<LightState, string> = {
  stuck: "Stuck",
  waiting: "Waiting",
  moving: "Moving",
};

export const lightOf = (st?: Status | null): LightState =>
  st?.light && Object.hasOwn(lights, st.light) ? (st.light as LightState) : "moving";

// statusLight is the light alone, a dot named for those who can't see its color.
export function statusLight(st?: Status | null): HTMLSpanElement {
  const l = lightOf(st);
  const d = el("span", "light l-" + l);
  d.setAttribute("role", "img");
  d.setAttribute("aria-label", lights[l]);
  d.title = lights[l];
  return d;
}

// statusLine is the light and the headline, for a conversation in a list.
export function statusLine(st: Status): HTMLSpanElement {
  const s = el("span", "sline");
  s.append(statusLight(st), el("span", "", st.headline));
  return s;
}

// labeled is a line of the card: a quiet label, then the coworker's words.
export function labeled(cls: string, label: string, text: string): HTMLDivElement {
  const d = el("div", cls);
  d.append(el("span", "slabel", label), el("span", "", text));
  return d;
}

// waitFor is a wait in seconds as the card says it: 40m, 19h, 3d.
export const waitFor = (s: number): string =>
  s < 3600
    ? Math.max(1, Math.floor(s / 60)) + "m"
    : s < 86400
      ? Math.floor(s / 3600) + "h"
      : Math.floor(s / 86400) + "d";

// clock is unix time at as a time of day, with the day when it is not today.
export function clock(at: number): string {
  const d = new Date(at * 1000);
  const t = d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  if (d.toDateString() === new Date().toDateString()) return t;
  const y = new Date();
  y.setDate(y.getDate() - 1);
  return (
    (d.toDateString() === y.toDateString()
      ? "yesterday"
      : d.toLocaleDateString([], { month: "short", day: "numeric" })) +
    " " +
    t
  );
}

// clockAt is clock as said after a verb: "at 3:09 PM", "yesterday at 3:09 PM", "on Dec 3 at 3:09 PM".
export function clockAt(at: number): string {
  const c = clock(at);
  const k = c.search(/ \d+:\d/);
  if (k < 0) return "at " + c;
  const day = c.slice(0, k);
  return (day === "yesterday" ? day : "on " + day) + " at " + c.slice(k + 1);
}

export const via = (v?: string): string => (v === "web" ? "on Tahoma" : "in Slack");

// The steps of a card are open or closed as the reader last left them, on every card.
export const stepsShown = (): boolean => {
  try {
    return localStorage.getItem("card.steps") !== "hidden";
  } catch {
    return true;
  }
};

// stopsLine is a card's stops in equal columns: each a pip on the line, its title and detail.
export function stopsLine(stops: StatusStop[]): HTMLOListElement {
  const line = el("ol", "stops");
  line.style.setProperty("--stops", String(stops.length));
  for (const p of stops) {
    const st = ["done", "now", "next"].includes(p.state) ? p.state : "next";
    const li = el("li", "is-" + st);
    if (st === "now") li.setAttribute("aria-current", "step");
    const pip = el("span", "pip");
    pip.setAttribute("role", "img");
    pip.setAttribute("aria-label", st);
    li.append(pip, el("span", "stitle", p.title));
    if (p.sub) li.append(el("span", "ssub", p.sub));
    line.append(li);
  }
  return line;
}

// stepOf is where the work is among its stops, as "step 2 of 5", or "".
export function stepOf(stops?: StatusStop[]): string {
  if (!stops?.length) return "";
  const k = stops.findIndex((p) => p.state === "now");
  let lastDone = -1;
  if (k < 0) {
    for (let i = stops.length - 1; i >= 0; i--) {
      if (stops[i].state === "done") {
        lastDone = i;
        break;
      }
    }
  }
  return `step ${(k < 0 ? lastDone : k) + 1 || 1} of ${stops.length}`;
}

export interface StatusCardOptions {
  conv?: number;
  coworker?: string;
  slack?: boolean;
  where?: string;
  reply?: () => void;
}

// statusCard is a conversation's card as its page shows it (cardJSON in web.go), led by what
// it asks: its light and how long it has been so, then whom it needs and for what (else its
// headline), the headline under that, the stops, who answered its last ask or, while it still
// asks, who last replied, and the next step with who takes it. A card asking for a person has
// Reply, which writes to the coworker from the card (replyBox). With no card, one removed says
// it is done and what it last said.
export function statusCard(d: StatusCardData | null | undefined, o: StatusCardOptions = {}): HTMLDivElement | null {
  const st = d?.status;
  const now = Date.now() / 1000;
  if (!st) {
    const last = d?.status_last;
    if (!last) return null;
    const card = el("div", "ka full gone l-done");
    const km = el("div", "km");
    km.append(
      svgIcon("circle-check"),
      el("span", "st", "Done"),
      el("span", "", `· ${o.coworker || "The coworker"} cleared its card ${clockAt(last.at)}`)
    );
    card.append(km, el("div", "ks", "Last said: " + last.headline));
    const a = answered(d, last.at);
    if (a) card.append(a);
    return card;
  }
  const light = lightOf(st);
  const card = el("div", "ka full l-" + light);
  const km = el("div", "km");
  const since = d.status_since || d.status_at || 0;
  km.append(
    statusLight(st),
    el("span", "st", light === "moving" ? lights[light] : `${lights[light]} ${waitFor(now - since)}`)
  );
  if (light === "moving") km.append(el("span", "", "· updated " + ago(d.status_at)));
  const step = stepOf(st.stops);
  if (step) km.append(el("span", "", "· " + step));
  const r = el("span", "r");
  r.append(el("span", "", "since " + clock(since)));
  let toggle: HTMLButtonElement | undefined;
  if (st.stops?.length) {
    toggle = el("button", "lnk", stepsShown() ? "Hide steps" : "Show steps");
    toggle.type = "button";
    r.append(el("span", "", "·"), toggle);
  }
  km.append(r);
  card.append(km, el("div", "kl", st.needs || st.headline));
  if (st.needs && st.headline) card.append(el("div", "ks", st.headline));
  if (st.stops?.length && toggle) {
    const line = stopsLine(st.stops);
    line.hidden = !stepsShown();
    card.append(line);
    const btn = toggle;
    btn.onclick = () => {
      line.hidden = !line.hidden;
      try {
        localStorage.setItem("card.steps", line.hidden ? "hidden" : "shown");
      } catch {
        // storage disabled
      }
      btn.textContent = line.hidden ? "Show steps" : "Hide steps";
    };
  }
  if (!st.needs) {
    const a = answered(d, since);
    if (a) card.append(a);
  } else if (d.status_reply) {
    const x = d.status_reply;
    const q = el("div", "kq rep");
    q.append(
      svgIcon("message-square"),
      el("span", "", `${x.name} replied ${via(x.via)} ${clockAt(x.at)} · still waiting`)
    );
    card.append(q);
  }
  if (st.next || st.who) {
    const next = labeled("kn", "Next", st.next || "");
    if (st.who) next.append(el("span", "swho", st.who));
    card.append(next);
  }
  if (st.needs && (o.conv || o.reply)) {
    const act = el("div", "kact");
    const b = el("button", "primary", "Reply");
    b.type = "button";
    // o.reply, on a page with a reply box of its own, goes to that box; otherwise the card opens
    // one. Each box closes itself only: a send that finishes after Cancel leaves a box opened since.
    b.onclick =
      o.reply ||
      (() => {
        const box = replyBox(o, () => box.replaceWith(act));
        act.replaceWith(box);
        box.querySelector("textarea")?.focus();
      });
    act.append(b);
    card.append(act);
  }
  return card;
}

// answered is the card's line that says who answered its last ask, when that was at or after
// unix time after (a minute's slack: the card that followed the answer was set as it came).
export function answered(d: StatusCardData | null | undefined, after: number): HTMLDivElement | null {
  const a = d?.status_answer;
  if (!a || a.at + 60 < after) return null;
  const q = el("div", "kq");
  q.append(
    svgIcon("circle-check"),
    el(
      "span",
      "",
      "Nobody is needed now. " +
        (a.name
          ? `${a.name} answered ${via(a.via)} ${clockAt(a.at)}, after ${waitFor(Math.max(60, a.at - a.since))}.`
          : `It needed ${a.needs.replace(/[.\s]+$/, "")}, until ${clockAt(a.at)}.`)
    )
  );
  return q;
}

// replyBox writes to a conversation's coworker from its card, as the page's own composer does:
// the words go to the coworker as the signed-in person's turn and, when the conversation is a
// Slack thread, into the thread with their name (postWebReply in web.go). close puts the card
// back as it was.
export function replyBox(o: StatusCardOptions, close: () => void): HTMLDivElement {
  const box = el("div", "kreply");
  const kh = el("div", "kh");
  const ta = el("textarea");
  const send = el("button", "primary", "Send");
  const who = el("b", "", o.coworker || "the coworker");
  kh.append(
    el("span", "", "Reply to "),
    who,
    el("span", "", o.slack ? `· it goes in the Slack thread too, in ${o.where || "Slack"}` : "")
  );
  const cancel = el("button", "lnk", "Cancel");
  cancel.type = send.type = "button";
  kh.append(cancel);
  ta.rows = 2;
  ta.placeholder = "Your answer…";
  ta.setAttribute("aria-label", "Reply to " + who.textContent);
  const kw = el("div", "kw");
  kw.append(ta, send);
  box.append(kh, kw);
  cancel.onclick = close;
  let busy = false;
  const submit = async () => {
    const text = ta.value.trim();
    if (!text || busy) return;
    busy = true;
    send.disabled = true;
    try {
      const r = await api<{ posted?: boolean }>("/api/chat", {
        conversation: o.conv,
        text,
        slack: !!o.slack,
      });
      toast(
        r.posted
          ? `Sent to ${who.textContent}, and posted in the Slack thread.`
          : o.slack
            ? `Sent to ${who.textContent}. It couldn't be posted in Slack.`
            : `Sent to ${who.textContent}.`
      );
      // Words written while it was sending are kept: the box closes only if it holds just
      // what was sent.
      if (ta.value.trim() === text) close();
    } catch (e) {
      toast("Not sent: " + errorMessage(e), 6000);
    } finally {
      busy = false;
      send.disabled = false;
    }
  };
  send.onclick = submit;
  onCtrlEnter(ta, submit);
  ta.addEventListener("keydown", (e) => {
    if (e.key === "Escape") close();
  });
  return box;
}

// svgIcon is icon() as an element.
export function svgIcon(id: string): Node {
  const t = document.createElement("template");
  t.innerHTML = icon(id);
  return t.content.firstChild!;
}

export interface ModalOptions {
  cls?: string;
  labelBy?: string;
  label?: string;
  page?: string;
  onClose?: () => void;
}

export function openModal(
  html: string,
  { cls = "", labelBy, label, page, onClose }: ModalOptions = {}
): HTMLDialogElement {
  const m = el("dialog", cls ? "modal " + cls : "modal");
  if (labelBy) m.setAttribute("aria-labelledby", labelBy);
  if (label) m.setAttribute("aria-label", label);
  if (page != null) m.dataset.page = page;
  m.innerHTML = html;
  document.body.append(m);
  m.addEventListener("close", () => {
    m.remove();
    onClose?.();
  });
  m.showModal();
  return m;
}

export function toast(msg: string, ms?: number): void {
  const d = el("div", "toast", msg);
  ($("dialog[open]>div") || document.body).append(d);
  setTimeout(() => d.remove(), ms || 3500);
}

export function errorMessage(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

// later(f) runs f once typing pauses.
export const later = (f: () => void): (() => void) => {
  let t: ReturnType<typeof setTimeout> | undefined;
  return () => {
    if (t !== undefined) clearTimeout(t);
    t = setTimeout(f, 250);
  };
};

// A list's Load more button (pager) clicks itself once it is in view.
export const loadVisible = (): void => {
  document.querySelectorAll<HTMLButtonElement>("button.more").forEach((b) => {
    if (b.getBoundingClientRect().top < innerHeight) b.click();
  });
};

export function initLib(): void {
  addEventListener("scroll", loadVisible, { passive: true });
}

// On phones each record wraps into labeled fields. Use the live headings so filtered
// tables (such as a single coworker's audit log) keep the correct labels.
export function labelRecords(root: ParentNode): void {
  for (const table of root.querySelectorAll<HTMLTableElement>(".table-scroll table")) {
    const [header, ...rows] = Array.from(table.rows);
    if (!header) continue;
    table.classList.add("records");
    for (const row of rows) {
      for (const cell of Array.from(row.cells)) {
        if (cell.colSpan === 1) cell.dataset.label = header.cells[cell.cellIndex]?.textContent ?? "";
      }
    }
  }
}

const pagers = new WeakMap<Element, Pager<unknown>>();

export function getPager(container: Element | null): Pager<unknown> | undefined {
  return container ? pagers.get(container) : undefined;
}

// pager shows a list in container a page at a time. url(next) is the address of the page after
// cursor next (undefined for the first); the API answers {rows, next}, with next "" after
// the last page. show(rows) is the HTML of all the rows loaded; after(container, rows), if given,
// runs once they are on the page, to fill in what must not go through HTML.
export function pager<T>(
  container: HTMLElement,
  url: (next: string | undefined) => string,
  show: (rows: T[]) => string,
  empty: string,
  after?: (container: HTMLElement, rows: T[]) => void
): Pager<T> {
  const p: Pager<T> = {
    rows: [],
    next: undefined,
    pages: 0,
    busy: false,
    refresh: async () => {},
    draw: () => {},
  };
  pagers.set(container, p as Pager<unknown>);

  async function more(): Promise<void> {
    if (p.busy || p.next === "") return;
    p.busy = true;
    try {
      const pg = await api<PagedResponse<T>>(url(p.next));
      if (pagers.get(container) !== (p as Pager<unknown>)) return; // a newer list (another filter) has container now
      p.rows.push(...(pg.rows || []));
      p.next = pg.next;
      p.pages++;
    } catch (e) {
      toast(errorMessage(e));
      return;
    } finally {
      p.busy = false;
    }
    p.draw();
  }

  // refresh reads again as many pages from the top as are loaded: rows that changed or left
  // the filter show it, and new rows push the oldest out at the end, where Load more resumes.
  p.refresh = async () => {
    if (p.busy || !p.pages) return;
    p.busy = true;
    const rows: T[] = [];
    let next: string | undefined;
    try {
      for (let i = 0; i < p.pages && next !== ""; i++) {
        const pg = await api<PagedResponse<T>>(url(next));
        rows.push(...(pg.rows || []));
        next = pg.next;
      }
    } catch {
      return;
    } finally {
      p.busy = false;
    }
    if (pagers.get(container) !== (p as Pager<unknown>)) return;
    p.rows = rows;
    p.next = next;
    p.draw();
  };

  p.draw = () => {
    // A redraw replaces the table, so keep its sideways scroll and keyboard focus.
    const t = $<HTMLElement>(".table-scroll", container);
    const left = t?.scrollLeft || 0;
    const focused = !!t && t === document.activeElement;
    container.innerHTML = p.rows.length
      ? show(p.rows) + (p.next ? `<button class="more">Load more</button>` : "")
      : p.next === ""
        ? empty
        : "";
    const nt = $<HTMLElement>(".table-scroll", container);
    if (nt) {
      labelRecords(container);
      nt.scrollLeft = left;
      if (focused) nt.focus({ preventScroll: true });
    }
    const b = $<HTMLButtonElement>("button.more", container);
    if (b) {
      b.onclick = () => void more();
      loadVisible();
    }
    after?.(container, p.rows);
  };

  void more();
  return p;
}

export const coworkerSelect = (id: string, cur: string): string =>
  `<select id="${id}"><option value="">All coworkers</option>${state.coworkers
    .map((c) => `<option value="${esc(c.ID)}" ${c.ID === cur ? "selected" : ""}>${esc(c.Name)}</option>`)
    .join("")}</select>`;
