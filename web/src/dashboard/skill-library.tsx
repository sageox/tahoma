import { Fragment, useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { ago, api, errorMessage, toast } from "./lib";
import { usePagination } from "./records";
import SkillEditor, { type SkillAction, Source, UseSkill } from "./skill-editor";
import { inspectSkill } from "./skill-import";
import { library, type Proposal, type Version } from "./skills";
import { Actor, Dialog, Icon } from "./ui";

export default function SkillLibrary() {
  const [catalog, setCatalog] = useState<Map<string, Version[]>>();
  const [proposals, setProposals] = useState<Proposal[]>([]);
  const [importing, setImporting] = useState(false);
  const [error, setError] = useState("");
  const [query, setQuery] = useState("");
  const [revision, setRevision] = useState(0);
  const [action, setAction] = useState<SkillAction>();
  const close = useCallback(() => setAction(undefined), []);
  const folder = useRef<HTMLInputElement>(null);

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    setError("");
    Promise.all([library(signal), api<Proposal[]>("/api/skill-proposals", undefined, signal)]).then(([data, pending]) => {
      if (signal.aborted) return;
      setCatalog(data);
      setProposals(pending);
    }).catch(e => {
      if (!signal.aborted) setError(errorMessage(e));
    });
    return () => controller.abort();
  }, [revision]);

  async function upload(input: HTMLInputElement) {
    const entries = [...(input.files || [])];
    input.value = "";
    if (!entries.length) return;
    const name = entries[0].webkitRelativePath.split("/")[0];
    const files = new Map<string, string>();
    try {
      let bytes = 0;
      for (const f of entries) {
        const path = f.webkitRelativePath.slice(name.length + 1);
        if (path.split("/").some(part => part.startsWith("."))) continue;
        bytes += f.size;
        if (bytes > 1024 * 1024) throw Error("The folder exceeds 1 MiB.");
        const text = new TextDecoder("utf-8", { fatal: true }).decode(await f.arrayBuffer());
        if (!folder.current) return;
        if (text.includes("\0")) throw Error(`${path} must be a text file.`);
        files.set(path, text);
      }
      if (!files.has("SKILL.md")) throw Error("Select a skill folder with SKILL.md at its top level.");
      setAction({ kind: "upload", name, files, base: catalog?.get(name)?.[0] });
    } catch (err) {
      if (folder.current) toast(errorMessage(err));
    }
  }

  const failure = error && <div className="empty" role="alert">
    {error} <button onClick={() => setRevision(n => n + 1)}>Retry</button>
  </div>;
  const q = query.trim().toLowerCase();
  const matches = [...(catalog?.values() ?? [])].filter(([v]) =>
    [v.Name, v.Description, ...v.Connections].join(" ").toLowerCase().includes(q));
  const skills = usePagination(matches, "Skill", query);
  const pending = usePagination(proposals, "Pending review");
  const results = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const list = results.current;
    if (list && list.getBoundingClientRect().top < 0) list.scrollIntoView();
  }, [skills.index, query]);
  if (!catalog) return failure || null;
  return <>
    <div className="row"><h1 className="grow">Skill library</h1>
      <button onClick={() => setImporting(true)}>Import link</button>
      <button id="upload-skill" onClick={() => folder.current?.click()}>Upload folder</button>
      <input type="file" webkitdirectory="" hidden id="skill-folder" ref={folder} onChange={e => void upload(e.target)} />
      <button id="new-skill" onClick={() => setAction({ kind: "manual" })}>Write manually</button>
      <button className="primary" id="describe-skill" onClick={() => setAction({ kind: "describe" })}>
        <Icon name="message-square" />Describe a skill
      </button>
    </div>
    <p className="sub">Publish once, then choose a version in each coworker’s Config tab. Updates stay optional.</p>
    {importing && <ImportLink catalog={catalog} open={setAction} close={() => setImporting(false)} />}
    {!!proposals.length && <section className="panel">
      <div className="row"><h2 className="grow">Pending review</h2>{pending.controls}</div>
      {pending.rows.map(p => <div key={p.Proposal} className="row skill-pin">
        <b>{p.Name} v{p.Base + 1}</b>
        <span className="grow sub">Proposed by <Actor actor={p.Proposer} /> · {ago(p.ProposedAt)}
          {p.Reviewer && <> · Reviewed by <Actor actor={p.Reviewer} /></>}</span>
        <button className="btn-sm" onClick={() => setAction({ kind: "review", proposal: p, base: catalog.get(p.Name)?.[0] })}>
          {p.Reviewer ? "Review for approval" : "Review proposal"}
        </button>
      </div>)}
    </section>}
    <div ref={results} id="skill-results">
      <div className="filters" id="skill-filters">
        <input id="skill-search" type="search" aria-label="Search skills" placeholder="Search skills or connections…"
          value={query} onChange={e => setQuery(e.target.value)} />
        {skills.controls}
      </div>
      {failure}
      <div className="cfg-main" id="catalog">
        {skills.rows.map(versions => <Skill key={versions[0].Name + "-" + versions[0].Version} versions={versions} open={setAction} />)}
        {!matches.length && <div className="cfg-empty">
          {catalog.size ? "No matching skills." : "Describe a task to start a draft, or choose Save as skill on a coworker’s answer."}
        </div>}
      </div>
    </div>
    {action && <SkillEditor action={action} close={close} published={() => {
      setQuery("");
      setRevision(n => n + 1);
    }} />}
  </>;
}

