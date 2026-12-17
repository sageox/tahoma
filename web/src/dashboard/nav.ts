import type { ComponentType } from "react";
import { analytics } from "./analytics";
import { conversation } from "./conversation";
import { coworker, newCoworker } from "./coworker";
import { drawCoworkers, groupDialog } from "./groups";
import { $, ago, api, errorMessage, esc, icon, later, openModal, pic } from "./lib";
import { skills } from "./skills";
import { cleanup, coworkerById, state } from "./state";
import { pickTheme } from "./theme";
import type { ConversationListItem, OverviewResponse } from "./types";
import { plainTitle, stateWord } from "./words";

export function setNavigation(open: boolean): void {
  $("nav")?.classList.toggle("open", open);
  const toggle = $<HTMLButtonElement>("#navtoggle");
  if (toggle) {
    toggle.setAttribute("aria-expanded", String(open));
    toggle.textContent = open ? "Close" : "Menu";
  }
  const navBox = $<HTMLElement>("#navigation");
  if (
    !open &&
    matchMedia("(max-width:760px)").matches &&
    navBox?.contains(document.activeElement)
  ) {
    toggle?.focus();
  }
}

type PageHandler = (parts: string[], q: URLSearchParams, initial?: OverviewResponse) => Promise<void>;

// A route can own #main or just one tab. Navigation unmounts it in cleanup().
export async function reactPage<P extends object>(
  el: HTMLElement,
  module: Promise<{ default: ComponentType<P> }>,
  props: P
): Promise<void> {
  const n = state.navs;
  const [{ default: Page }, { createElement }, { createRoot }] = await Promise.all([
    module, import("react"), import("react-dom/client"),
  ]);
  if (n !== state.navs || state.leaving) return;
  state.root = createRoot(el);
  state.root.render(createElement(Page, props));
}

const turns: PageHandler = (p, q) =>
  reactPage($("#main")!, import("./runs"), {
    base: "/" + p[0], runState: p[1] || "", coworker: q.get("coworker") || "",
  });

// The pages, by the first part of their path: /runs/failed?coworker=finch is the Turns page
// for failed turns of finch, as is /turns/failed?coworker=finch. Tahoma serves the
// dashboard at each of these paths (web.go).
const pages: Record<string, PageHandler> = {
  "": (_, __, initial) => reactPage($("#main")!, import("./overview"), { initial }),
  c: (p) => coworker(p[1], p[2] || "conversations", p[3]),
  conv: (p) => conversation(+p[1]),
  runs: turns,
  turns,
  analytics: (p, q) => analytics(p[1], q.get("coworker") || ""),
  audit: () => reactPage($("#main")!, import("./audit"), {}),
  skills: () => skills(),
  settings: () => reactPage($("#main")!, import("./settings"), {}),
};

export async function nav(): Promise<void> {
  const n = ++state.navs;
  state.leaving = false;
  setNavigation(false);
  const parts = location.pathname.slice(1).split("/");
  const section = parts[0] === "turns" ? "runs" : parts[0] || "overview"; // /turns is /runs's other name
  document
    .querySelectorAll<HTMLAnchorElement>("#mainnav a")
    .forEach((a) => {
      const current = a.dataset.r === section;
      a.classList.toggle("on", current);
      if (current) a.setAttribute("aria-current", "page");
      else a.removeAttribute("aria-current");
    });
  cleanup();
  const initial = await sidebar().catch(() => undefined);
  if (n !== state.navs || state.leaving) return;
  try {
    if (Object.hasOwn(pages, parts[0]))
      await pages[parts[0]](parts, new URLSearchParams(location.search), initial);
  } catch (e) {
    if (n === state.navs)
      $<HTMLElement>("#main")!.innerHTML = `<div class="empty">${esc(errorMessage(e))}</div>`;
  }
}

