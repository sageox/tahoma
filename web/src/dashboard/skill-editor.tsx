import { useCallback, useDeferredValue, useEffect, useMemo, useRef, useState } from "react";
import { textDiff } from "./highlight";
import { api, errorMessage, toast } from "./lib";
import { nav } from "./nav";
import { library, relatedSkills, skillDraft, type Proposal, type SkillSource, type Version } from "./skills";
import { Actor } from "./records";
import { state } from "./state";
import type { ConversationMeta } from "./types";
import { Dialog, Icon } from "./ui";

type Files = Map<string, string>;
type Edit = {
  name: string; files: Files; base?: Version; previous?: Files;
  readOnly?: boolean; origin: string; source?: SkillSource | null;
};
type Review = { proposal: Proposal; previous?: Files; files: Files; base?: Version };
type Request = { reference: string; base?: Version; brief?: string };
export type SkillAction =
  | { kind: "answer"; answer: string; conversation: ConversationMeta }
  | { kind: "view" | "edit"; version: Version }
  | { kind: "improve"; version: Version; brief?: string }
  | { kind: "upload" | "import"; name: string; files: Files; base?: Version; source?: SkillSource }
  | { kind: "review"; proposal: Proposal; base?: Version }
  | { kind: "manual" }
  | { kind: "describe" };

function manual(brief = "", example = ""): Edit {
  const description = JSON.stringify(brief.trim().replace(/\s+/g, " "));
  const text = `---\nname:\ndescription: ${description}\n---\n\n${example}`;
  return { name: "", origin: example ? "answer" : "manual", files: new Map([["SKILL.md", text]]) };
}

async function readFiles(url: string, name: string, signal: AbortSignal) {
  const all = await api<Record<string, string>>(url, undefined, signal);
  const prefix = `skills/${name}/`;
  return new Map(Object.entries(all).map(([p, text]) => [p.slice(prefix.length), text]));
}

function versionFiles(v: Version, signal: AbortSignal) {
  return readFiles(`/api/skills/${v.Name}/${v.Version}`, v.Name, signal);
}

async function prepare(action: SkillAction, signal: AbortSignal): Promise<Edit | Request | Review> {
  switch (action.kind) {
    case "describe": return { reference: "" };
    case "manual": return manual();
    case "upload":
    case "import": return { ...action, origin: action.kind, previous: action.base && await versionFiles(action.base, signal) };
    case "review": {
      const { proposal, base } = action;
      if ((base?.Version || 0) !== proposal.Base) throw Error("Reload the library to see the latest proposals.");
      const files = await readFiles(`/api/skill-proposals/${proposal.Proposal}`, proposal.Name, signal);
      return { proposal, base, files, previous: base && await versionFiles(base, signal) };
    }
    case "answer": {
      const draft = skillDraft(action.answer, action.conversation);
      if (!draft) return { reference: action.answer };
      const { name, text, update } = draft;
      if (!update) return { name, origin: "answer", files: new Map([["SKILL.md", text]]) };
      if (name !== update.name) throw Error(`Ask for a SKILL.md named ${update.name}.`);
      const base = (await library(signal)).get(name)?.[0];
      if (base?.Version !== update.version) throw Error("This draft is out of date. Start from the latest library version.");
      const previous = await versionFiles(base, signal);
      return { name, origin: "answer", previous, files: new Map(previous).set("SKILL.md", text), base };
    }
    default: {
      const base = action.version;
      const files = await versionFiles(base, signal);
      return action.kind === "improve"
        ? { reference: files.get("SKILL.md") || "", base, brief: action.brief }
        : { name: base.Name, origin: "edit", files, previous: files, base, readOnly: action.kind === "view" };
    }
  }
}

export default function SkillEditor({ action, close, published, editDraft }: {
  action: SkillAction; close: () => void; published?: () => void; editDraft?: (value: Edit) => void;
}) {
  const [screen, setScreen] = useState<Edit | Request | Review>();
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    prepare(action, signal).then(result => {
      if (!signal.aborted) setScreen(result);
    }).catch(e => {
      if (signal.aborted) return;
      toast(errorMessage(e));
      close();
    });
    return () => controller.abort();
  }, [action, close]);

  if (!screen) return null;
  if ("reference" in screen) return <RequestDraft request={screen} close={close} edit={editDraft ?? setScreen} />;
  if ("proposal" in screen) return <ReviewSkill review={screen} close={close} changed={published} />;
  return <Editor initial={screen} close={close} proposed={review => { setScreen(review); published?.(); }} />;
}

