import { Fragment, useEffect, useRef, useState, type KeyboardEvent } from "react";
import { fileLang, fileLangLabel, highlightCode, renderMarkdownFile, textDiff } from "./highlight";
import { ago, api, errorMessage, toast, useGet } from "./lib";
import { mdPage } from "./markdown";
import { go, nav } from "./nav";
import { LoadMore, usePages, usePagination } from "./records";
import { SkillPicker } from "./skill-picker";
import { rootName, state } from "./state";
import type { Channel, CoworkerConfig, CoworkerDetail, Revision } from "./types";
import { Actor, Dialog, Icon } from "./ui";
import { configNote, formKeyProblem, nextRunWords, scheduleWords } from "./words";

const SETTINGS_FILE = "tahoma.json";
type FileEditMode = "view" | "write" | "preview";
// fileOrder puts AGENTS.md first, then SOUL.md, then setup.sh, then skills by path (each skill's
// SKILL.md ahead of the files beside it), and tahoma.json last.
const fileRank = (p: string): number =>
  p === "AGENTS.md" ? 0 : p === "SOUL.md" ? 1 : p === "setup.sh" ? 2 : p === SETTINGS_FILE ? 4 : 3;
const fileKey = (p: string): string => p.replace(/\/SKILL\.md$/, "/");
const fileOrder = (a: string, b: string): number =>
  fileRank(a) - fileRank(b) || fileKey(a).localeCompare(fileKey(b));

const fileMetaLabel = (content: string): { text: string; empty: boolean } => {
  if (!content.trim()) return { text: "empty", empty: true };
  const lines = content.split("\n").length;
  return { text: `${lines} ${lines === 1 ? "line" : "lines"}`, empty: false };
};