// go shows the page at path, such as /conv/12, as following a link to it does.
// Paths outside the classic dashboard's pages map (such as /studio) load as their own document.
export function go(path: string): void {
  const section = String(path || "").split(/[?#]/, 1)[0].split("/")[1] || "";
  if (!Object.hasOwn(pages, section)) {
    location.assign(path);
    return;
  }
  if (path !== location.pathname + location.search) history.pushState(null, "", path);
  void nav();
}

interface JumpItem {
  lead: string;
  name: string;
  id?: string;
  sub?: string;
  text: string;
  open: () => void;
}

// jump lists the pages, the coworkers and the sidebar's actions in a box. Typing keeps those
// whose name, ID or group holds each word typed, those whose name starts with what is typed
// first, and, once typing pauses, lists after them the conversations whose title holds what is
// typed, latest turn first. The arrow keys or the pointer pick one; Enter or a click opens it.
export function jump(): void {
  const group = (id: number) => state.groups.find((g) => g.ID === id)?.Name || "";
  // lead is what goes before the name: an icon, or a coworker's dot and picture; sub goes after
  // it, at the right.
  const rawItems: Array<Omit<JumpItem, "text">> = [
    ...[...document.querySelectorAll<HTMLAnchorElement>("#mainnav a")].map((a) => ({
      lead: $("svg", a)?.outerHTML || "",
      name: a.textContent || "",
      open: () => go(a.pathname),
    })),
    ...[...state.coworkers]
      .sort((a, b) => a.Name.localeCompare(b.Name))
      .map((c) => ({
        lead: `<span class="dot ${esc(c.State)}"></span>${pic(c.Picture)}`,
        name: c.Name,
        id: c.ID,
        sub: [stateWord(c.State), group(c.Group)].filter(Boolean).join(" · "),
        open: () => go("/c/" + c.ID),
      })),
    { lead: icon("plus"), name: "New coworker", open: newCoworker },
    { lead: icon("plus"), name: "New group", open: () => groupDialog() },
    { lead: icon("palette"), name: "Theme", open: pickTheme },
  ];
  const items: JumpItem[] = rawItems.map((x) => ({
    ...x,
    text: [x.name, x.id, x.sub].join(" ").toLowerCase(),
  }));

  const m = openModal(
    `<div><input role="combobox" aria-label="Jump to" aria-controls="jumplist" aria-expanded="true" aria-autocomplete="list"
    autocomplete="off" spellcheck="false" placeholder="Jump to a page, coworker or conversation…"><div role="listbox" id="jumplist" aria-label="Matches"></div></div>`,
    { cls: "jump", label: "Jump to" }
  );
  const q = $<HTMLInputElement>("input", m)!;
  const list = $<HTMLElement>("#jumplist", m)!;

  // convs are the conversations Tahoma last found; failed is why its last search failed, and
  // waiting whether what is typed now is still to be searched. edits counts the field's changes.
  let shown: JumpItem[] = [];
  let at = 0;
  let convs: JumpItem[] = [];
  let edits = 0;
  let failed = "";
  let waiting = false;

  const pick = (i: number) => {
    at = (i + shown.length) % shown.length;
    list
      .querySelectorAll("[role=option]")
      .forEach((o, j) => o.setAttribute("aria-selected", String(j === at)));
    q.setAttribute("aria-activedescendant", "jump" + at);
  };

  // draw(true) leaves the pick on the match it was on, if that is still listed: a person who
  // moved it keeps it when conversations arrive below.
  const draw = (keep = false) => {
    const was = keep ? shown[at] : undefined;
    const t = q.value.trim().toLowerCase();
    const words = t.split(/\s+/);
    const has = (x: JumpItem) => words.every((w) => x.text.includes(w));
    shown = items
      .filter(has)
      .sort((a, b) => Number(b.text.startsWith(t)) - Number(a.text.startsWith(t)))
      .concat(t ? convs.filter(has) : []);
    list.innerHTML =
      shown
        .map(
          (x, i) =>
            `<div role="option" id="jump${i}" data-i="${i}"><span class="lead">${x.lead}</span><span class="name">${esc(x.name)}</span><span class="sub">${esc(x.sub)}</span></div>`
        )
        .join("") +
      (failed
        ? `<div class="sub">Couldn't search conversations: ${esc(failed)}</div>`
        : shown.length
          ? ""
          : `<div class="sub">${waiting ? "Searching conversations…" : "Nothing matches."}</div>`);
    if (shown.length) pick(Math.max(0, was ? shown.indexOf(was) : 0));
    else q.removeAttribute("aria-activedescendant");
  };

  // An answer is used only if the field hasn't been edited since its search started, so the list
  // and a failure always concern what is typed now. Until one comes, the conversations found
  // before stay listed while they still match.
  const search = later(async () => {
    const t = q.value.trim();
    const n = edits;
    if (!m.isConnected) return; // closed before typing paused
    let r: { rows?: ConversationListItem[]; error?: string } = { rows: [] };
    if (t) {
      try {
        r = await api<{ rows?: ConversationListItem[] }>(
          "/api/conversations?" + new URLSearchParams({ q: t })
        );
      } catch (e) {
        r = { error: errorMessage(e) };
      }
    }
    if (n !== edits) return;
    convs = (r.rows || []).map((c) => ({
      lead: icon("message-square"),
      name: plainTitle(c.Title) || "(untitled)",
      text: (c.Title + " " + plainTitle(c.Title)).toLowerCase(),
      sub: `${coworkerById(c.Coworker)?.Name || c.Coworker} · ${ago(c.Updated)}`,
      open: () => go("/conv/" + c.ID),
    }));
    failed = r.error || "";
    waiting = false;
    draw(true);
  });

  const choose = (i: number) => {
    if (shown[i]) {
      m.close();
      shown[i].open();
    }
  };
  q.oninput = () => {
    edits++;
    failed = "";
    waiting = !!q.value.trim();
    draw();
    search();
  };
  // While an input method composes text, Enter commits it and the arrows pick among its candidates.
  // keyCode 229 is a key the input method is handling, for browsers that leave isComposing unset.
  q.onkeydown = (e) => {
    if (e.isComposing || e.keyCode === 229) return;
    if (e.key === "Enter") {
      e.preventDefault();
      choose(at);
    } else if ((e.key === "ArrowDown" || e.key === "ArrowUp") && shown.length) {
      e.preventDefault();
      pick(at + (e.key === "ArrowDown" ? 1 : -1));
      $("#jump" + at, list)?.scrollIntoView({ block: "nearest" });
    }
  };
  list.onpointermove = (e) => {
    const o = (e.target as Element | null)?.closest<HTMLElement>("[role=option]");
    if (o && o.dataset.i != null && +o.dataset.i !== at) pick(+o.dataset.i);
  };
  // The dialog fills the window around the box, so a click on it is a click outside the box.
  m.onclick = (e) => {
    const o = (e.target as Element | null)?.closest<HTMLElement>("[role=option]");
    if (o && o.dataset.i != null) choose(+o.dataset.i);
    else if (e.target === m) m.close();
  };
  draw();
}

export async function sidebar(): Promise<OverviewResponse> {
  const ov = await api<OverviewResponse>("/api/overview");
  state.authMode = ov.auth || "";
  state.coworkers = ov.coworkers || [];
  state.groups = ov.groups || [];
  state.calls = !!ov.voice;
  drawCoworkers();
  // no-referrer keeps the dashboard's address out of the photo request to Google.
  const me = ov.me || {};
  state.meActor = me.email ? (state.authMode === "dev" ? "dev:" : "web:") + me.email : "";
  const meEl = $<HTMLElement>("#me");
  if (meEl) {
    meEl.innerHTML = me.email
      ? `${me.picture ? `<img src="${esc(me.picture)}" alt="" referrerpolicy="no-referrer">` : ""}<div><div>${esc(me.name || me.email)}</div>${me.name && me.name !== me.email ? `<div class="sub">${esc(me.email)}</div>` : ""}</div>`
      : "";
  }
  const logoutForm = $<HTMLElement>("#logoutform");
  if (logoutForm) logoutForm.hidden = state.authMode !== "oidc";
  const banner = $<HTMLElement>("#authbanner");
  if (banner) {
    if (state.authMode === "dev") {
      banner.hidden = false;
      banner.innerHTML = `${icon("triangle-alert")}<span><b>Dev login is active</b> (${esc(me.email || "dev user")}): anyone who can reach this port can use the dashboard and start turns.</span>`;
    } else {
      banner.hidden = true;
      banner.innerHTML = "";
    }
  }
  return ov;
}

export function initNav(): void {
  const mac = /Mac|iP/.test(navigator.platform);
  const search = $<HTMLButtonElement>("#jumpbtn")!;
  $("kbd", search)!.textContent = mac ? "⌘ K" : "Ctrl K";
  search.setAttribute("aria-keyshortcuts", mac ? "Meta+K" : "Control+K");
  search.onclick = jump;
  document.addEventListener("visibilitychange", () => state.listen?.());
  // Once the load balancer's sign-in has expired, each request from this browser starts a new
  // Google sign-in in place of the pending one (its AWSALBAuthNonce cookie), and the return from
  // Google for a replaced sign-in gets a 401. So a reload's sign-in fails if a poll, or the page
  // nav() draws after the sidebar, sends a request while it goes through. leaving is set as the
  // browser starts to leave the page; the polls skip while it is set, and nav() stops after the
  // sidebar. It is cleared when the page shows again (Back from the back/forward cache, which
  // keeps unsaved edits) and by nav() (a download, like Export, leaves the page in place).
  addEventListener("beforeunload", () => {
    state.leaving = true;
  });
  addEventListener("pageshow", () => {
    state.leaving = false;
  });

  $("#navigation")?.addEventListener("click", (e) => {
    if ((e.target as Element | null)?.closest("a")) setNavigation(false);
  });
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape") setNavigation(false);
  });

  // A click on a link to a page draws it without loading the dashboard again. One that opens
  // a new tab or window, or a link to anything else, is left to the browser.
  document.addEventListener("click", (e) => {
    const a = (e.target as Element | null)?.closest<HTMLAnchorElement>("a[href]");
    if (
      !a ||
      e.defaultPrevented ||
      e.button ||
      e.metaKey ||
      e.ctrlKey ||
      e.shiftKey ||
      e.altKey ||
      a.target ||
      a.hasAttribute("download") ||
      a.origin !== location.origin ||
      !Object.hasOwn(pages, a.pathname.split("/")[1])
    )
      return;
    e.preventDefault();
    if (a.pathname === "/") window.scrollTo(0, 0);
    go(a.pathname + a.search);
  });
  addEventListener("popstate", () => void nav());

  // ⌘K opens the jump palette and closes it; off a Mac, Ctrl+K does. A Mac keeps Ctrl+K for text
  // boxes, where it deletes to the end of the line. In the Terminal tab, xterm takes Ctrl+K for the
  // shell and stops it before it bubbles up here. Over another dialog the key does nothing: a jump
  // would leave that dialog's work behind it. Chrome's autofill sends a keydown without a key.
  // Held down, the keys toggle the box once; their repeats are still kept from the browser, whose
  // own Ctrl+K moves focus to its address bar.
  document.addEventListener("keydown", (e) => {
    if (
      e.key?.toLowerCase() !== "k" ||
      !(mac ? e.metaKey : e.ctrlKey) ||
      e.shiftKey ||
      e.altKey
    )
      return;
    e.preventDefault();
    if (e.repeat) return;
    const d = $<HTMLDialogElement>("dialog[open]");
    if (!d) jump();
    else if (d.classList.contains("jump")) d.close();
  });

  // The pages were #/ addresses: one bookmarked or shared then still opens its page.
  if (location.hash.startsWith("#/")) history.replaceState(null, "", location.hash.slice(1));
  void nav();
}
