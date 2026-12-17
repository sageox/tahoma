// Groups sort the sidebar's coworkers (groups.go). A person drags a coworker onto a group to
// move it there, or onto the coworkers above the groups to take it out of every group; on a
// phone, where nothing drags, the Group field on the coworker's page does the same. Groups are
// the same for everyone signed in; which ones are collapsed is kept in this browser.

import { useRef, useState, type DragEvent } from "react";
import { $, api, errorMessage, esc, toast } from "./lib";
import { renderNavigation, sidebar } from "./nav";
import { coworkerById, state } from "./state";
import type { CoworkerSummary } from "./types";
import { Dialog, Icon, Picture } from "./ui";
import { stateWord } from "./words";

// The IDs of the collapsed groups. Where a browser denies the dashboard storage, reading
// localStorage throws, and every group starts open.
const folded = new Set<number>(
  (() => {
    try {
      return JSON.parse(localStorage.groupsFolded || "[]") as number[];
    } catch {
      return [];
    }
  })()
);

const saveFolded = (): void => {
  try {
    localStorage.groupsFolded = JSON.stringify([...folded]);
  } catch {
    // storage disabled
  }
};

const dragType = "application/x-tahoma-coworker";

export function Groups({ edit }: { edit: (id: number) => void }) {
  const [dragging, setDragging] = useState(false);
  const [over, setOver] = useState<number>();
  const cur = location.pathname.split("/")[2];
  const known = new Set(state.groups.map(g => g.ID));

  function fold(id: number) {
    if (folded.has(id)) folded.delete(id);
    else folded.add(id);
    saveFolded();
    renderNavigation();
  }

  function end() {
    setDragging(false);
    setOver(undefined);
  }

  function dropTarget(id: number, cls: string) {
    return {
      className: cls + (over === id ? " over" : ""),
      "data-g": id,
      onDragOver(e: DragEvent) {
        if (!e.dataTransfer.types.includes(dragType)) return;
        e.preventDefault();
        e.dataTransfer.dropEffect = "move";
        setOver(id);
      },
      onDrop(e: DragEvent) {
        if (!e.dataTransfer.types.includes(dragType)) return;
        e.preventDefault();
        end(); // Moving the row can remove it before dragend fires.
        moveToGroup(e.dataTransfer.getData(dragType), id);
      },
    };
  }

  function row(c: CoworkerSummary) {
    const status = c.State === "running" && c.Running > 1 ? c.Running + " running" : stateWord(c.State);
    return <a key={c.ID} href={"/c/" + c.ID} draggable data-cw={c.ID} className={cur === c.ID ? "on" : ""}
      onDragStart={e => {
        e.dataTransfer.setData(dragType, c.ID);
        e.dataTransfer.effectAllowed = "move";
        e.dataTransfer.setDragImage(e.currentTarget, 16, 14);
        setDragging(true);
      }}>
      <span className={"dot " + c.State} /><Picture src={c.Picture} />{c.Name}
      <span className="grow" /><span className={"cwstate " + c.State}>{status}</span>
    </a>;
  }

  return <div className={"nav" + (dragging ? " dragging" : "")} id="cwnav" onDragEnd={end}
    onDragLeave={e => { if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setOver(undefined); }}>
    <div {...dropTarget(0, "grp loose")}>{state.coworkers.filter(c => !known.has(c.Group)).map(row)}</div>
    {state.groups.map(g => {
      const mine = state.coworkers.filter(c => c.Group === g.ID);
      const shut = folded.has(g.ID);
      // The active coworker and running turns stay visible even in a collapsed group.
      const shown = shut ? mine.filter(c => c.ID === cur || c.Running) : mine;
      return <div key={g.ID} {...dropTarget(g.ID, shut ? "grp shut" : "grp")}>
        <div className="gh">
          <button className="gt" aria-expanded={!shut} onClick={() => fold(g.ID)}>
            <Icon name="chevron-right" className="icon chev" /><span className="gn">{g.Name}</span><span className="gc">{mine.length}</span>
          </button>
          <button className="ge" title="Rename or delete" aria-label={"Rename or delete " + g.Name}
            onClick={() => edit(g.ID)}><Icon name="pencil" /></button>
        </div>
        {shown.map(row)}
        {!shut && !mine.length && <div className="gempty">Drag coworkers here</div>}
      </div>;
    })}
  </div>;
}

