import { useEffect, useEffectEvent, useRef, useState } from "react";
import { errorMessage, toast } from "./lib";
import { usePagination } from "./records";
import { library, skillChange, takeSkillProposal, type Version } from "./skills";
import type { CoworkerConfig } from "./types";
import { Icon } from "./ui";

// Edit the same draft as tahoma.json. Saving, discarding and restoring all
// follow the normal coworker revision path.
export function SkillPicker({ settings, files, invalid, update }: {
  settings: Partial<CoworkerConfig>; files: Record<string, string>; invalid: boolean;
  update: (changes: Partial<CoworkerConfig>) => void;
}) {
  const [catalog, setCatalog] = useState(new Map<string, Version[]>());
  const [error, setError] = useState("");
  const [query, setQuery] = useState("");
  const input = useRef<HTMLInputElement>(null);
  const box = useRef<HTMLDivElement>(null);
  const selected = settings.skill_versions || {};
  const shared = settings.sandbox === "local" || settings.sandbox === "machine";
  const bad = invalid || typeof selected !== "object" || Array.isArray(selected);

  function set(name: string, version: number) {
    const change = skillChange(selected, files, name, version);
    if (typeof change === "string") return toast(change);
    update(change);
  }

  // Use the latest draft even if the person edited it while the library loaded.
  const review = useEffectEvent((v: Version) => {
    if (bad || shared) return;
    if (selected[v.Name] === v.Version) toast(`${v.Name} v${v.Version} is already selected.`);
    else set(v.Name, v.Version);
    box.current?.scrollIntoView({ block: "center" });
  });

  // Manage library opens a second tab. Returning refreshes the choices while
  // keeping the unsaved draft in the Config tab.
  useEffect(() => {
    let request: AbortController;
    let proposal = takeSkillProposal();
    async function refresh() {
      request?.abort();
      request = new AbortController();
      const { signal } = request;
      try {
        const result = await library(signal);
        if (signal.aborted) return;
        setCatalog(result);
        setError("");
        if (proposal) {
          const { name, version } = proposal;
          proposal = undefined;
          const match = result.get(name)?.find(v => v.Version === version);
          if (match) review(match);
        }
      } catch (e) {
        if (!signal.aborted) {
          proposal = undefined;
          setError(errorMessage(e));
        }
      }
    }
    const visible = () => { if (!document.hidden) void refresh(); };
    void refresh();
    document.addEventListener("visibilitychange", visible);
    return () => {
      request.abort();
      document.removeEventListener("visibilitychange", visible);
    };
  }, []);

  const connected = new Set(Array.isArray(settings.connections) ? settings.connections.map(c => c?.id) : []);
  const matches = [...catalog].filter(([name, [v]]) =>
    (name + " " + v.Description).toLowerCase().includes(query.trim().toLowerCase()));
  const choices = usePagination(matches, "Library skill", query);
  function missing(v: Version) {
    const ids = v.Connections.filter(id => !connected.has(id));
    return !!ids.length && <span className="badge warn">Missing {ids.join(", ")}</span>;
  }
  return <div id="cfg-skills" ref={box}>
    <div className="row"><b className="grow">Library skills</b><a href="/skills" target="_blank" rel="noopener">Manage library ↗</a></div>
    <div id="pinned">
      {error || (bad ? "Fix tahoma.json to select skills." : <>
        {shared ? "Skills need a sandbox with its own home directory." : !catalog.size && "Publish a skill in the library to add it here."}
        {Object.entries(selected).map(([name, version]) => {
          const releases = catalog.get(name) || [];
          const current = releases.find(v => v.Version === version);
          return <div key={name} className="row skill-pin">
            <b className="grow">{name}</b>
            {current ? missing(current) : <span className="badge warn">Unknown version</span>}
            {current && current !== releases[0] && <span className="badge run">v{releases[0].Version} available</span>}
            <select aria-label={"Version of " + name} value={current ? version : ""} onChange={e => set(name, +e.target.value)}>
              {!current && <option disabled value="">Choose version</option>}
              {releases.map(({ Version: v }, i) => <option key={v} value={v}>v{v}{i === 0 && " · latest"}</option>)}
            </select>
            <button className="btn-xs" aria-label={"Remove " + name} onClick={() => set(name, 0)}>Remove</button>
          </div>;
        })}
      </>)}
    </div>
    <details hidden={!!error || bad || shared || !catalog.size} onToggle={e => { if (e.currentTarget.open) input.current?.focus(); }}>
      <summary><Icon name="plus" />Choose skills</summary>
      <input ref={input} type="search" aria-label="Filter library skills" placeholder="Search skills…"
        value={query} onChange={e => setQuery(e.target.value)} />
      {choices.controls}
      <div className="skill-choices" key={choices.index + ":" + query}>
        {matches.length ? choices.rows.map(([name, [latest]]) => <label key={name}>
          <input type="checkbox" checked={Object.hasOwn(selected, name)} onChange={e => set(name, e.target.checked ? latest.Version : 0)} />
          <span><b>{name}</b> {missing(latest)}<br /><span className="sub">{latest.Description}</span></span>
        </label>) : "No matching skills."}
      </div>
    </details>
  </div>;
}
