import { useEffect, useRef, useState, type ChangeEvent } from "react";
import { api, errorMessage, toast } from "./lib";
import { go } from "./nav";
import { coworkerById } from "./state";
import type { CoworkerDetail, ImportedFolder, ImportState, ModelOption } from "./types";
import { Dialog } from "./ui";
import { choiceRisk, createConfirm, imageRisk, importAfter, importedImageWarns, readTahomaJSON, setupRisk } from "./words";

function Warning({ id, text }: { id: string; text: string }) {
  return <div className="fieldwarn" id={id} role="status" hidden={!text}
    style={id === "n_setup_warn" ? { marginBottom: 14 } : undefined}>{text}</div>;
}

const harnesses = ["claude", "codex", "opencode", "script"];
const sandboxes = ["local", "docker", "e2b", "nitro", "daytona", "rex"];

export function NewCoworker({ close }: { close: () => void }) {
  const folder = useRef<HTMLInputElement>(null);
  const [values, setValues] = useState<Record<string, string>>({});
  const [imported, setImported] = useState<ImportState>({ files: {}, settings: {}, image: "" });
  const [message, setMessage] = useState("AGENTS.md, SOUL.md, setup.sh and skills/, from an export or another agent tool");
  const [defaults, setDefaults] = useState<CoworkerDetail | null>();
  const [models, setModels] = useState<ModelOption[]>();
  const [busy, setBusy] = useState(false);
  const harness = values["#n_h"] || "";
  const sandbox = values["#n_sb"] || "";
  const model = values["#n_model"] || "";
  const image = values["#n_img"] || "";

  useEffect(() => {
    const controller = new AbortController();
    api<CoworkerDetail>("/api/coworkers/tahoma", undefined, controller.signal)
      .then(setDefaults).catch(() => setDefaults(null));
    return () => controller.abort();
  }, []);

  // A model belongs to its harness. Ignore late replies and allow a typed model
  // if there is no list. An imported model can be absent from the list.
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    setModels(undefined);
    api<ModelOption[]>("/api/models?harness=" + encodeURIComponent(harness), undefined, signal)
      .catch(() => []).then(rows => { if (!signal.aborted) setModels(rows || []); });
    return () => controller.abort();
  }, [harness]);

  function field(id: string) {
    return {
      id, value: values["#" + id] || "",
      onChange(e: ChangeEvent<HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement>) {
        const value = e.target.value;
        setValues(prev => ({ ...prev, ["#" + id]: value, ...(id === "n_h" && { "#n_model": "" }) }));
      },
    };
  }

  function risk(key: "harness" | "sandbox", choice: string) {
    const value = choice || defaults?.config?.[key] || "";
    if (!choice && defaults === null) return `Tahoma couldn't say what its default ${key} is: choose one.`;
    const why = choiceRisk(key, value, imported.settings.args);
    return why && !choice ? `The default here is ${value}. ` + why : why;
  }
  const warnImage = importedImageWarns(image, imported);

  // Read everything before updating fields, so a failed import leaves the
  // previous folder intact and a successful one replaces all its hidden files.
  async function read(files: FileList) {
    setBusy(true);
    try {
      const got = await importFolder(files);
      for (const key in got.form) {
        if (key !== "#n_ins" && key !== "#n_soul") got.form[key] = got.form[key].replace(/[\r\n]/g, "");
      }
      setValues(prev => ({ ...prev, ...got.form, "#n_name": prev["#n_name"] || got.form["#n_name"] || "" }));
      setImported(prev => importAfter(prev, got, got.form["#n_img"]));
      setMessage(got.seen.length
        ? `Imported ${got.seen.join(", ")}. Memory and schedules are not imported.`
        : "No AGENTS.md, SOUL.md, setup.sh, skills/ or tahoma.json in that folder.");
    } catch (e) {
      setMessage("That folder was not imported: " + errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  async function create() {
    if (!defaults && (!harness || !sandbox)) {
      toast("Choose a harness and a sandbox: Tahoma couldn't say what its defaults are.");
      return;
    }
    const ask = createConfirm({
      harness: harness || defaults?.config?.harness || "",
      sandbox: sandbox || defaults?.config?.sandbox || "",
      args: imported.settings.args,
      setup: !!imported.files["setup.sh"],
      image: warnImage,
    });
    if (ask && !confirm(ask)) return;
    const files = { ...imported.files };
    if (values["#n_soul"]?.trim()) files["SOUL.md"] = values["#n_soul"];
    setBusy(true);
    try {
      const created = await api<{ ID: string }>("/api/coworkers", {
        ...imported.settings,
        name: values["#n_name"] || "",
        handle: values["#n_handle"] || "",
        instructions: values["#n_ins"] || "",
        files, harness, model, sandbox, image,
        channel: values["#n_ch"] || "",
        repos: (values["#n_repos"] || "").split(",").map(s => s.trim()).filter(Boolean),
      });
      if (!folder.current) return;
      close();
      go("/c/" + created.ID);
    } catch (e) {
      if (folder.current) toast(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return <Dialog aria-labelledby="new-title" onClose={close}>
    <div>
      <h1 id="new-title" tabIndex={-1} data-focus>New coworker</h1>
      <div className="sub" style={{ marginBottom: 14 }}>
        Or just ask <b>{coworkerById("tahoma")?.Name || "the root coworker"}</b> in Slack: “create Finch to triage Sentry in #ops, use codex”.
      </div>
      <div className="row" style={{ marginBottom: 14 }}>
        <button id="n_pick" disabled={busy} onClick={() => folder.current?.click()}>Import a folder…</button>
        <input id="n_dir" ref={folder} type="file" webkitdirectory="" hidden
          onChange={e => { if (e.target.files?.length) void read(e.target.files); }} />
        <span className="sub" id="n_got">{message}</span>
      </div>
      <Warning id="n_setup_warn" text={setupRisk(imported.files["setup.sh"])} />
      <div className="form">
        <label htmlFor="n_name">Name</label><input {...field("n_name")} placeholder="Paul Bunyan" />
        <label htmlFor="n_handle">Slack handle</label><input {...field("n_handle")} placeholder="Optional: @bunyan instead of @paul-bunyan" />
        <label htmlFor="n_ins">Instructions (AGENTS.md)</label><textarea {...field("n_ins")} rows={5} placeholder="You triage new Sentry issues…" />
        <label htmlFor="n_soul">Soul (SOUL.md)</label><textarea {...field("n_soul")} rows={3} placeholder="Optional. Who it is: warm and direct, short answers…" />
        <label htmlFor="n_h">Harness</label>
        <select {...field("n_h")}>
          <option value="">default{defaults?.config?.harness && ` (${defaults.config.harness})`}</option>
          {harnesses.map(h => <option key={h} value={h}>{h === "script" ? "script (tests only)" : h}</option>)}
          {harness && !harnesses.includes(harness) && <option>{harness}</option>}
        </select>
        <Warning id="n_h_warn" text={risk("harness", harness)} />
        <label htmlFor="n_model">Model</label>
        {models?.length === 0 ? <input {...field("n_model")} placeholder="harness default" /> :
          <select {...field("n_model")} disabled={!models}>
            <option value="">harness default</option>
            {models?.map(m => <option key={m.ID} value={m.ID}>{m.ID}{m.Description && " · " + m.Description}</option>)}
            {model && !models?.some(m => m.ID === model) && <option>{model}</option>}
          </select>}
        <label htmlFor="n_sb">Sandbox</label>
        <select {...field("n_sb")}>
          <option value="">default{defaults?.config?.sandbox && ` (${defaults.config.sandbox})`}</option>
          {sandboxes.map(s => <option key={s} value={s}>{s === "local" ? "local (not isolated)" : s}</option>)}
          {sandbox && !sandboxes.includes(sandbox) && <option>{sandbox}</option>}
        </select>
        <Warning id="n_sb_warn" text={risk("sandbox", sandbox)} />
        <label htmlFor="n_img">Image</label><input {...field("n_img")} placeholder="tahoma-base:latest / E2B template / Daytona snapshot / Rex server" />
        <Warning id="n_img_warn" text={warnImage ? imageRisk(image) : ""} />
        <label htmlFor="n_repos">Repos</label><input {...field("n_repos")} placeholder="owner/repo, owner/other" />
        <label htmlFor="n_ch">Slack channel</label><input {...field("n_ch")} placeholder="#ops" />
      </div>
      <div className="row" style={{ marginTop: 16, justifyContent: "flex-end" }}>
        <button onClick={close}>Cancel</button>
        <button className="primary" id="n_go" disabled={busy || defaults === undefined} onClick={create}>Create</button>
      </div>
    </div>
  </Dialog>;
}

// importFolder reads a folder holding AGENTS.md, SOUL.md, setup.sh, skills/ and an export's
// tahoma.json: the values for the new-coworker form's fields (form, by selector), the
// files the form has no field for (setup.sh and skills), and the settings it has none
// for. An export's memory and schedules are not imported.
async function importFolder(list: FileList): Promise<ImportedFolder> {
  const got: ImportedFolder = { form: {}, files: {}, settings: {}, seen: [] };
  for (const f of Array.from(list)) {
    const [dir, ...rest] = f.webkitRelativePath.split("/");
    const p = rest.join("/");
    got.form["#n_name"] ||= dir;
    if (p === "AGENTS.md") got.form["#n_ins"] = await f.text();
    else if (p === "SOUL.md") got.form["#n_soul"] = await f.text();
    else if (p === "setup.sh" || p.startsWith("skills/")) got.files[p] = await f.text();
    else if (p === "tahoma.json") {
      const {
        fields: { name, handle, harness, model, sandbox, image, repos, channel },
        settings,
      } = readTahomaJSON(await f.text());
      got.settings = settings;
      Object.entries({
        "#n_name": name,
        "#n_handle": handle,
        "#n_h": harness,
        "#n_model": model,
        "#n_sb": sandbox,
        "#n_img": image,
        "#n_ch": channel,
        "#n_repos": repos?.join(", "),
      }).forEach(([k, v]) => {
        if (v) got.form[k] = v;
      });
    } else continue;
    const what = p.startsWith("skills/") ? "skills" : p;
    if (!got.seen.includes(what)) got.seen.push(what);
  }
  return got;
}