// Schedules are live. Refresh only these rows so an edit to a file stays intact.
function Schedules({ d, base, focus }: { d: CoworkerDetail; base: string; focus: boolean }) {
  const [unavailable, setUnavailable] = useState(d.schedulesUnavailable);
  const [schedules, setSchedules] = useState(d.schedules || []);
  const page = usePagination(schedules, "Schedule");
  const [busy, setBusy] = useState(false);
  const section = useRef<HTMLElement>(null);
  useEffect(() => {
    if (focus) section.current?.scrollIntoView({ behavior: "smooth", block: "start" });
  }, [focus]);
  async function change(id: number, action: string) {
    if (action === "delete" && !confirm("Delete this schedule? It will stop firing.")) return;
    setBusy(true);
    try {
      await api(`/api/schedules/${id}`, { Action: action });
      if (!section.current) return;
      toast(action === "delete" ? "Schedule deleted" : action === "disable" ? "Schedule paused" : "Schedule resumed");
      const result = await api<CoworkerDetail>(base + "?tab=config");
      setUnavailable(result.schedulesUnavailable);
      setSchedules(result.schedules || []);
    } catch (e) {
      if (section.current) toast(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }
  return <section ref={section} className={"panel cfg-card" + (focus ? " cfg-highlight" : "")} id="cfg-schedules" aria-labelledby="cfg-scheds-title">
    <div className="cfg-card-head">
      <h2 id="cfg-scheds-title">Schedules</h2>
      <span className="badge" id="cfg-scheds-count" hidden={!schedules.length}>{schedules.length}</span>
      <span className="badge">live</span>
      <span className="sub cfg-head-sub">Changes apply immediately (not part of revisions)</span>
      {page.controls}
    </div>
    <div id="cfg-scheds-body">
      {unavailable ? <div className="cfg-empty" role="status">Schedules are temporarily unavailable. Refresh to try again.</div> : schedules.length ? <div className="sched-list">{page.rows.map(s => {
        const zone = s.Rule?.calendar?.timezone;
        const next = s.Enabled && s.Next ? nextRunWords(s.Next, zone, Date.now() / 1000) : "";
        return <article key={s.ID} className={"sched-item" + (s.Enabled ? "" : " is-paused")}>
          <div className="sched-head">
            <div className="sched-when">
              <span className="sched-cadence">{scheduleWords(s.Rule)}</span>
              {zone && <span className="badge">{zone}</span>}
              {s.Enabled ? next && <span className="sched-next">next {next}</span> : <span className="badge warn">paused</span>}
            </div>
            <div className="sched-acts">
              <button type="button" className="btn-sm" disabled={busy} onClick={() => change(s.ID, s.Enabled ? "disable" : "enable")}>{s.Enabled ? "Pause" : "Resume"}</button>
              <button type="button" className="btn-sm danger" disabled={busy} onClick={() => change(s.ID, "delete")}>Delete</button>
            </div>
          </div>
          <div className="sched-prompt">{s.Prompt}</div>
          <div className="sched-meta">
            <span>#{s.ID}</span><span>Channel: {s.ChannelLabel || s.Channel || "web"}</span>
            {s.InThread && <span>Original thread</span>}
            {s.Blocked && <span className="badge warn">{s.Blocked}</span>}
            {s.Last && <span>Last delivery: {s.Last}</span>}
            {s.LastRun ? <>
              <span>Run #{s.LastRun.ID} · {ago(s.LastRun.Fire)}</span>
              <span className={s.LastRun.State === "failed" ? "badge warn" : "badge"}>{s.LastRun.State}</span>
              {s.LastRun.Reply && <span className={s.LastRun.Reply === "failed" ? "badge warn" : ""}>Reply {s.LastRun.Reply}</span>}
            </> : <span>No recorded runs</span>}
          </div>
        </article>;
      })}</div> : <div className="cfg-empty">No schedules yet. Ask {d.coworker.Name} something like “every weekday at 9, summarize new Sentry issues”.</div>}
    </div>
  </section>;
}

// If the previous revision lies across a page boundary, only fetch it while
// the dialog is open. A first revision has an empty left side.
function Changes({ current, previous, base, close }: {
  current: Revision; previous?: Revision; base: string; close: () => void;
}) {
  const n = current.N;
  const { data, error } = useGet<{ rows: Revision[] }>(n === 1 || previous ? null : base + "/revisions?before=" + n);
  const before = previous ?? data?.rows[0];
  function texts(r?: Revision): Record<string, string> {
    if (!r) return {};
    const { instructions, files, ...settings } = JSON.parse(r.Config) as CoworkerConfig;
    return { "AGENTS.md": instructions || "", ...files, settings: JSON.stringify(settings, null, 2) };
  }
  const a = texts(before);
  const b = texts(current);
  const paths = Object.keys({ ...a, ...b })
    .filter(p => (a[p] || "") !== (b[p] || ""))
    .sort((p, q) => Number(p === "settings") - Number(q === "settings") || fileOrder(p, q));
  return <Dialog aria-labelledby="diff-title" onClose={close}>
    <div className="wide">
      <div className="row">
        <h1 id="diff-title" className="grow" tabIndex={-1} data-focus>Changes in r{n}</h1>
        <button onClick={close}>Close</button>
      </div>
      {error && <div className="empty">{error}</div>}
      {(n === 1 || before) && (paths.length ?
        <div className="diff">
          <div className="rev">{before && "r" + before.N}</div><div className="rev">r{n}</div>
          {paths.map(p => <Fragment key={p}>
            <div className="file">{p}</div>
            <div className="changes" dangerouslySetInnerHTML={{ __html: textDiff(a[p], b[p]) }} />
          </Fragment>)}
        </div> : <div className="empty" style={{ marginTop: 14 }}>r{n - 1} is the same as r{n}.</div>)}
    </div>
  </Dialog>;
}

function Revisions({ base, current, restore }: {
  base: string; current: number; restore?: (revision: number) => void;
}) {
  const page = usePages<Revision>(base + "/revisions");
  const [diff, setDiff] = useState<Revision>();
  return <section className="cfg-revs" aria-labelledby="cfg-revs-title">
    <div className="cfg-side-head">
      <h2 id="cfg-revs-title">Revisions</h2>
      <span className="badge" id="cfg-cur-rev" data-rev={current}>r{current}</span>
    </div>
    <div id="revs">
      {page?.rows.map(r => <div key={r.N} className="tile rev-item">
        <div className="row"><b>r{r.N}</b>{r.N === current && <span className="badge ok">current</span>}
          <span className="grow" /><span className="sub">{ago(r.CreatedAt)}</span>
        </div>
        <div className="sub rev-note"><Actor actor={r.Author} />{r.Note && ": " + r.Note}</div>
        <div className="row rev-acts">
          <button className="btn-sm" onClick={() => setDiff(r)}><Icon name="git-compare" />Changes</button>
          {restore && r.N !== current && <button className="btn-sm" data-restore={r.N} onClick={() => restore(r.N)}><Icon name="history" />Restore</button>}
        </div>
      </div>)}
      <LoadMore page={page} />
    </div>
    {diff && <Changes current={diff} previous={page?.rows.find(r => r.N === diff.N - 1)} base={base} close={() => setDiff(undefined)} />}
  </section>;
}

function Channels({ name, channels, watched, names, change }: {
  name: string; channels?: Channel[]; watched: string[]; names: Record<string, string>; change: (ids: string[]) => void;
}) {
  const [query, setQuery] = useState("");
  const [focused, setFocused] = useState(false);
  const [index, setIndex] = useState(0);
  const input = useRef<HTMLInputElement>(null);
  const t = query.trim().replace(/^#/, "").toLowerCase();
  const matches = (channels || [])
    .filter(c => t && !watched.includes(c.id) && c.name.toLowerCase().includes(t))
    .sort((a, b) => Number(b.name.toLowerCase().startsWith(t)) - Number(a.name.toLowerCase().startsWith(t)) || a.name.localeCompare(b.name))
    .slice(0, 8);
  const active = Math.min(index, Math.max(0, matches.length - 1));
  function pick(channel: Channel) {
    change([...watched, channel.id]);
    setQuery("");
    setIndex(0);
  }
  return <div className="cfg-row cfg-row-stack">
    <div className="cfg-row-info">
      <h3 id="watch-title">Watched channels</h3>
      <p className="sub">Every message in these wakes {name}, not only mentions. {name} must be in each channel.</p>
    </div>
    <div className="chips" id="watchchips" aria-labelledby="watch-title">
      {watched.length ? watched.map(ch => {
        const label = names[ch] ? "#" + names[ch] : "a channel Tahoma has no name for";
        return <span key={ch} className="chip" title={names[ch] ? undefined : ch}>{label}
          <button type="button" data-ch={ch} aria-label={"Stop watching " + label}
            onClick={() => { change(watched.filter(id => id !== ch)); input.current?.focus(); }}>×</button>
        </span>;
      }) : <span className="sub">None: {name} wakes only when mentioned.</span>}
    </div>
    <div className="chanpick">
      <input id="chanq" ref={input} placeholder="Add a channel: type its name" autoComplete="off" role="combobox"
        aria-autocomplete="list" aria-expanded={!!t && focused} aria-controls="chanlist" aria-label="Add a watched channel"
        aria-activedescendant={matches.length ? "chan-" + active : undefined} value={query}
        onChange={e => { setQuery(e.target.value); setIndex(0); }} onFocus={() => setFocused(true)} onBlur={() => setFocused(false)}
        onKeyDown={e => {
          if (e.nativeEvent.isComposing) return;
          if (e.key === "ArrowDown" || e.key === "ArrowUp") {
            e.preventDefault();
            if (matches.length) setIndex((active + (e.key === "ArrowDown" ? 1 : -1) + matches.length) % matches.length);
          } else if (e.key === "Enter") {
            e.preventDefault();
            if (matches[active]) pick(matches[active]);
          } else if (e.key === "Escape") setQuery("");
        }} />
      <div id="chanlist" role="listbox" aria-label="Channels" hidden={!t || !focused} onMouseDown={e => e.preventDefault()}>
        {matches.length ? matches.map((c, i) => <div key={c.id} role="option" id={"chan-" + i} data-k={i}
          aria-selected={i === active} onClick={() => pick(c)}>#{c.name}</div>)
          : <div className="sub">{channels ? `No channel “${t}”. These are the public channels ${name}'s Slack app sees, and the ones Tahoma has seen.` : "Loading channels…"}</div>}
      </div>
    </div>
  </div>;
}

function shortcut(e: KeyboardEvent, save: () => void) {
  if ((e.ctrlKey || e.metaKey) && e.key === "Enter") {
    e.preventDefault();
    save();
  }
}

function SaveRow({ next, hint, save, discard, path, summary, busy }: {
  next: number; hint: string; save: (note: string) => void; discard?: () => void;
  path?: string; summary?: boolean; busy: boolean;
}) {
  const note = useRef<HTMLInputElement>(null);
  const submit = () => save(note.current?.value || "");
  return <>
    <div className="cfg-save-row">
      <input ref={note} className={path || summary ? "cfg-inline-note" : undefined}
        id={summary ? "cfg-dirty-note" : path ? undefined : "note"} data-note-for={path}
        placeholder={hint || "What changed and why"} onKeyDown={e => shortcut(e, submit)} />
      {discard && <button type="button" className="btn-sm" id={summary ? "cfg-dirty-discard" : "cfg-behavior-discard"}
        onClick={discard}>Discard</button>}
      <button type="button" className="primary btn-sm" disabled={busy} id={summary ? "cfg-dirty-save" : undefined}
        data-file-action={path && "save"} data-path={path} onClick={submit}><Icon name="save" />Save as revision {next}</button>
    </div>
    {!summary && <div className="sub cfg-save-hint">New turns use revision {next}; running turns keep the one they started with.{path && " Press ⌘/Ctrl+Enter to save."}</div>}
  </>;
}

function Copy({ path, content }: { path: string; content: string }) {
  const [copied, setCopied] = useState(false);
  useEffect(() => {
    if (!copied) return;
    const timer = setTimeout(() => setCopied(false), 1500);
    return () => clearTimeout(timer);
  }, [copied]);
  return <button type="button" className="btn-subtle btn-xs" data-file-action="copy" data-path={path}
    onClick={() => navigator.clipboard?.writeText(content).then(() => setCopied(true)).catch(e => toast(errorMessage(e)))}>
    {copied ? "Copied" : "Copy"}
  </button>;
}

function AskRoot({ id }: { id: string }) {
  const root = rootName();
  const input = useRef<HTMLTextAreaElement>(null);
  const [busy, setBusy] = useState(false);
  async function ask() {
    const text = input.current?.value.trim();
    if (!text) return input.current?.focus();
    if (busy) return;
    setBusy(true);
    try {
      // Use the immutable id. A coworker's editable name must never enter the prompt.
      const r = await api<{ conversation: number }>("/api/chat", {
        coworker: "tahoma", text: `Change the config of coworker ${id}: ${text}`,
      });
      if (input.current) go("/conv/" + r.conversation);
    } catch (e) {
      if (input.current) toast(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }
  return <section className="panel cfg-card cfg-ask" aria-labelledby="askh-title">
    <h3 id="askh-title"><label htmlFor="askh">Ask {root} to change it</label></h3>
    <textarea id="askh" ref={input} rows={2} placeholder="Connect it to Linear, or give it a daily summary at 9"
      onKeyDown={e => shortcut(e, ask)} />
    <div className="cfg-ask-foot">
      <span className="sub">Starts a chat with {root}; its change becomes a new revision.</span>
      <button type="button" disabled={busy} onClick={ask}><Icon name="send" />Ask</button>
    </div>
  </section>;
}

function WorkspaceFiles({ selected, change }: { selected: string[]; change: (files: string[]) => void }) {
  const [draft, setDraft] = useState("");
  const name = draft.trim();
  const full = selected.length >= 16;
  const disabled = full || !name || selected.includes(name);
  function add() {
    if (disabled) return;
    change([...selected, name]);
    setDraft("");
  }
  return <div className="cfg-row cfg-row-stack">
    <div className="cfg-row-info">
      <h3><label htmlFor="workspace-file">Workspace backups</label></h3>
      <p className="sub" id="workspace-help">Restore selected files from <code>$TAHOMA_HOME/workspace</code> in a new sandbox before setup.
        Choose up to 16 lowercase .txt, .md, .json, .jsonl, .csv or .tsv filenames. Each file can be up to 256 KiB, with 1 MiB total. Keep secrets out.</p>
    </div>
    <div className="chips">
      {selected.length ? selected.map((file, i) => <span key={i} className="chip">{file}
        <button type="button" aria-label={"Stop backing up " + file}
          onClick={() => change(selected.filter((_, j) => i !== j))}>×</button>
      </span>) : <span className="sub">Off. Saving an empty list deletes the stored backup.</span>}
    </div>
    <div className="row">
      <input id="workspace-file" aria-describedby="workspace-help" placeholder="progress.json" autoComplete="off"
        spellCheck={false} disabled={full} value={draft} onChange={e => setDraft(e.target.value)}
        onKeyDown={e => { if (e.key === "Enter") { e.preventDefault(); add(); } }} />
      <button type="button" disabled={disabled} onClick={add}><Icon name="plus" />Add file</button>
    </div>
  </div>;
}

function settingsError(raw: string): string {
  try {
    const value = JSON.parse(raw);
    if (!value || typeof value !== "object" || Array.isArray(value)) return "The settings must be a JSON object.";
    if (value.workspace_files != null && (!Array.isArray(value.workspace_files) ||
        !value.workspace_files.every((name: unknown) => typeof name === "string")))
      return "workspace_files must be a list of filenames.";
    return formKeyProblem(value);
  } catch (e) {
    return "Not valid JSON yet: " + errorMessage(e);
  }
}

function withoutBehavior(cfg: Partial<CoworkerConfig>) {
  const { watch: _watch, call_people: _call, workspace_files: _workspace, ...rest } = cfg;
  return JSON.stringify(rest);
}

export default function Config({ d, base, focusSchedules }: { d: CoworkerDetail; base: string; focusSchedules: boolean }) {
  const { ID: id, Name: name, Revision: revision } = d.coworker;
  const root = id === "tahoma";
  const next = revision + 1;
  const { instructions, files: original, voice: initialVoice = "", ...initial } = d.config;
  const saved: Record<string, string> = {
    "AGENTS.md": instructions || "", "SOUL.md": "", "setup.sh": "", ...original,
    [SETTINGS_FILE]: JSON.stringify(initial, null, 2),
  };
  const [files, setFiles] = useState(saved);
  const [voice, setVoice] = useState(initialVoice);
  const [modes, setModes] = useState<Record<string, FileEditMode>>({});
  const [open, setOpen] = useState<Record<string, boolean>>({});
  const [busy, setBusy] = useState(false);
  const { data: channelList, error: channelError } = useGet<Channel[]>(root ? null : base + "/channels");
  const channels = channelList === null ? [] : channelList;
  const add = useRef<HTMLInputElement>(null);
  const raw = files[SETTINGS_FILE];
  const error = settingsError(raw);
  const settings: Partial<CoworkerConfig> = error ? initial : JSON.parse(raw);
  const watched = Array.isArray(settings.watch) ? settings.watch : [];
  const names: Record<string, string> = {};
  for (const [key, value] of Object.entries(d.watch_names || {})) {
    if (value.startsWith("#")) names[key] = value.slice(1);
  }
  for (const ch of channels || []) names[ch.id] = ch.name;

  useEffect(() => {
    if (channelError) toast("Could not list Slack channels: " + channelError);
  }, [channelError]);

  const behaviorDirty = !error && (JSON.stringify(watched) !== JSON.stringify(initial.watch || []) ||
    JSON.stringify(settings.workspace_files || []) !== JSON.stringify(initial.workspace_files || []) ||
    (settings.call_people === true) !== (initial.call_people === true) || voice !== initialVoice);
  const paths = Object.keys(files).sort(fileOrder);
  const count = paths.filter(path => files[path].trim()).length;
  const removed = Object.keys(saved).filter(path => !Object.hasOwn(files, path)).sort(fileOrder);
  const changed = paths.filter(path => path !== SETTINGS_FILE && files[path] !== saved[path]);
  const dirty = [...changed, ...removed];
  if (raw !== saved[SETTINGS_FILE] && (!behaviorDirty || withoutBehavior(initial) !== withoutBehavior(settings)))
    dirty.push(SETTINGS_FILE);
  const showSummary = dirty.some(path => !open[path] || removed.includes(path));

  const behavior = configNote(initial, settings, names);
  const notes = changed.filter(p => files[p] || saved[p]).map(p => (Object.hasOwn(saved, p) ? "update " : "add ") + p);
  notes.push(...removed.map(p => "remove " + p));
  if (raw !== saved[SETTINGS_FILE] && !behavior) notes.push("update " + SETTINGS_FILE);
  const voiceNote = voice === initialVoice ? "" : voice ? "set voice to " + voice : "use default voice";
  const hint = [behavior, voiceNote, notes.join(", ")].filter(Boolean).join("; ").replace(/^./, c => c.toUpperCase());

  function update(changes: Partial<CoworkerConfig>) {
    const text = JSON.stringify({ ...settings, ...changes }, null, 2);
    setFiles({ ...files, [SETTINGS_FILE]: text });
  }

  async function submit(note: string, restore?: number) {
    if (busy) return;
    const n = state.navs;
    setBusy(true);
    try {
      let message: string;
      if (restore) {
        const r = await api<{ revision: number }>(base + "/rollback", { Revision: restore });
        message = `Restored r${restore} as r${r.revision}`;
      } else {
        const { "AGENTS.md": instructions, [SETTINGS_FILE]: text, ...extra } = files;
        const config = JSON.parse(text || "{}");
        for (const path of ["SOUL.md", "setup.sh"]) if (!extra[path]?.trim()) delete extra[path];
        config.instructions = instructions;
        config.files = extra;
        if (voice) config.voice = voice;
        else delete config.voice;
        const r = await api<{ revision: number }>(base + "/revise", { config, base: revision, note: note.trim() || hint });
        message = "Saved revision " + r.revision;
      }
      toast(message);
      if (n !== state.navs) return;
      await nav();
      document.getElementById("sbnotice")?.scrollIntoView({ block: "center" });
    } catch (e) {
      toast((e instanceof SyntaxError ? "Settings are not valid JSON: " : "") + errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  const about: Record<string, string> = {
    "AGENTS.md": `What ${name} does. Sent at the start of each conversation.`,
    "SOUL.md": `Who ${name} is: voice, tone, what it won't do. Optional; sent before AGENTS.md.`,
    "setup.sh": `Installs what ${name} needs beyond its image, in each new sandbox. Optional.`,
    [SETTINGS_FILE]: "Raw settings JSON, synced with Behavior & channels below.",
  };

  function addFile() {
    const value = add.current!.value.trim();
    if (!value) return;
    add.current!.value = "";
    const path = value === SETTINGS_FILE || value.includes("/") ? value : `skills/${value}/SKILL.md`;
    if (!Object.hasOwn(files, path)) {
      const content = value.includes("/") ? "" : `---\nname: ${value}\ndescription: What this skill does, and when to use it.\n---\n\n`;
      setFiles({ ...files, [path]: content });
    }
    setOpen({ ...open, [path]: true });
    setModes({ ...modes, [path]: "write" });
  }

  function file(path: string) {
    const content = files[path];
    const mode = modes[path] || "view";
    const isRaw = path === SETTINGS_FILE;
    const lang = fileLang(path);
    const meta = fileMetaLabel(content);
    const unsaved = content !== saved[path];
    const rows = Math.min(26, Math.max(path === "AGENTS.md" || isRaw ? 10 : 6, content.split("\n").length + 2));
    function edit() {
      setModes({ ...modes, [path]: "write" });
    }
    function cancel(remove: boolean) {
      const copy = { ...files };
      if (remove || !Object.hasOwn(saved, path)) delete copy[path];
      else copy[path] = saved[path];
      setFiles(copy);
      setModes({ ...modes, [path]: "view" });
      if (!Object.hasOwn(copy, path)) setOpen({ ...open, [path]: false });
    }
    return <details key={path} className="cfg-file" id={isRaw ? "rawcfg" : undefined} data-path={path}
      open={!!open[path]} onToggle={e => {
        const visible = e.currentTarget.open;
        setOpen(prev => !!prev[path] === visible ? prev : { ...prev, [path]: visible });
      }}>
      <summary>
        <Icon name="chevron-right" className="icon tchev" /><code>{path}</code>
        <span className="sub cfg-file-desc">{about[path]}</span>
        {unsaved && <span className="badge warn cfg-file-dirty">unsaved</span>}
        <span className={"cfg-file-meta" + (meta.empty ? " is-empty" : "")}>{meta.text}</span>
      </summary>
      <div className="cfg-file-body">
        <div className="cfg-file-bar">
          <div className="cfg-file-bar-l">
            {mode !== "view" && <div className="cfg-seg" role="tablist" aria-label="Editor view">
              <button type="button" role="tab" aria-selected={mode === "write"} className={mode === "write" ? "on" : ""}
                data-file-action="mode-write" data-path={path} onClick={edit}>{lang === "markdown" ? "Write" : "Code"}</button>
              <button type="button" role="tab" aria-selected={mode === "preview"} className={mode === "preview" ? "on" : ""}
                data-file-action="mode-preview" data-path={path}
                onClick={() => setModes({ ...modes, [path]: "preview" })}>Preview</button>
            </div>}
            <span className="cfg-lang-tag">{fileLangLabel(lang)}</span>
            {unsaved && <span className="badge warn">unsaved</span>}
          </div>
          <div className="cfg-file-bar-r">
            {mode === "view" ? <>
              {!meta.empty && <Copy path={path} content={content} />}
              {!root && <button type="button" className="btn-sm" data-file-action="edit" data-path={path}
                onClick={edit}><Icon name="pencil" />{meta.empty ? "Add" : "Edit"}</button>}
            </> : <button type="button" className="btn-subtle btn-xs" data-file-action="cancel"
              data-path={path} onClick={() => cancel(false)}>Cancel</button>}
            {!root && !Object.hasOwn(about, path) && <button type="button" className="btn-sm danger"
              data-file-action="remove" data-path={path} onClick={() => cancel(true)}>Remove</button>}
          </div>
        </div>
        {mode === "write" ? <div className="cfg-file-editor">
          <textarea id={isRaw ? "cfg" : undefined} data-path={path} rows={rows} autoFocus spellCheck={lang === "markdown"}
            aria-label={path} value={content} onChange={e => setFiles({ ...files, [path]: e.target.value })}
            onKeyDown={e => shortcut(e, () => submit(e.currentTarget.closest("details")?.querySelector<HTMLInputElement>(".cfg-inline-note")?.value || ""))} />
          {isRaw && <div className="sub cfg-bad" id="cfgbad" role="status">{error}</div>}
        </div> : meta.empty ? <div className="cfg-file-view"><div className="cfg-file-empty">
          <span>No content in <code>{path}</code> yet.</span>
          {!root && <button type="button" className="btn-sm" data-file-action="edit" data-path={path}
            onClick={edit}><Icon name="pencil" />Add {path}</button>}
        </div></div> : open[path] && <div className="cfg-file-view" dangerouslySetInnerHTML={{
          __html: lang === "markdown" ? renderMarkdownFile(content) : highlightCode(content, lang),
        }} />}
        {(mode !== "view" || unsaved) && <div className="cfg-inline-save">
          <SaveRow next={next} hint={hint || "Update " + path} save={submit} path={path}
            discard={mode === "view" ? () => cancel(false) : undefined} busy={busy} />
        </div>}
      </div>
    </details>;
  }

  mdPage();
  return <div className="split config">
    <div className="cfg-main">
      {root && <div className="tile row notice paused" style={{ marginTop: 0 }}>
        <div className="grow">{name}'s config is set in code and applied on startup: its files live in <code>internal/tahoma/root/</code>, and its harness, sandbox and image come from <code>TAHOMA_DEFAULT_*</code> settings.</div>
      </div>}
      <section className="panel cfg-card" aria-labelledby="cfg-files-title">
        <div className="cfg-card-head">
          <h2 id="cfg-files-title">Files &amp; config</h2>
          <span className="badge" id="cfgfiles-count">{count} {count === 1 ? "file" : "files"}</span>
          <button type="button" className="btn-subtle cfg-head-action" onClick={() => location.assign(base + "/export")}
            title="Download AGENTS.md, SOUL.md, skills/, setup.sh, tahoma.json and memory/. Secrets stay here."><Icon name="download" />Export bundle</button>
        </div>
        <div className="cfg-files" id="cfgfiles">{paths.map(file)}</div>
        {!root && <SkillPicker settings={settings} files={files} invalid={!!error} update={update} />}
        <div id="cfg-files-dirty" className="cfg-inline-save cfg-dirty-bar" hidden={!showSummary}>
          {showSummary && <>
            <div className="cfg-dirty-head"><span className="badge warn">unsaved</span>
              <span className="sub">{dirty.map(p => removed.includes(p) ? "removed " + p : p).join(", ")}</span>
            </div>
            <SaveRow summary next={next} hint={hint} busy={busy} save={submit}
              discard={() => { setFiles(saved); setModes({}); }} />
          </>}
        </div>
        {!root && <div className="cfg-files-add">
          <div className="row">
            <input id="newfile" ref={add} placeholder="Add a skill by name, or a file path: skills/triage/scripts/check.py" />
            <button type="button" onClick={addFile}><Icon name="plus" />Add</button>
          </div>
          <div className="sub cfg-hint">Skills follow the Agent Skills format for Claude Code, Codex and OpenCode (requires docker, e2b, nitro, daytona or rex sandbox).</div>
        </div>}
      </section>
      {root ? <section className="panel cfg-card" aria-labelledby="cfg-root-settings">
        <div className="cfg-card-head"><h2 id="cfg-root-settings">Behavior</h2></div>
        <div className="cfg-row cfg-row-inline"><div className="cfg-row-info"><h3>Voice on calls</h3></div>
          <div className="cfg-row-ctrl"><span className="sub">{d.voice}</span></div>
        </div>
      </section> : <section className="panel cfg-card cfgform" aria-labelledby="cfgform-title">
        <div className="cfg-card-head"><h2 id="cfgform-title">Behavior &amp; channels</h2></div>
        <p className="sub cfg-warn" id="cfgformbad" role="status" hidden={!error}>The form waits until the JSON in tahoma.json is valid.</p>
        <fieldset id="cfgfields" disabled={!!error}>
          <Channels name={name} channels={channels} watched={watched} names={names}
            change={ids => update({ watch: ids.length ? ids : undefined })} />
          <WorkspaceFiles selected={settings.workspace_files || []}
            change={names => update({ workspace_files: names.length ? names : undefined })} />
          <div className="cfg-row cfg-row-inline">
            <div className="cfg-row-info">
              <h3 id="call-title">Calling people</h3>
              <p className="sub" id="call-about">When {name}'s status card in a Slack thread is waiting or stuck, end its answer with a line mentioning the people it waits on. Once per person per conversation; never in DMs.</p>
            </div>
            <div className="cfg-row-ctrl"><label className="switchrow">
              <input type="checkbox" role="switch" id="callpeople" aria-labelledby="call-title" aria-describedby="call-about"
                checked={settings.call_people === true} onChange={e => update({ call_people: e.target.checked || undefined })} />
            </label></div>
          </div>
          <div className="cfg-row cfg-row-inline">
            <div className="cfg-row-info">
              <h3><label htmlFor="voice">Voice on calls</label></h3>
              <p className="sub">Spoken voice used when calling {name} from the dashboard or Studio.</p>
            </div>
            <div className="cfg-row-ctrl">
              <select id="voice" className="cfg-select" value={voice} onChange={e => setVoice(e.target.value)}>
                <option value="">Picked by Tahoma{!initialVoice && ": " + (d.voice || "")}</option>
                {Object.entries(d.voices || {}).map(([lang, options]) =>
                  <optgroup key={lang} label={lang}>{options.map(v => <option key={v}>{v}</option>)}</optgroup>)}
              </select>
            </div>
          </div>
        </fieldset>
        <div id="cfg-behavior-save" className="cfg-inline-save" hidden={!behaviorDirty}>
          <SaveRow next={next} hint={hint} busy={busy} save={submit} discard={() => {
            update({ watch: initial.watch?.length ? initial.watch : undefined, call_people: initial.call_people || undefined,
              workspace_files: initial.workspace_files });
            setVoice(initialVoice);
          }} />
        </div>
      </section>}
      <Schedules d={d} base={base} focus={focusSchedules} />
    </div>
    <aside className="cfg-side">
      {!root && <AskRoot id={id} />}
      <Revisions base={base} current={revision} restore={root ? undefined : n => submit("", n)} />
    </aside>
  </div>;
}