export function updateGroupField() {
  // The coworker page's Group field, there but hidden until the first group exists.
  const sel = $<HTMLSelectElement>("#groupsel");
  if (sel && sel.dataset.cw) {
    sel.innerHTML = groupOptions(sel.dataset.cw);
    const dt = $<HTMLElement>("#groupdt");
    const dd = $<HTMLElement>("#groupdd");
    if (dt && dd) dt.hidden = dd.hidden = !state.groups.length;
  }
}

// groupOptions is the Group field's choices on coworker id's page, its group chosen.
export function groupOptions(id: string): string {
  const c = coworkerById(id);
  return (
    `<option value="0">None</option>` +
    state.groups
      .map((g) => `<option value="${g.ID}"${c?.Group === g.ID ? " selected" : ""}>${esc(g.Name)}</option>`)
      .join("")
  );
}

// moveToGroup puts coworker id in group (0: in none). The sidebar shows it there at once. Each
// coworker's moves are sent one after another (moves): sent together, two quick moves could
// reach Tahoma in reverse order and save the first. When Tahoma refuses one, as it does
// a group someone deleted meanwhile, the sidebar is read again to show what it saved.
const moves: Record<string, Promise<unknown>> = {};

export function moveToGroup(id: string, group: number): void {
  const c = coworkerById(id);
  if (!c || c.Group === group) return;
  c.Group = group;
  renderNavigation();
  const send = () =>
    api(`/api/coworkers/${encodeURIComponent(id)}/group`, { Group: group }).catch((e) => {
      toast(errorMessage(e));
      return sidebar().catch(() => {});
    });
  moves[id] = (moves[id] || Promise.resolve()).then(send);
}

export function GroupDialog({ id, close }: { id: number; close: () => void }) {
  const g = state.groups.find(x => x.ID === id);
  const [name, setName] = useState(g?.Name || "");
  const form = useRef<HTMLFormElement>(null);
  const [busy, setBusy] = useState(false);

  async function send(remove: boolean) {
    if (!remove && g && name.trim() === g.Name) return close();
    setBusy(true);
    try {
      if (remove && g) {
        await api(`/api/groups/${g.ID}/delete`, {});
        folded.delete(g.ID);
        saveFolded();
      } else {
        await api(g ? `/api/groups/${g.ID}/rename` : "/api/groups", { Name: name });
      }
      if (form.current) close();
      await sidebar();
    } catch (e) {
      if (form.current) toast(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return <Dialog aria-labelledby="g-title" onClose={close}>
    <div className="narrow"><form ref={form} onSubmit={e => { e.preventDefault(); void send(false); }}>
      <h1 id="g-title">{g ? "Edit group" : "New group"}</h1>
      <div className="sub" style={{ marginBottom: 14 }}>
        {g ? `Deleting ${g.Name} keeps its coworkers: they move out of every group.`
          : "Drag coworkers onto it in the sidebar, or pick it on a coworker's page. Everyone signed in sees the same groups."}
      </div>
      <div className="form"><label htmlFor="g_name">Name</label>
        <input id="g_name" required placeholder="Reviewers" value={name}
          onFocus={e => e.target.select()} onChange={e => setName(e.target.value)} />
      </div>
      <div className="row" style={{ marginTop: 16 }}>
        {g && <button type="button" className="danger" id="g_del" disabled={busy} onClick={() => void send(true)}>Delete group</button>}
        <span className="grow" />
        <button type="button" onClick={close}>Cancel</button>
        <button className="primary" id="g_go" disabled={busy}>{g ? "Rename" : "Create"}</button>
      </div>
    </form></div>
  </Dialog>;
}