type Preview = { text: string; model: string };

function RequestDraft({ request, close, edit }: { request: Request; close: () => void; edit: (value: Edit) => void }) {
  const { reference, base } = request;
  const title = base ? `Improve ${base.Name} v${base.Version}` : reference ? "Save as skill" : "Describe a skill";
  const controller = useRef<AbortController | undefined>(undefined);
  useEffect(() => () => controller.current?.abort(), []);
  const brief = useRef<HTMLTextAreaElement>(null);
  const [briefText, setBriefText] = useState(request.brief || "");
  const [example, setExample] = useState(reference);
  const [consent, setConsent] = useState(false);
  const [sending, setSending] = useState(false);

  async function send() {
    const request = briefText.trim();
    if (!request) {
      brief.current!.focus();
      return toast("Describe the task or change first.");
    }
    const { signal } = controller.current = new AbortController();
    setSending(true);
    try {
      const input = base ? `Update ${base.Name}. ${request}` : request;
      const { text } = await api<Preview>("/api/skills/preview", { mode: "draft", input, reference: example }, signal);
      const draft = skillDraft(text);
      if (!draft || base && draft.name !== base.Name) throw Error("The draft needs a complete SKILL.md with a matching name. Refine your request or edit manually.");
      const previous = base && await versionFiles(base, signal);
      if (!signal.aborted) edit({ name: draft.name, origin: "draft", files: new Map(previous).set("SKILL.md", draft.text), base, previous });
    } catch (err) {
      if (!signal.aborted) {
        toast(errorMessage(err));
        setSending(false);
      }
    }
  }

  // A match can open a second dialog. React also delivers its close event
  // here through the portal, but the original draft should stay open.
  return <Dialog aria-label={title} onClose={e => { if (e.target === e.currentTarget) close(); }}>
    <div className="skill-editor skill-request">
      <h1>{title}</h1>
      <label>{base ? "What should change?" : "When should a coworker do this, and what should it produce?"}
        <textarea className="skill-brief" ref={brief} disabled={sending} rows={3} data-focus value={briefText} onChange={e => setBriefText(e.target.value)}
          placeholder={base ? "Show failed checks first and group the rest by status." : "When I ask about open pull requests, summarize CI and flag failures."} />
      </label>
      {!base && <Matches brief={briefText} edit={edit} />}
      {reference && <>
        <label>{base ? "Current SKILL.md" : "Example from this answer"}
          <textarea className="skill-reference" rows={9} disabled={sending} value={example} onChange={e => { setConsent(false); setExample(e.target.value); }} />
        </label>
        <label className="row"><input type="checkbox" checked={consent} disabled={sending}
          onChange={e => setConsent(e.target.checked)} />I’ve reviewed this text and want to send it to the model.</label>
      </>}
      <div className="sub">One text-only model request. No chat history, tools or coworker access. Remove private details before sending. Model charges may apply.</div>
      <div className="row"><button className="cancel-draft" onClick={close}>Cancel</button><span className="grow" />
        {!base && <button disabled={sending} id="manual" onClick={() => edit(manual(briefText, example))}>Edit myself</button>}
        <button className="primary ask-draft" disabled={sending || (!!reference && !consent)} onClick={send}>
          <Icon name="send" />{sending ? "Drafting…" : "Ask for a draft"}
        </button>
      </div>
    </div>
  </Dialog>;
}

// Cancel a matched improvement to keep writing the original brief. Once
// accepted, edit in the outer dialog so its library refreshes on publication.
function Matches({ brief, edit }: { brief: string; edit: (value: Edit) => void }) {
  const [catalog, setCatalog] = useState(new Map<string, Version[]>());
  const [action, setAction] = useState<SkillAction>();
  const close = useCallback(() => setAction(undefined), []);
  const query = useDeferredValue(brief);
  const matches = useMemo(() => relatedSkills(query, catalog), [query, catalog]);
  useEffect(() => {
    const controller = new AbortController();
    library(controller.signal).then(setCatalog).catch(() => {
      // Suggestions are optional. Keep drafting available.
    });
    return () => controller.abort();
  }, []);
  return <>
    {!!matches.length && <div id="skill-matches" aria-live="polite">
      <b>Already in the library</b>
      {matches.map(version => <div key={version.Name} className="skill-pin">
        <div className="row">
          <span className="grow"><b>{version.Name}</b> v{version.Version}</span>
          <button className="btn-sm" onClick={() => setAction({ kind: "view", version })}>View files</button>
          <button className="btn-sm" onClick={() => setAction({ kind: "improve", version, brief })}>Improve</button>
        </div>
        <div className="sub">{version.Description}</div>
      </div>)}
    </div>}
    {action && <SkillEditor action={action} close={close} editDraft={edit} />}
  </>;
}