function Skill({ versions, open }: { versions: Version[]; open: (action: SkillAction) => void }) {
  const [updating, setUpdating] = useState(false);
  const [index, setIndex] = useState(0);
  const [useVersion, setUseVersion] = useState<Version>();
  const latest = versions[0];
  const selected = versions[index] || latest;
  const users = versions.flatMap(v => v.Users.map(c => ({ ...c, version: v.Version })));
  return <section className="panel skill-card">
    <div className="row">
      <h2>{latest.Name}</h2><span className="badge">v{latest.Version}</span><span className="grow" />
      <select aria-label={"Version history for " + latest.Name} value={selected.Version}
        onChange={e => setIndex(e.target.selectedIndex)}>
        {versions.map((v, i) => <option key={v.Version} value={v.Version}>v{v.Version}{i === 0 && " · latest"}</option>)}
      </select>
      <button className="btn-sm" onClick={() => open({ kind: "view", version: selected })}>View files</button>
      <button className="btn-sm" disabled={selected !== latest} onClick={() => open({ kind: "edit", version: latest })}>Edit</button>
      <button className="btn-sm" disabled={selected !== latest} onClick={() => open({ kind: "improve", version: latest })}>Improve</button>
      {selected === latest && latest.Source && <button className="btn-sm" onClick={() => setUpdating(true)}>Check for updates</button>}
      <button className="btn-sm" onClick={() => setUseVersion(selected)}>Use on coworker</button>
    </div>
    {useVersion && <UseSkill name={useVersion.Name} version={useVersion.Version} close={() => setUseVersion(undefined)} />}
    {updating && <ImportLink base={latest} open={open} close={() => setUpdating(false)} />}
    <p>{selected.Description}</p>
    {!!selected.Proposal && <div className="row sub">
      Proposed {ago(selected.ProposedAt)} by <Actor actor={selected.Proposer} /> · {selected.Origin}
      <span>Reviewed {ago(selected.ReviewedAt)} by <Actor actor={selected.Reviewer} /></span>
    </div>}
    {selected.Source && <Source source={selected.Source} />}
    <div className="row sub">{selected.Proposal ? "Approved and published" : "Published"} {ago(selected.CreatedAt)} by <Actor actor={selected.Author} />
      {selected.Connections.map(c => <span key={c} className="badge">{c}</span>)}
    </div>
    <div className="skill-users">{users.length ? <>Used by {users.map((c, i) =>
      <Fragment key={c.ID}>{i > 0 && ", "}<a href={"/c/" + encodeURIComponent(c.ID) + "/config"}>{c.Name}</a> <span className="sub">v{c.version}</span></Fragment>
    )}</> : "No coworkers yet"}</div>
  </section>;
}

function ImportLink({ base, catalog, open, close }: {
  base?: Version; catalog?: Map<string, Version[]>; open: (action: SkillAction) => void; close: () => void;
}) {
  const [url, setURL] = useState("");
  const [result, setResult] = useState<Awaited<ReturnType<typeof inspectSkill>>>();
  const [path, setPath] = useState<string>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const controller = useRef<AbortController | undefined>(undefined);
  useEffect(() => () => controller.current?.abort(), []);
  const title = base ? `Check ${base.Name} for updates` : "Import a public skill";
  async function load() {
    setBusy(true);
    setError("");
    try {
      if (!result) {
        const { signal } = controller.current = new AbortController();
        const found = await inspectSkill(base?.Source || url, signal);
        setResult(found);
        setPath(found.unmatched ? undefined : found.paths[0]);
      } else if (path !== undefined) {
        const skill = await result.load(path);
        if (base && skill.name !== base.Name) throw Error("The upstream name changed. Import it separately.");
        if (!controller.current?.signal.aborted) {
          open({ kind: "import", ...skill, base: base || catalog?.get(skill.name)?.[0] });
          close();
        }
      }
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }
  return <Dialog aria-label={title} onClose={close}>
    <div className="skill-editor">
      <h1>{title}</h1>
      {base?.Source ? <><Source source={base.Source} /><div>Check {base.Source.Ref} for a newer commit.</div></>
        : <label>GitHub or skills.sh link<input type="url" value={url} disabled={busy} data-focus
          placeholder="https://skills.sh/owner/repo/skill" onChange={e => { setURL(e.target.value); setResult(undefined); setError(""); }} /></label>}
      <div className="sub">Your browser will contact GitHub without credentials. Review the source, license and files before sharing. Nothing runs during import.</div>
      {result && <>
        {result.unmatched && <div>No folder matches the link name. Choose the correct folder in this repository.</div>}
        <label>Skill folder<select value={path ?? "?"} onChange={e => setPath(e.target.value)} disabled={busy}>
          {path === undefined && <option disabled value="?">Choose a skill…</option>}
          {result.paths.map(p => <option key={p} value={p}>{p || "Repository root"}</option>)}
        </select></label>
        <div className="sub skill-source">Commit {result.commit}</div>
      </>}
      {error && <div role="alert">{error}</div>}
      <div className="row"><button onClick={close}>Cancel</button><span className="grow" />
        <button className="primary" disabled={busy || (!base && !url.trim()) || (!!result && path === undefined)} onClick={load}>
          {busy ? "Loading…" : result ? "Preview files" : "Find skills"}
        </button>
      </div>
    </div>
  </Dialog>;
}
