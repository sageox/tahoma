import { $, ago, api, errorMessage, esc, icon, openModal, toast } from "./lib";
import { state } from "./state";
import type { CoworkerConfig } from "./types";
import { nameHTML } from "./words";

type Files = Record<string, string>;
interface Version {
  Name: string;
  Version: number;
  Description: string;
  Author: string;
  CreatedAt: number;
  Connections: string[];
  Users: { ID: string; Name: string }[];
}

// The API orders releases newest first within each skill.
async function library() {
  const result = new Map<string, Version[]>();
  for (const v of await api<Version[]>("/api/skills")) {
    if (!result.has(v.Name)) result.set(v.Name, []);
    result.get(v.Name)!.push(v);
  }
  return result;
}

const options = (versions: Version[], selected: number) =>
  versions.map(({Version: v}, i) =>
    `<option value="${v}"${v === selected ? " selected" : ""}>v${v}${i === 0 ? " · latest" : ""}</option>`
  ).join("");

export async function skills(): Promise<void> {
  const n = state.navs;
  const catalog = await library();
  if (n !== state.navs) return;
  const main = $("#main")!;
  main.innerHTML = `<div class="row"><h1 class="grow">Skill library</h1>
    <button id="upload-skill">Upload folder</button><input type="file" webkitdirectory hidden id="skill-folder">
    <button class="primary" id="new-skill">${icon("plus")}New skill</button></div>
    <p class="sub">Publish once, then choose a version in each coworker’s Config tab. Updates stay optional.</p>
    <div class="filters"><input id="skill-search" type="search" aria-label="Search skills" placeholder="Search skills or connections…"></div>
    <div class="cfg-main" id="catalog"></div>`;
  const search = $<HTMLInputElement>("#skill-search")!;
  const list = $("#catalog")!;
  const draw = () => {
    const q = search.value.trim().toLowerCase();
    list.replaceChildren();
    for (const versions of catalog.values()) {
      const latest = versions[0];
      if (![latest.Name, latest.Description, ...latest.Connections].join(" ").toLowerCase().includes(q)) continue;
      const card = document.createElement("section");
      card.className = "panel skill-card";
      const users = versions.flatMap(v => v.Users.map(c =>
        `<a href="/c/${encodeURIComponent(c.ID)}/config">${esc(c.Name)}</a> <span class="sub">v${v.Version}</span>`
      ));
      card.innerHTML = `<div class="row"><h2>${esc(latest.Name)}</h2><span class="badge">v${latest.Version}</span>
        <span class="grow"></span><select aria-label="Version history for ${esc(latest.Name)}">${options(versions, latest.Version)}</select>
        <button class="btn-sm">View files</button><button class="btn-sm">Edit</button></div>
        <p></p><div class="row sub"></div>
        <div class="skill-users">${users.length ? "Used by " + users.join(", ") : "No coworkers yet"}</div>`;
      const select = $<HTMLSelectElement>("select", card)!;
      const selected = () => versions[select.selectedIndex];
      const [view, edit] = card.querySelectorAll("button");
      const showVersion = () => {
        const v = selected();
        $("p", card)!.textContent = v.Description;
        $(".sub.row", card)!.innerHTML = `Published ${ago(v.CreatedAt)} by ${nameHTML(v.Author)}
          ${v.Connections.map(c => `<span class="badge">${esc(c)}</span>`).join("")}`;
        edit.disabled = v !== latest;
      };
      select.onchange = showVersion;
      showVersion();
      const open = async (v: Version, readOnly: boolean) => {
        try {
          const all = await api<Files>(`/api/skills/${v.Name}/${v.Version}`);
          if (n !== state.navs) return;
          const files = Object.entries(all).map(([p, text]) => [p.slice(`skills/${v.Name}/`.length), text] as const);
          editor(v.Name, new Map(files), v, readOnly);
        } catch (err) { toast(errorMessage(err)); }
      };
      view.onclick = () => void open(selected(), true);
      edit.onclick = () => void open(latest, false);
      list.append(card);
    }
    if (!list.childElementCount) list.innerHTML = `<div class="cfg-empty">${catalog.size ? "No matching skills." : "Create a skill or upload a folder containing SKILL.md and its supporting text files."}</div>`;
  };
  search.oninput = draw;
  draw();
  $("#new-skill")!.onclick = () => editor("", new Map([["SKILL.md", ""]]));
  const folder = $<HTMLInputElement>("#skill-folder")!;
  $("#upload-skill")!.onclick = () => folder.click();
  folder.onchange = async () => {
    const entries = [...(folder.files || [])];
    folder.value = "";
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
        const text = new TextDecoder("utf-8", {fatal: true}).decode(await f.arrayBuffer());
        if (text.includes("\0")) throw Error(`${path} must be a text file.`);
        files.set(path, text);
      }
      if (!files.has("SKILL.md")) throw Error("Select a skill folder with SKILL.md at its top level.");
      if (n === state.navs) editor(name, files, catalog.get(name)?.[0]);
    } catch (err) { toast(errorMessage(err)); }
  };
}