export function UseSkill({ name, version, published, close }: {
  name: string; version: number; published?: boolean; close: () => void;
}) {
  const [target, setTarget] = useState("");
  const choices = state.coworkers.filter(c => c.ID !== "tahoma" && c.Sandbox !== "local" && c.Sandbox !== "machine");
  const title = `${published ? "Published" : "Use"} ${name} v${version}`;
  function review() {
    history.pushState({ skill: { name, version } }, "", `/c/${encodeURIComponent(target)}/config`);
    void nav();
  }
  return <Dialog aria-label={title} onClose={close}>
    <div className="skill-editor">
      <h1>{title}</h1>
      {choices.length ? <>
        <label>Use on coworker<select id="skill-target" value={target} onChange={e => setTarget(e.target.value)}>
          <option value="">Choose a coworker…</option>
          {choices.map(c => <option key={c.ID} value={c.ID}>{c.Name}</option>)}
        </select></label>
        <div className="sub">Review the version in Config and save to install it. Connections stay unchanged.</div>
      </> : <div className="sub">Skills need a coworker with its own sandbox home directory.</div>}
      <div className="row"><button id="done" onClick={close}>{published ? "Done" : "Cancel"}</button><span className="grow" />
        {!!choices.length && <button className="primary" id="review-config" disabled={!target} onClick={review}>Review in Config</button>}
      </div>
    </div>
  </Dialog>;
}

