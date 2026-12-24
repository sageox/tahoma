import { useEffect, useLayoutEffect, useRef, useState, type ComponentType, type ReactNode } from "react";
import { createPortal, flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import { CallPanel } from "./call";
import { NewCoworker } from "./new-coworker";
import { GroupDialog, Groups } from "./groups";
import { ago, api, errorMessage, toast, useToasts } from "./lib";
import { coworkerName, state } from "./state";
import { Theme } from "./theme";
import type { ConversationListItem, CoworkerDetail, Me, OverviewResponse } from "./types";
import { Dialog, Icon, Picture, ViewBoundary } from "./ui";
import { plainTitle, stateWord } from "./words";

type PageHandler = (parts: string[], q: URLSearchParams, initial?: OverviewResponse) => Promise<void>;

// Sidebar refreshes can change the coworker group field. Rerender the same
// component with the same props so the active tab keeps its draft.
let renderPage: (() => ReactNode) | undefined;
let route: AbortController;

async function reactPage<P extends object>(
  module: Promise<{ default: ComponentType<P> }>,
  props: P
): Promise<void> {
  const n = state.navs;
  const { default: Page } = await module;
  if (n !== state.navs || state.leaving) return;
  renderPage = () => <Page {...props} />;
  // Callers of nav() may focus a button or scroll to a new sandbox notice.
  flushSync(renderNavigation);
}

export const conversation = (id: number) => reactPage(import("./conversation"), { id });

const turns: PageHandler = (p, q) =>
  reactPage(import("./runs"), {
    base: "/" + p[0], runState: p[1] || "", coworker: q.get("coworker") || "",
  });

// The pages, by the first part of their path: /runs/failed?coworker=finch is the Turns page
// for failed turns of finch, as is /turns/failed?coworker=finch. Tahoma serves the
// dashboard at each of these paths (web.go).
const pages: Record<string, PageHandler> = {
  "": (_, __, initial) => reactPage(import("./overview"), { initial }),
  c: async ([, id, tab = "conversations", arg]) => {
    const n = state.navs;
    const base = "/api/coworkers/" + encodeURIComponent(id);
    const view = tab === "schedules" ? "config" : tab;
    const url = base + (view === "access" || view === "config" ? "?tab=" + view : "");
    const d = await api<CoworkerDetail>(url, undefined, route.signal);
    if (n === state.navs && !state.leaving)
      await reactPage(import("./coworker"), { id, tab: tab || "conversations", arg, base, d });
  },
  conv: (p) => conversation(+p[1]),
  goals: (p) => {
    if (!state.goals) {
      renderPage = () => <div className="empty">Goals are not enabled.</div>;
      flushSync(renderNavigation);
      return Promise.resolve();
    }
    if (!p[1]) return reactPage(import("./goals"), {});
    const id = Number(p[1]);
    if (!Number.isInteger(id) || id <= 0) {
      renderPage = () => <div className="empty">Goal not found.</div>;
      flushSync(renderNavigation);
      return Promise.resolve();
    }
    return reactPage(import("./goal"), { id });
  },
  runs: turns,
  turns,
  analytics: (p, q) => reactPage(import("./analytics"), { range: p[1], cw: q.get("coworker") || "" }),
  audit: () => reactPage(import("./audit"), {}),
  skills: () => reactPage(import("./skill-library"), {}),
  settings: () => reactPage(import("./settings"), {}),
};

export async function nav(): Promise<void> {
  const n = ++state.navs;
  state.leaving = false;
  const parts = location.pathname.slice(1).split("/");
  route?.abort();
  route = new AbortController();
  renderPage = undefined;
  // Dispose subscriptions before waiting for the next page's data or code.
  flushSync(renderNavigation);
  const initial = await sidebar(route.signal).catch(() => undefined);
  if (n !== state.navs || state.leaving) return;
  try {
    if (Object.hasOwn(pages, parts[0]))
      await pages[parts[0]](parts, new URLSearchParams(location.search), initial);
  } catch (e) {
    if (n !== state.navs || state.leaving) return;
    renderPage = () => <div className="empty">{errorMessage(e)}</div>;
    renderNavigation();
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

function navLinks(): Array<[string, string, string]> {
  const items: Array<[string, string, string]> = [
    ["/", "Overview", "layout-dashboard"],
  ];
  if (state.goals) items.push(["/goals", "Goals", "target"]);
  items.push(
    ["/studio", "Studio", "box"],
    ["/runs", "Turns", "activity"],
    ["/analytics", "Analytics", "chart-column"],
    ["/skills", "Skills", "files"],
    ["/audit", "Audit log", "scroll-text"],
    ["/settings", "Settings", "settings"],
  );
  return items;
}

interface JumpItem {
  lead: ReactNode;
  name: string;
  sub?: string;
  text: string;
  open: () => void;
}

type Menu = "jump" | "theme" | "new" | number;

// Keep matching results while typing. A new search cancels its predecessor,
// including when the dialog closes before the debounce expires.
function Jump({ show, close }: { show: (menu: Menu) => void; close: () => void }) {
  const [query, setQuery] = useState("");
  const [at, setAt] = useState(0);
  const [convs, setConvs] = useState<JumpItem[]>([]);
  const [failed, setFailed] = useState("");
  const [waiting, setWaiting] = useState(false);
  useEffect(() => {
    const q = query.trim();
    if (!q) {
      setConvs([]);
      return;
    }
    const controller = new AbortController();
    const { signal } = controller;
    const timer = setTimeout(async () => {
      try {
        const result = await api<{ rows?: ConversationListItem[] }>(
          "/api/conversations?" + new URLSearchParams({ q }), undefined, signal
        );
        if (signal.aborted) return;
        setConvs((result.rows || []).map(c => ({
          lead: <Icon name="message-square" />,
          name: plainTitle(c.Title) || "(untitled)",
          text: (c.Title + " " + plainTitle(c.Title)).toLowerCase(),
          sub: `${coworkerName(c.Coworker)} · ${ago(c.Updated)}`,
          open: () => go("/conv/" + c.ID),
        })));
      } catch (e) {
        if (signal.aborted) return;
        setConvs([]);
        setFailed(errorMessage(e));
      }
      setWaiting(false);
    }, 250);
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  }, [query]);

  const items: JumpItem[] = navLinks().map(([path, name, icon]) => ({
    lead: <Icon name={icon} />, name, text: name.toLowerCase(), open: () => go(path),
  }));
  for (const c of [...state.coworkers].sort((a, b) => a.Name.localeCompare(b.Name))) {
    const group = state.groups.find(g => g.ID === c.Group)?.Name;
    const sub = [stateWord(c.State), group].filter(Boolean).join(" · ");
    items.push({
      lead: <><span className={"dot " + c.State} /><Picture src={c.Picture} /></>,
      name: c.Name, sub, text: [c.Name, c.ID, sub].join(" ").toLowerCase(),
      open: () => go("/c/" + c.ID),
    });
  }
  items.push(
    { lead: <Icon name="plus" />, name: "New coworker", text: "new coworker", open: () => show("new") },
    { lead: <Icon name="plus" />, name: "New group", text: "new group", open: () => show(0) },
    { lead: <Icon name="palette" />, name: "Theme", text: "theme", open: () => show("theme") },
  );
  const t = query.trim().toLowerCase();
  const words = t.split(/\s+/);
  const has = (item: JumpItem) => words.every(w => item.text.includes(w));
  const shown = items.filter(has)
    .sort((a, b) => Number(b.text.startsWith(t)) - Number(a.text.startsWith(t)))
    .concat(t ? convs.filter(has) : []);
  const selected = at < shown.length ? at : 0;

  function choose(item?: JumpItem) {
    if (!item) return;
    close();
    item.open();
  }

  return <Dialog className="jump" aria-label="Jump to" onClose={close}
    onClick={e => { if (e.target === e.currentTarget) close(); }}>
    <div>
      <input role="combobox" aria-label="Jump to" aria-controls="jumplist" aria-expanded="true"
        aria-autocomplete="list" aria-activedescendant={shown.length ? "jump" + selected : undefined}
        autoComplete="off" spellCheck={false} placeholder="Jump to a page, coworker or conversation…"
        value={query} onChange={e => {
          setQuery(e.target.value);
          setWaiting(!!e.target.value.trim());
          setAt(0);
          setFailed("");
        }}
        onKeyDown={e => {
          // IMEs use Enter and arrows for the composition itself.
          if (e.nativeEvent.isComposing || e.keyCode === 229) return;
          if (e.key === "Enter") {
            e.preventDefault();
            choose(shown[selected]);
          } else if ((e.key === "ArrowDown" || e.key === "ArrowUp") && shown.length) {
            e.preventDefault();
            const next = (selected + (e.key === "ArrowDown" ? 1 : -1) + shown.length) % shown.length;
            setAt(next);
            document.getElementById("jump" + next)?.scrollIntoView({ block: "nearest" });
          }
        }} />
      <div role="listbox" id="jumplist" aria-label="Matches">
        {shown.map((item, i) => <div key={i} role="option" id={"jump" + i} data-i={i}
          aria-selected={i === selected} onPointerMove={() => setAt(i)} onClick={() => choose(item)}>
          <span className="lead">{item.lead}</span><span className="name">{item.name}</span><span className="sub">{item.sub}</span>
        </div>)}
        {failed ? <div className="sub">Couldn't search conversations: {failed}</div>
          : !shown.length && <div className="sub">{waiting ? "Searching conversations…" : "Nothing matches."}</div>}
      </div>
    </div>
  </Dialog>;
}

function buildLabel(version: string, tag: string, commit: string): { text: string; title: string } | null {
  const text = tag || version || commit;
  if (!text) return null;
  const title = tag
    ? commit && commit !== "unknown" && commit !== tag
      ? `Tahoma ${tag} (${commit})`
      : `Tahoma ${tag}`
    : commit
      ? `Tahoma commit ${commit}`
      : `Tahoma ${text}`;
  return { text, title };
}

function Navigation({ route, me }: { route: number; me: Me }) {
  const [open, setOpen] = useState(false);
  const [menu, setMenu] = useState<Menu | null>(null);
  const toggle = useRef<HTMLButtonElement>(null);
  const mac = /Mac|iP/.test(navigator.platform);
  const section = location.pathname.split("/")[1];
  const close = () => setMenu(null);
  function show(menu: Menu) {
    // showModal remembers the focused element before the phone menu disappears.
    if (open) toggle.current?.focus();
    setOpen(false);
    setMenu(menu);
  }
  useLayoutEffect(() => {
    setOpen(false);
    setMenu(null);
  }, [route]);
  useLayoutEffect(() => {
    document.querySelector("nav")!.classList.toggle("open", open);
    if (!open && matchMedia("(max-width:760px)").matches && document.getElementById("navigation")!.contains(document.activeElement))
      toggle.current?.focus();
  }, [open]);
  useEffect(() => {
    // xterm consumes Ctrl+K before it reaches the page. Other dialogs keep their work.
    function keydown(e: KeyboardEvent) {
      if (e.key === "Escape") setOpen(false);
      if (e.key?.toLowerCase() !== "k" || !(mac ? e.metaKey : e.ctrlKey) || e.shiftKey || e.altKey) return;
      e.preventDefault();
      if (e.repeat) return;
      const dialog = document.querySelector("dialog[open]");
      if (!dialog) show("jump");
      else if (dialog.classList.contains("jump")) setMenu(null);
    }
    document.addEventListener("keydown", keydown);
    return () => document.removeEventListener("keydown", keydown);
  }, [mac, open]);

  const build = buildLabel(state.version, state.tag, state.commit);

  return <>
    {createPortal(<button className="navtoggle" id="navtoggle" ref={toggle} aria-expanded={open}
      aria-controls="navigation" onClick={() => setOpen(!open)}>{open ? "Close" : "Menu"}</button>, document.querySelector(".navhead")!)}
    <button id="jumpbtn" type="button" aria-haspopup="dialog" aria-keyshortcuts={mac ? "Meta+K" : "Control+K"}
      onClick={() => show("jump")}>
      <svg className="icon" aria-hidden="true" viewBox="0 0 24 24"><circle cx="10" cy="10" r="7" /><path d="m15 15 6 6" /></svg>
      Search <kbd>{mac ? "⌘ K" : "Ctrl K"}</kbd>
    </button>
    <div className="nav" id="mainnav">
      {navLinks().map(([path, name, icon]) => {
        const current = path === "/" + (section === "turns" ? "runs" : section);
        const waiting = path === "/goals" ? state.goalsWaiting : 0;
        return <a key={path} href={path} data-r={path.slice(1) || "overview"} className={current ? "on" : ""}
          aria-current={current ? "page" : undefined}>
          <Icon name={icon} />{name}
          {waiting > 0 && <span className="navbadge" aria-label={`${waiting} waiting`}>{waiting}</span>}
        </a>;
      })}
    </div>
    <div className="navh">Coworkers <span>
      <button id="newgroup" onClick={() => show(0)}>+ Group</button>
      <button id="newcw" onClick={() => show("new")}>+ New</button>
    </span></div>
    <Groups edit={show} />
    <div className="navfoot">
      <div className="me" id="me">{me.email && <>
        {me.picture && <img src={me.picture} alt="" referrerPolicy="no-referrer" />}
        <div><div>{me.name || me.email}</div>{me.name && me.name !== me.email && <div className="sub">{me.email}</div>}</div>
      </>}</div>
      <form className="logout" id="logoutform" method="post" action="/auth/logout" hidden={state.authMode !== "oidc"}>
        <button type="submit" aria-label="Sign out" title="Sign out"><Icon name="log-out" />Sign out</button>
      </form>
      <button className="themebtn" onClick={() => show("theme")} aria-label="Theme" title="Theme"><Icon name="palette" /></button>
      {build && <div className="navver" id="version" title={build.title}>{build.text}</div>}
    </div>
    {createPortal(<div className="authbanner" id="authbanner" role="alert" hidden={state.authMode !== "dev"}>
      {state.authMode === "dev" && <><Icon name="triangle-alert" /><span><b>Dev login is active</b> ({me.email || "dev user"}): anyone who can reach this port can use the dashboard and start turns.</span></>}
    </div>, document.getElementById("banner")!)}
    {menu === "jump" && <Jump show={show} close={close} />}
    {menu === "new" && <NewCoworker close={close} />}
    {menu === "theme" && <Theme close={close} />}
    {typeof menu === "number" && <GroupDialog id={menu} close={close} />}
  </>;
}

let navigation: Root;
let me: Me = {};

let call: ReactNode = null;
let caller = "";
let callNumber = 0;

export function startCall(id: string, name: string) {
  if (caller) return toast(`You're on a call with ${caller}. Hang up first.`);
  caller = name;
  const key = ++callNumber;
  call = <CallPanel key={key} id={id} name={name} ended={() => { caller = ""; }} close={() => {
    if (key !== callNumber) return;
    call = null;
    renderNavigation();
  }} />;
  renderNavigation();
}

// Choose the target after React has closed any dialog dismissed by this same
// update. Errors in a still-open dialog must appear above its backdrop.
function Toast({ message }: { message: string }) {
  const [container, setContainer] = useState<Element>();
  useLayoutEffect(() => {
    const dialogs = document.querySelectorAll("dialog[open]");
    setContainer(dialogs[dialogs.length - 1]?.firstElementChild || document.body);
  }, []);
  return container && createPortal(<div className="toast">{message}</div>, container);
}

function Toasts() {
  return useToasts().map(({ id, message }) => <Toast key={id} message={message} />);
}

export function renderNavigation() {
  navigation.render(<>
    <Navigation route={state.navs} me={me} />
    {createPortal(<ViewBoundary>{renderPage?.()}</ViewBoundary>, document.getElementById("main")!, `page-${state.navs}`)}
    {call}
    <Toasts />
  </>);
}

export function setGoalsWaiting(n: number): void {
  const next = state.goals ? Math.max(0, n || 0) : 0;
  if (next === state.goalsWaiting) return;
  state.goalsWaiting = next;
  if (navigation) renderNavigation();
}

let request = 0;
export async function sidebar(signal?: AbortSignal): Promise<OverviewResponse> {
  const current = ++request;
  const ov = await api<OverviewResponse>("/api/overview", undefined, signal);
  if (current !== request || state.leaving) return ov;
  state.authMode = ov.auth || "";
  state.coworkers = ov.coworkers || [];
  state.groups = ov.groups || [];
  state.calls = !!ov.voice;
  state.goals = !!ov.goals;
  state.goalsCanStart = !!ov.goals_can_start;
  state.goalsWaiting = ov.goals ? Math.max(0, ov.goals_waiting || 0) : 0;
  state.version = ov.version || "";
  state.tag = ov.tag || "";
  state.commit = ov.commit || "";
  me = ov.me || {};
  state.meActor = me.email ? (state.authMode === "dev" ? "dev:" : "web:") + me.email : "";
  renderNavigation();
  return ov;
}

export function initNav(): void {
  navigation = createRoot(document.getElementById("navigation")!);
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

  // The pages were #/ addresses: one bookmarked or shared then still opens its page.
  if (location.hash.startsWith("#/")) history.replaceState(null, "", location.hash.slice(1));
  void nav();
}