function editor(name: string, files: Map<string, string>, base?: Version, readOnly = false) {
  const next = (base?.Version || 0) + 1;
  const title = readOnly ? `${name} v${base!.Version}` : base ? `New version of ${name}` : "New skill";
  const m = openModal(`<div class="skill-editor">
    <div class="row"><h1 class="grow">${esc(title)}</h1><button id="close-skill">${readOnly ? "Close" : "Cancel"}</button></div>
    <label>Skill name<input id="skill-name" placeholder="weekly-report" value="${esc(name)}" ${base ? "readonly" : ""}></label>
    <label>Required connections <span class="sub">Optional · IDs separated by commas</span>
      <input id="skill-connections" value="${esc(base?.Connections.join(", "))}" ${readOnly ? "readonly" : ""}></label>
    <div class="row"><select class="grow" aria-label="Skill files"></select>
      ${readOnly ? "" : '<button id="delete-path" class="btn-sm">Remove file</button>'}</div>
    <textarea spellcheck="false" rows="13" aria-label="File content" ${readOnly ? "readonly" : ""}></textarea>
    ${readOnly ? "" : `<div class="row"><input class="grow" id="skill-path" placeholder="scripts/report.py" aria-label="New file path"><button id="add-path">Add file</button></div>
      <div class="sub">Review all files before sharing. Do not include secrets. Publishing saves a complete version and leaves current installations unchanged.</div>
      <div class="row"><span class="grow"></span><button class="primary" id="publish">Publish v${next}</button></div>`}
    </div>`, {label: title, page: "skills"});
  $("#close-skill", m)!.onclick = () => m.close();
  const input = $<HTMLInputElement>("#skill-name", m)!;
  const select = $<HTMLSelectElement>("select", m)!;
  const text = $<HTMLTextAreaElement>("textarea", m)!;
  function show(path: string) {
    select.replaceChildren(...[...files.keys()].sort().map(p => new Option(p, p)));
    select.value = path;
    text.value = files.get(path)!;
    if (!readOnly) $<HTMLButtonElement>("#delete-path", m)!.disabled = path === "SKILL.md";
  }
  select.onchange = () => show(select.value);
  show("SKILL.md");
  if (readOnly) return;
  input.onchange = () => {
    if (!files.get("SKILL.md")) {
      files.set("SKILL.md", `---\nname: ${input.value.trim()}\ndescription: ""\n---\n\n`);
      show("SKILL.md");
    }
  };
  text.oninput = () => files.set(select.value, text.value);
  $("#delete-path", m)!.onclick = () => {
    files.delete(select.value);
    show("SKILL.md");
  };
  const path = $<HTMLInputElement>("#skill-path", m)!;
  $("#add-path", m)!.onclick = () => {
    const p = path.value.trim();
    if (!p || files.has(p)) return toast("Enter a new file path.");
    files.set(p, "");
    path.value = "";
    show(p);
    text.focus();
  };
  const publish = $<HTMLButtonElement>("#publish", m)!;
  publish.onclick = async () => {
    publish.disabled = true;
    const name = input.value.trim();
    const connections = $<HTMLInputElement>("#skill-connections", m)!.value.split(",").map(s => s.trim()).filter(Boolean);
    try {
      await api("/api/skills", {
        name, base: next - 1, connections,
        files: Object.fromEntries([...files].map(([p, content]) => [`skills/${name}/${p}`, content])),
      });
      m.close();
      toast(`Published ${name} v${next}`);
      if (location.pathname === "/skills") await skills();
    } catch (err) {
      publish.disabled = false;
      toast(errorMessage(err));
    }
  };
}

