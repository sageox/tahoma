import { Fragment, useCallback, useEffect, useRef, useState } from "react";
import { ago, errorMessage, toast } from "./lib";
import { Actor } from "./records";
import SkillEditor, { type SkillAction, UseSkill } from "./skill-editor";
import { library, type Version } from "./skills";
import { Icon } from "./ui";

export default function SkillLibrary() {
  const [catalog, setCatalog] = useState<Map<string, Version[]>>();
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
    library(signal).then(data => {
      if (!signal.aborted) setCatalog(data);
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
  if (!catalog) return failure || null;
  const q = query.trim().toLowerCase();
  const matches = [...catalog.values()].filter(([v]) =>
    [v.Name, v.Description, ...v.Connections].join(" ").toLowerCase().includes(q));
  return <>
    <div className="row"><h1 className="grow">Skill library</h1>
      <button id="upload-skill" onClick={() => folder.current?.click()}>Upload folder</button>
      <input type="file" webkitdirectory="" hidden id="skill-folder" ref={folder} onChange={e => void upload(e.target)} />
      <button id="new-skill" onClick={() => setAction({ kind: "manual" })}>Write manually</button>
      <button className="primary" id="describe-skill" onClick={() => setAction({ kind: "describe" })}>
        <Icon name="message-square" />Describe a skill
      </button>
    </div>
    <p className="sub">Publish once, then choose a version in each coworker’s Config tab. Updates stay optional.</p>
    <div className="filters">
      <input id="skill-search" type="search" aria-label="Search skills" placeholder="Search skills or connections…"
        value={query} onChange={e => setQuery(e.target.value)} />
    </div>
    {failure}
    <div className="cfg-main" id="catalog">
      {matches.map(versions => <Skill key={versions[0].Name + "-" + versions[0].Version} versions={versions} open={setAction} />)}
      {!matches.length && <div className="cfg-empty">
        {catalog.size ? "No matching skills." : "Describe a task to start a draft, or choose Save as skill on a coworker’s answer."}
      </div>}
    </div>
    {action && <SkillEditor action={action} close={close} published={() => {
      setQuery("");
      setRevision(n => n + 1);
    }} />}
  </>;
}

function Skill({ versions, open }: { versions: Version[]; open: (action: SkillAction) => void }) {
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
      <button className="btn-sm" onClick={() => setUseVersion(selected)}>Use on coworker</button>
    </div>
    {useVersion && <UseSkill name={useVersion.Name} version={useVersion.Version} close={() => setUseVersion(undefined)} />}
    <p>{selected.Description}</p>
    <div className="row sub">Published {ago(selected.CreatedAt)} by <Actor actor={selected.Author} />
      {selected.Connections.map(c => <span key={c} className="badge">{c}</span>)}
    </div>
    <div className="skill-users">{users.length ? <>Used by {users.map((c, i) =>
      <Fragment key={c.ID}>{i > 0 && ", "}<a href={"/c/" + encodeURIComponent(c.ID) + "/config"}>{c.Name}</a> <span className="sub">v{c.version}</span></Fragment>
    )}</> : "No coworkers yet"}</div>
  </section>;
}