function Editor({ initial, close, proposed }: { initial: Edit; close: () => void; proposed: (value: Review) => void }) {
  const { base, previous, readOnly } = initial;
  const source = initial.source || base?.Source;
  const next = (base?.Version || 0) + 1;
  const title = readOnly ? `${initial.name} v${base!.Version}` : base ? `New version of ${initial.name}` : "New skill";
  const [files, setFiles] = useState(initial.files);
  const changes = useDeferredValue(files);
  const [path, setPath] = useState("SKILL.md");
  const [busy, setBusy] = useState(false);
  const [useName, setUseName] = useState("");
  const nameInput = useRef<HTMLInputElement>(null);
  const connectionsInput = useRef<HTMLInputElement>(null);
  const newPath = useRef<HTMLInputElement>(null);
  const content = useRef<HTMLTextAreaElement>(null);

  function add() {
    const p = newPath.current!.value.trim();
    if (!p || files.has(p)) return toast("Enter a new file path.");
    setFiles(new Map(files).set(p, ""));
    setPath(p);
    newPath.current!.value = "";
    content.current!.focus();
  }

  function remove() {
    const remaining = new Map(files);
    remaining.delete(path);
    setFiles(remaining);
    setPath("SKILL.md");
  }

  function fillName() {
    const md = files.get("SKILL.md")!;
    const name = nameInput.current!.value.trim();
    if (md.startsWith("---\nname:\n") && name) {
      setFiles(new Map(files).set("SKILL.md", md.replace("name:\n", () => `name: ${name}\n`)));
      setPath("SKILL.md");
    }
  }

  async function propose() {
    const n = state.navs;
    const name = nameInput.current!.value.trim();
    const connections = connectionsInput.current!.value.split(",").map(s => s.trim()).filter(Boolean);
    setBusy(true);
    try {
      const { Proposal: id } = await api<{ Proposal: number }>("/api/skill-proposals", {
        name, base: next - 1, connections, origin: initial.origin, source,
        files: Object.fromEntries([...files].map(([p, text]) => [`skills/${name}/${p}`, text])),
      });
      const proposal = await pendingProposal(id);
      if (n === state.navs && nameInput.current) proposed({ proposal, base, files, previous });
    } catch (e) {
      setBusy(false);
      if (n === state.navs) toast(errorMessage(e));
    }
  }

  if (useName) return <UseSkill name={useName} version={base!.Version} close={() => setUseName("")} />;
  return <Dialog aria-label={title} onClose={close}>
    <div className="skill-editor">
      <div className="row"><h1 className="grow">{title}</h1><button id="close-skill" onClick={close}>{readOnly ? "Close" : "Cancel"}</button></div>
      {source && <Source source={source} />}
      {initial.origin === "import" && <div className="sub">Treat these files as untrusted. Review all instructions and helpers. {base && "The import replaces all files, including local edits."}</div>}
      <label>Skill name<input id="skill-name" placeholder="weekly-report" ref={nameInput} disabled={busy} defaultValue={initial.name} readOnly={!!base} onBlur={fillName} /></label>
      <label>Required connections <span className="sub">Optional · IDs separated by commas</span>
        <input id="skill-connections" ref={connectionsInput} disabled={busy} defaultValue={base?.Connections.join(", ") || ""} readOnly={readOnly} />
      </label>
      <div className="row">
        <select className="grow" aria-label="Skill files" value={path} onChange={e => setPath(e.target.value)}>
          {[...files.keys()].sort().map(p => <option key={p} value={p}>{p}</option>)}
        </select>
        {!readOnly && <button id="delete-path" className="btn-sm" disabled={busy || path === "SKILL.md"} onClick={remove}>Remove file</button>}
      </div>
      <textarea spellCheck={false} rows={13} aria-label="File content" readOnly={readOnly || busy} ref={content}
        value={files.get(path) || ""} onChange={e => setFiles(new Map(files).set(path, e.target.value))} />
      {!readOnly && base && <Changes previous={previous} files={changes} version={base.Version} />}
      {readOnly ? <div className="row"><span className="grow" />
        <button className="primary" id="use-skill" onClick={() => setUseName(initial.name)}>Use on coworker</button>
      </div> : <>
        <div className="row"><input className="grow" id="skill-path" ref={newPath} placeholder="scripts/report.py" aria-label="New file path" />
          <button id="add-path" disabled={busy} onClick={add}>Add file</button>
        </div>
        <Sample files={files} previous={previous} base={base} />
        <div className="sub">A proposal shares all files with dashboard users for review. Remove secrets first. No coworker changes until you save a version in Config.</div>
        <div className="row"><span className="grow" /><button className="primary" id="propose" disabled={busy} onClick={propose}>Propose v{next}</button></div>
      </>}
    </div>
  </Dialog>;
}

export function Source({ source }: { source: SkillSource }) {
  return <div className="sub skill-source">Reported source · <a href={`https://github.com/${source.Repo}/tree/${source.Commit}/${source.Path}`}
    target="_blank" rel="noreferrer">{source.Repo}{source.Path && "/" + source.Path} @ {source.Commit.slice(0, 12)}</a></div>;
}

function Changes({ previous, files, version, all }: { previous?: Files; files: Files; version: number; all?: boolean }) {
  const names = [...new Set([...files.keys(), ...(previous?.keys() || [])])].sort();
  const changes = names.filter(p => all || previous?.get(p) !== files.get(p));
  if (!changes.length) return <div className="sub">Files unchanged from v{version}.</div>;
  return <div className="skill-changes">
    {changes.map(p => {
      const status = !files.has(p) ? "Removed" : !previous?.has(p) ? "Added" : previous.get(p) === files.get(p) ? "Unchanged" : "Changed";
      return <details key={p} open={p === "SKILL.md"}>
        <summary>{p} · {status}</summary>
        {status === "Changed" ? <div className="diff">
          <div className="rev">v{version}</div><div className="rev">Proposed v{version + 1}</div>
          <div className="changes" dangerouslySetInnerHTML={{ __html: textDiff(previous!.get(p), files.get(p)) }} />
        </div> : <pre>{files.get(p) ?? previous?.get(p)}</pre>}
      </details>;
    })}
  </div>;
}