// Edit the same draft as tahoma.json. Saving, discarding and restoring all
// follow the normal coworker revision path.
export function skillPicker(config: () => Partial<CoworkerConfig>, files: () => Files, sync: () => void) {
  const box = $("#cfg-skills")!;
  let catalog: Map<string, Version[]> | undefined;
  let invalid = false;
  box.innerHTML = `<div class="row"><b class="grow">Library skills</b><a href="/skills" target="_blank" rel="noopener">Manage library ↗</a></div>
    <div id="pinned"></div>
    <details><summary>${icon("plus")}Choose skills</summary>
      <input type="search" aria-label="Filter library skills" placeholder="Search skills…"><div class="skill-choices"></div>
    </details>`;
  const pins = $("#pinned", box)!;
  const menu = $<HTMLDetailsElement>("details", box)!;
  const search = $<HTMLInputElement>("input", box)!;
  const choices = $(".skill-choices", box)!;
  menu.ontoggle = () => { if (menu.open) search.focus(); };
  function set(name: string, version: number) {
    const cfg = config();
    if (version && Object.keys(files()).some(p => p.startsWith(`skills/${name}/`))) {
      toast(`Remove local skills/${name}/ files before selecting this skill.`);
      draw();
      return;
    }
    const versions = {...cfg.skill_versions};
    if (version) versions[name] = version;
    else delete versions[name];
    if (Object.keys(versions).length) cfg.skill_versions = versions;
    else delete cfg.skill_versions;
    sync();
    draw();
  }
  function draw() {
    if (!catalog) return;
    const cfg = config();
    const selected = cfg.skill_versions || {};
    const shared = cfg.sandbox === "local" || cfg.sandbox === "machine";
    pins.replaceChildren();
    menu.hidden = invalid || shared || !catalog.size;
    if (invalid || typeof selected !== "object" || Array.isArray(selected)) {
      menu.hidden = true;
      pins.textContent = "Fix tahoma.json to select skills.";
      return;
    }
    if (shared || !catalog.size) {
      pins.textContent = shared ? "Skills need a sandbox with its own home directory." : "Publish a skill in the library to add it here.";
    }
    const connected = new Set(Array.isArray(cfg.connections) ? cfg.connections.map(c => c?.id) : []);
    const missing = (v: Version) => {
      const ids = v.Connections.filter(id => !connected.has(id));
      return ids.length ? `<span class="badge warn">Missing ${esc(ids.join(", "))}</span>` : "";
    };
    for (const [name, version] of Object.entries(selected)) {
      const releases = catalog.get(name) || [];
      const current = releases.find(v => v.Version === version);
      const row = document.createElement("div");
      row.className = "row skill-pin";
      row.innerHTML = `<b class="grow">${esc(name)}</b>
        ${current ? missing(current) : '<span class="badge warn">Unknown version</span>'}
        ${current && current !== releases[0] ? `<span class="badge run">v${releases[0].Version} available</span>` : ""}
        <select aria-label="Version of ${esc(name)}">${current ? "" : "<option disabled selected>Choose version</option>"}${options(releases, version)}</select>
        <button class="btn-xs" aria-label="Remove ${esc(name)}">Remove</button>`;
      const select = $<HTMLSelectElement>("select", row)!;
      select.onchange = () => set(name, +select.value);
      $("button", row)!.onclick = () => set(name, 0);
      pins.append(row);
    }
    const q = search.value.trim().toLowerCase();
    choices.replaceChildren();
    for (const [name, [latest]] of catalog) {
      if (!`${name} ${latest.Description}`.toLowerCase().includes(q)) continue;
      const label = document.createElement("label");
      label.innerHTML = `<input type="checkbox" ${Object.hasOwn(selected, name) ? "checked" : ""}>
        <span><b>${esc(name)}</b> ${missing(latest)}<br><span class="sub">${esc(latest.Description)}</span></span>`;
      const checkbox = $<HTMLInputElement>("input", label)!;
      checkbox.onchange = () => set(name, checkbox.checked ? latest.Version : 0);
      choices.append(label);
    }
    if (!choices.childElementCount) choices.textContent = "No matching skills.";
  }
  search.oninput = draw;
  // Manage library opens a second tab. Refresh the options when returning
  // without replacing the coworker's unsaved draft.
  async function refresh() {
    try {
      catalog = await library();
      if (box.isConnected) draw();
    } catch (err) {
      pins.textContent = errorMessage(err);
      menu.hidden = true;
    }
  }
  void refresh();
  state.listen = () => { if (!document.hidden) void refresh(); };
  return (bad = false) => {
    invalid = bad;
    draw();
  };
}
