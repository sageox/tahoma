import { lazy, Suspense, useEffect, useState } from "react";
import { startCall } from "./call";
import { moveToGroup } from "./groups";
import { ago, api, errorMessage, toast } from "./lib";
import { go, nav, sidebar } from "./nav";
import { Actor } from "./records";
import { Resources } from "./resources";
import { coworkerById, state } from "./state";
import type { CoworkerDetail, CoworkerRecord, CoworkerSummary } from "./types";
import { Dialog, Icon, Logo, Picture } from "./ui";

const Conversations = lazy(() => import("./conversations"));
const Config = lazy(() => import("./config"));
const Memory = lazy(() => import("./memory"));
const Access = lazy(() => import("./access"));
const Audit = lazy(() => import("./audit"));
const SlackEvents = lazy(() => import("./slack-events"));
const Terminal = lazy(() => import("./terminal"));

type OpsSubTab = "activity" | "slack-events" | "resources" | "terminal";
const OPS_SUB_TABS: readonly OpsSubTab[] = ["activity", "slack-events", "resources", "terminal"];
const isOpsSubTab = (v: string | undefined): v is OpsSubTab =>
  !!v && (OPS_SUB_TABS as readonly string[]).includes(v);

// intro is the start of AGENTS.md, up to its first subheading, as plain text: its markdown marks
// dropped, the lines of a paragraph (often wrapped mid-sentence) joined with spaces, a heading
// and each paragraph joined as sentences, and the coworker's name left off the front, as a
// heading like "# Finch: triages Sentry" has it.
function intro(mdText: string | undefined, name: string): string {
  let t = (mdText || "")
    .slice(0, 1000)
    .split(/\n#{2,}\s/)[0]
    .replace(/^#+\s+(.*)$/gm, "$1\n")
    .split(/\n\s*\n/)
    .map((p) => p.replace(/[`*]/g, "").replace(/\s+/g, " ").trim())
    .filter(Boolean)
    .reduce((a, p) => (a ? a + (/[.!?:;]$/.test(a) ? " " : ". ") + p : p), "");
  if (t.toLowerCase().startsWith(name.toLowerCase()))
    t = t.slice(name.length).replace(/^\s*[.:—–-]\s*/, "");
  return t.charAt(0).toUpperCase() + t.slice(1);
}

// doing is what the coworker x (in /api/overview's list) is doing, as the sidebar last loaded it.
const doing = (x: Partial<CoworkerSummary>): string =>
  x.State === "running"
    ? (x.Running || 0) > 1
      ? `Running ${x.Running} turns`
      : "Running"
    : x.State === "queued"
      ? "Queued"
      : x.State === "paused"
        ? "Paused"
        : x.LastActive
          ? "Idle · active " + ago(x.LastActive)
          : "Idle";

// slug is how Slack mentions a name, as Tahoma's Slug makes it: "Paul Bunyan" is paul-bunyan.
const slug = (s: string): string =>
  s
    .trim()
    .toLowerCase()
    .replace(/[ _]/g, "-")
    .replace(/[^a-z0-9-]/g, "")
    .replace(/^-+|-+$/g, "");

function Rename({ coworker, handle = "", base, close }: {
  coworker: CoworkerRecord; handle?: string; base: string; close: () => void;
}) {
  const [name, setName] = useState(coworker.Name);
  const [mention, setMention] = useState("");
  const [busy, setBusy] = useState(false);
  const hint = slug(name);
  async function rename() {
    const body = { name: name.trim(), handle: mention.trim().replace(/^@/, "") };
    if (body.name === coworker.Name && body.handle === handle) return close();
    const n = state.navs;
    setBusy(true);
    try {
      const result = await api<{ message: string }>(base + "/rename", body);
      toast(result.message);
      // Dismissing the dialog doesn't cancel a submitted rename.
      if (n !== state.navs) {
        void sidebar().catch(() => {});
        return;
      }
      await nav();
      document.getElementById("renamebtn")?.focus();
    } catch (e) {
      toast(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }
  return <Dialog aria-labelledby="rename-title" onClose={close}>
    <div className="narrow"><form onSubmit={e => { e.preventDefault(); void rename(); }}>
      <h1 id="rename-title" style={{ marginBottom: 14 }}>Rename {coworker.Name}</h1>
      <div className="form">
        <label htmlFor="r_name">Name</label><input id="r_name" value={name} required autoComplete="off"
          onFocus={e => e.target.select()} onChange={e => setName(e.target.value)} />
        <label htmlFor="r_handle">Slack handle</label><input id="r_handle" autoComplete="off" aria-describedby="r_about"
          placeholder={hint ? "Optional: instead of @" + hint : "Optional"} value={mention} onChange={e => setMention(e.target.value)} />
      </div>
      <div className="sub" id="r_about" style={{ marginTop: 12 }}>
        Slack shows the new name within a minute.{handle && <> A handle left empty drops <code>@{handle}</code>.</>} Its id and this page's address stay <code>{coworker.ID}</code>.
      </div>
      <div className="row" style={{ marginTop: 16, justifyContent: "flex-end" }}>
        <button type="button" onClick={close}>Cancel</button>
        <button className="primary" id="r_go" disabled={busy}><Icon name="pencil" />Rename</button>
      </div>
    </form></div>
  </Dialog>;
}

function replaceQuestion(name: string, note: string | undefined, from: string | undefined, to: string) {
  const question = from
    ? `Move ${name} to a ${to} sandbox now?`
    : `Replace ${name}'s sandbox with a new one from the latest build of its image?`;
  return !note
    ? `Move ${name} to a ${to} sandbox now, as its next turn would? Its memory, with its history, and its Claude Code and Codex threads carry over, and its ${from} sandbox is removed; when something would be lost, it stays and this page says why. A new sandbox can take a few minutes.`
    : note.startsWith("copying ") // Tahoma couldn't copy out of it, as when its disk is full
      ? `${question} Its memory and its Claude Code and Codex threads come from Tahoma's copies of its last turn, since ${note}; what only the old sandbox has is lost.`
      : `${question} What only the old sandbox has is lost: ${note}. Memory, and Claude Code and Codex threads, carry over.`;
}

// Only the notice and the resource poll change when a sandbox move completes.
// Replacing the tab would lose a draft or an open terminal.
function SandboxNotice({ base, d, update }: {
  base: string; d: CoworkerDetail; update: (detail: CoworkerDetail) => void;
}) {
  const { sandbox_moving: moving, sandbox_resize: resize, sandbox_from: from, sandbox_note: note } = d;
  const { Name: name } = d.coworker;
  const { sandbox: to, image } = d.config;
  const [busy, setBusy] = useState<[string, string]>();
  useEffect(() => {
    if (!moving) return;
    const controller = new AbortController();
    const { signal } = controller;
    let checking = false;
    const timer = setInterval(async () => {
      if (document.hidden || state.leaving || checking) return;
      checking = true;
      const latest = await api<CoworkerDetail>(base, undefined, signal).catch(() => null);
      checking = false;
      if (!signal.aborted && latest && !latest.sandbox_moving) update(latest);
    }, 3000);
    return () => {
      clearInterval(timer);
      controller.abort();
    };
  }, [base, moving, update]);

  async function change() {
    const n = state.navs;
    const ask = resize
      ? `Restart ${name}'s sandbox now? Its pod stops, and with it whatever runs there, such as an open terminal; its next turn starts a new pod with ${resize.wants}. Its home, with its repos and memory, stays.`
      : replaceQuestion(name, note, from, to);
    if (!confirm(ask)) return;
    setBusy(resize ? ["Restarting its sandbox", "Stopping its pod."]
      : from ? [`Moving to a ${to} sandbox`, "A new sandbox can take a few minutes."]
        : ["Replacing its sandbox", "Its next turn starts in the new one."]);
    try {
      // Tahoma checks that the reason for keeping this sandbox hasn't changed
      // since the user confirmed what would be lost.
      if (resize) await api(base + "/sandbox/restart", {});
      else await api(base + "/sandbox/replace", { note: note || "" });
      toast(resize ? `${name}'s next turn starts a new pod with ${resize.wants}`
        : !from ? `${name}'s next turn starts in a new sandbox`
          : note ? `${name}'s next turn starts in a ${to} sandbox` : `${name} moved to a ${to} sandbox`);
    } catch (e) {
      toast(errorMessage(e));
    }
    if (n !== state.navs) return;
    const latest = await api<CoworkerDetail>(base).catch(() => null);
    if (latest) update(latest);
    setBusy(undefined);
  }

  if (moving || busy) return <div id="sbnotice" className="tile row notice busy" role="status">
    <span className="spin" aria-hidden="true" />
    <div className="grow">{moving ?
      <><b>{moving.text[0].toUpperCase() + moving.text.slice(1)}…</b> Started {ago(moving.at)}. A new sandbox can take a few minutes; this page updates when it is done.</>
      : <><b>{busy![0]}…</b> {busy![1]}</>}</div>
  </div>;
  if (!resize && !from && !note) return null;
  return <div id="sbnotice" className="tile row notice" role="status">
    <div className="grow">
      {resize ? <><b>Running at {resize.has}.</b> Its revision asks for {resize.wants}: a pod keeps the size it started with, so the change waits for this one to stop.</>
        : !from ? <><b>Sandbox from an older build of {image || "its image"}.</b> Tahoma moves a coworker to a new sandbox at its next turn when nothing would be lost; it kept {name}'s because {note}.</>
          : note ? <><b>Still in its {from} sandbox.</b> Tahoma moves a coworker to a {to} sandbox at its next turn when nothing would be lost; it kept {name}'s {from} sandbox because {note}.</>
            : <><b>Moving to a {to} sandbox.</b> {name}'s turns, terminal and tools stay in its {from} sandbox until its next turn moves it, with its memory and threads, when nothing would be lost.</>}
    </div>
    <button className={note && !resize ? "danger" : "primary"} onClick={change}>
      {resize ? "Restart now" : from ? "Move now" : "Replace sandbox"}
    </button>
  </div>;
}

export default function Coworker({ id, base, tab, arg, d }: {
  id: string; base: string; tab: string; arg?: string; d: CoworkerDetail;
}) {
  const [renaming, setRenaming] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [sandbox, setSandbox] = useState(d);
  const { coworker: c, config: cfg } = d;
  const { Name: name } = c;
  const root = id === "tahoma";
  const x = coworkerById(id);
  const about = intro(cfg.instructions, name);
  const monitored = ["e2b", "nitro"].includes(cfg.sandbox);
  // Old top-level tab URLs remain valid bookmarks.
  const active = tab === "schedules" ? "config" : isOpsSubTab(tab) ? "ops" : tab;
  const ops = isOpsSubTab(tab) ? tab : isOpsSubTab(arg) ? arg : "activity";
  const detail = active === "ops" && ops === "resources";
  const tabs = ["Conversations", "Config", "Memory", "Access", "Ops"];
  const labels = { activity: "Activity", "slack-events": "Slack events", resources: "Resources", terminal: "Terminal" };
  const installed = (c.SlackState === "installed" || c.SlackState === "needs_reinstall") && !d.reinstall;
  const abandoned = c.SlackState === "abandoned";
  const missing = d.reinstall ? "Needs reinstall" : abandoned ? "Install timed out" : "Not installed";

  async function pause(paused: boolean) {
    if (paused && !confirm(`Pause ${name}? Its running turns are cancelled, and it takes no turns until it is resumed.`)) return;
    const n = state.navs;
    try {
      const result = await api<{ message: string }>(base + "/pause", { Paused: paused });
      toast(result.message);
      if (n === state.navs) await nav();
    } catch (e) {
      toast(errorMessage(e));
    }
  }
  async function remove() {
    if (!confirm(`Delete ${name}? Its Slack app, sandbox, memory, conversations, schedules and secrets are deleted and its sign-ins revoked. This cannot be undone.`)) return;
    setDeleting(true);
    toast(`Deleting ${name}…`);
    try {
      const result = await api<{ message: string }>(base + "/delete", {});
      toast(result.message, /Not removed|still valid/.test(result.message) ? 20000 : 0);
      // Stopping active turns can take minutes. Keep a different page open.
      const path = location.pathname;
      if (path === "/c/" + id || path.startsWith("/c/" + id + "/")) go("/");
      else void sidebar().catch(() => {});
    } catch (e) {
      setDeleting(false);
      toast(errorMessage(e));
    }
  }
  async function createApp() {
    const n = state.navs;
    try {
      const result = await api<{ install_url: string }>(base + "/slack-app", {});
      if (n !== state.navs) return;
      window.open(result.install_url, "_blank");
      await nav();
    } catch (e) {
      toast(errorMessage(e));
    }
  }

  return <>
    <div className="head">
      <Picture src={x?.Picture} />
      <div className="name"><h1>{name}</h1>
        {!root && <button id="renamebtn" title="Rename" aria-label={"Rename " + name} onClick={() => setRenaming(true)}><Icon name="pencil" /></button>}
      </div>
      <div className="role" title={about}>{about}</div>
      <div className={"now " + (x?.State || "")}><span className={"dot " + (x?.State || "")} />{doing(x || {})}</div>
      <div className="acts">
        {state.calls && <button className="callbtn" onClick={() => startCall(id, name)}><Icon name="phone" />Call</button>}
        {!c.PausedAt && !root && <button onClick={() => pause(true)}><Icon name="pause" />Pause</button>}
        {!root && <button id="deletecw" className="danger" disabled={deleting} onClick={remove}><Icon name="trash-2" />Delete</button>}
      </div>
      <dl className="about tile">
        <dt>Model</dt><dd><Logo name={cfg.harness} detail={d.turn_model || cfg.model} /></dd>
        <dt>Sandbox</dt><dd><Logo name={cfg.sandbox} detail={cfg.image} /></dd>
        <dt>Slack</dt>
        <dd className={installed ? "ok" : d.install_url ? "warn" : ""}>
          {installed ? <><Icon name="circle-check" />Installed</> : d.install_url ? <><Icon name="triangle-alert" />{missing}</> : "No app"}
        </dd>
        <dt>Revision</dt><dd><a href={`/c/${id}/config`}>r{c.Revision} · Config →</a></dd>
        <dt id="groupdt" hidden={!state.groups.length}><label htmlFor="groupsel">Group</label></dt>
        <dd id="groupdd" hidden={!state.groups.length}>
          <select id="groupsel" data-cw={id} value={x?.Group || 0} onChange={e => moveToGroup(id, +e.target.value)}>
            <option value="0">None</option>
            {state.groups.map(g => <option key={g.ID} value={g.ID}>{g.Name}</option>)}
          </select>
        </dd>
      </dl>
    </div>
    {renaming && <Rename coworker={c} handle={cfg.handle} base={base} close={() => setRenaming(false)} />}
    {!!c.PausedAt && <div className="tile row notice paused">
      <div className="grow"><b>Paused by <Actor actor={c.PausedBy} /> {ago(c.PausedAt)}.</b> {name} takes no turns until it is resumed: a Slack message gets a reply saying it is paused, and its schedules are skipped.</div>
      <button className="primary" onClick={() => pause(false)}><Icon name="play" />Resume</button>
    </div>}
    {!installed && (d.install_url ? <div className="tile row notice">
      <div className="grow">
        {d.reinstall ? <><b>Its Slack app needs new permissions.</b> Reinstall it to grant them.</>
          : <><b>{abandoned ? "Its Slack app install timed out." : "Not in Slack yet."}</b> Install its app so people can mention {name}.</>}
      </div>
      <button onClick={() => window.open(d.install_url, "_blank")}>{d.reinstall ? "Reinstall" : "Install"} in Slack →</button>
    </div> : d.slack_ready && <div className="tile row notice">
      <div className="grow"><b>No Slack app yet.</b> Create one so {name} can join Slack.</div>
      <button onClick={createApp}>Create Slack app</button>
    </div>)}
    <SandboxNotice d={sandbox} base={base} update={setSandbox} />
    {monitored && !detail && <Resources id={id} detail={false} moving={!!sandbox.sandbox_moving} />}
    <div className="tabs">{tabs.map(t =>
      <a key={t} href={`/c/${id}/${t.toLowerCase()}`} className={t.toLowerCase() === active ? "on" : ""}>{t}</a>)}</div>
    <div id="tab">
      <Suspense fallback={null}>
        {active === "conversations" && <Conversations id={id} name={name} base={base} />}
        {active === "memory" && <Memory id={id} base={base} path={arg ? decodeURIComponent(arg) : ""} />}
        {active === "config" && <Config d={d} base={base} focusSchedules={tab === "schedules"} />}
        {active === "access" && <Access d={d} base={base} />}
        {active === "ops" && <>
          <div className="subtabs" role="navigation" aria-label="Operations views">
            {OPS_SUB_TABS.filter(t => monitored || t === "activity" || t === "slack-events").map(t =>
              <a key={t} href={`/c/${id}/ops/${t}`} className={t === ops ? "on" : ""}>{labels[t]}</a>)}
          </div>
          <div id="ops-body">
            {ops === "activity" && <Audit coworker={c} />}
            {ops === "slack-events" && <SlackEvents base={base} name={name} />}
            {ops === "resources" && (monitored ? <Resources id={id} detail moving={!!sandbox.sandbox_moving} />
              : <div className="empty">Resource readings are available for E2B and Nitro sandboxes.</div>)}
            {ops === "terminal" && (monitored ? <Terminal base={base} name={name} />
              : <div className="empty">Terminal is available for E2B and Nitro sandboxes.</div>)}
          </div>
        </>}
      </Suspense>
    </div>
  </>;
}