function Sample({ files, previous, base }: { files: Files; previous?: Files; base?: Version }) {
  const [sample, setSample] = useState("");
  const [expected, setExpected] = useState("");
  const [outputs, setOutputs] = useState<Preview[]>([]);
  const [busy, setBusy] = useState(false);
  const controller = useRef<AbortController | undefined>(undefined);
  useEffect(() => {
    setOutputs([]);
    setBusy(false);
    return () => controller.current?.abort();
  }, [files, sample]);

  async function run() {
    const { signal } = controller.current = new AbortController();
    setBusy(true);
    setOutputs([]);
    try {
      const results = await Promise.all((previous ? [previous, files] : [files]).map(f =>
        api<Preview>("/api/skills/preview", { mode: "sample", input: sample, reference: f.get("SKILL.md") }, signal)));
      if (!signal.aborted) setOutputs(results);
    } catch (e) {
      if (!signal.aborted) toast(errorMessage(e));
    } finally {
      if (!signal.aborted) setBusy(false);
    }
  }

  return <details className="skill-sample"><summary>Try a sample{base && ` against v${base.Version}`}</summary>
    <p className="sub">Sends the sample and {base ? "both SKILL.md files" : "SKILL.md"} to the model. No tools, connections or scripts run. Remove private data. {base ? "Two requests" : "One request"} may incur charges.</p>
    <label>Sample input<textarea rows={3} value={sample} onChange={e => setSample(e.target.value)} /></label>
    <label>Expected output (optional, stays here)<textarea rows={2} value={expected} onChange={e => setExpected(e.target.value)} /></label>
    <button disabled={busy || !sample.trim()} onClick={run}>{busy ? "Running…" : base ? "Compare results" : "Run sample"}</button>
    <div aria-live="polite" className="skill-outputs">{outputs.map(({ text, model }, i) =>
      <div key={i}><b>{base && i === 0 ? `v${base.Version}` : `Proposed v${(base?.Version || 0) + 1}`}</b> <span className="sub">{model}</span>
        {expected && <div>{expected === text ? "Exact match" : "Differs from expected"}</div>}
        <pre>{text}</pre>
      </div>)}</div>
  </details>;
}

async function pendingProposal(id: number) {
  const proposal = (await api<Proposal[]>("/api/skill-proposals")).find(p => p.Proposal === id);
  if (!proposal) throw Error("This proposal has closed. Reload the library.");
  return proposal;
}

function ReviewSkill({ review, changed, close }: { review: Review; changed?: () => void; close: () => void }) {
  const { base, files, previous } = review;
  const panel = useRef<HTMLDivElement>(null);
  const [p, setProposal] = useState(review.proposal);
  const [done, setDone] = useState(false);
  const [busy, setBusy] = useState(false);
  const title = `Review ${p.Name} v${p.Base + 1}`;
  async function decide(action: "review" | "approve" | "decline") {
    setBusy(true);
    try {
      await api(`/api/skill-proposals/${p.Proposal}/${action}`, {});
      if (action === "review") setProposal(await pendingProposal(p.Proposal));
      if (action === "approve") setDone(true);
      // A later draft may already own the dialog. Still refresh the library.
      if (action === "decline" && panel.current) close();
      changed?.();
    } catch (e) {
      toast(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }
  if (done) return <UseSkill name={p.Name} version={p.Base + 1} published close={close} />;
  return <Dialog aria-label={title} onClose={close}>
    <div ref={panel} className="skill-editor">
      <div className="row"><h1 className="grow">{title}</h1><button onClick={close}>Close</button></div>
      <div className="sub">Proposed by <Actor actor={p.Proposer} /> · {p.Origin}
        {p.Reviewer && <> · Reviewed by <Actor actor={p.Reviewer} /></>}
      </div>
      {p.Source && <Source source={p.Source} />}
      <div>Required connections · {base && <>{base.Connections.join(", ") || "None"} → </>}{p.Connections.join(", ") || "None"}</div>
      <Changes previous={previous} files={files} version={p.Base} all />
      <Sample files={files} previous={previous} base={base} />
      <div className="sub">Review all instructions and helpers. Publishing leaves coworker versions and connection grants unchanged.</div>
      <div className="row"><button disabled={busy} onClick={() => decide("decline")}>Decline</button>
        <span className="grow" />
        {p.Reviewer
          ? <button className="primary" disabled={busy} onClick={() => decide("approve")}>Approve and publish v{p.Base + 1}</button>
          : <button className="primary" disabled={busy} onClick={() => decide("review")}>Mark reviewed</button>}
      </div>
    </div>
  </Dialog>;
}
