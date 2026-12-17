import { coworkerById, state } from "./state";
import type {
  LightState,
  Status,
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

export const rootName = () => esc(coworkerById("tahoma")?.Name || "the root coworker");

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

export const BADGE_CLASSES: Record<string, string> = {
  succeeded: "ok",
  failed: "bad",
  running: "run",
  queued: "queued",
  cancelled: "",
};

// logo is a harness, sandbox, or service and its detail (model or image), if any: its logo in
// logos.svg, with the name as the tooltip, then the detail; or, when it has no logo, "opencode · glm-5".
export const logos: Record<string, string> = {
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

export async function apiText(path: string, signal: AbortSignal): Promise<string> {
  const r = await fetch(path, { signal });
  if (redirectToLoginIfOIDC(r)) {
    throw new Error("sign-in required");
  }
  const t = await r.text();
  if (!r.ok) {
    throw new Error(t || `HTTP ${r.status}`);
  }
  return t;
}

export async function api<T = unknown>(path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const r = await fetch(
    path,
    body === undefined
      ? { signal }
      : { signal, method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) }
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
