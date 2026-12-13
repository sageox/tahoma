// Groups sort the sidebar's coworkers (groups.go). A person drags a coworker onto a group to
// move it there, or onto the coworkers above the groups to take it out of every group; on a
// phone, where nothing drags, the Group field on the coworker's page does the same. Groups are
// the same for everyone signed in; which ones are collapsed is kept in this browser.

import { $, api, errorMessage, esc, icon, openModal, pic, toast } from "./lib";
import { setNavigation, sidebar } from "./nav";
import { coworkerById, state } from "./state";
import type { CoworkerSummary } from "./types";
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

// cwState is the word beside a coworker's dot in the sidebar: its state, the same as its dot's,
// with how many turns it has running when it is running more than one. A paused coworker whose
// turns are still stopping says paused.
const cwState = (c: CoworkerSummary): string =>
  c.State === "running"
    ? `<span class="cwstate running">${c.Running > 1 ? `${c.Running} running` : "running"}</span>`
    : `<span class="cwstate ${esc(c.State)}">${esc(stateWord(c.State))}</span>`;

// drawCoworkers draws the sidebar's coworkers from coworkers and groups: those in no group
// first, as the sidebar showed every coworker before there were groups, then each group.
export function drawCoworkers(): void {
  const cur = location.pathname.split("/")[2];
  const row = (c: CoworkerSummary) =>
    `<a href="/c/${esc(c.ID)}" draggable="true" data-cw="${esc(c.ID)}" class="${cur === c.ID ? "on" : ""}"><span class="dot ${esc(c.State)}"></span>${pic(c.Picture)}${esc(c.Name)}<span class="grow"></span>${cwState(c)}</a>`;
  const known = new Set(state.groups.map((g) => g.ID));
  const cwnav = $<HTMLElement>("#cwnav");
  if (cwnav) {
    // No whitespace inside the first block: while a coworker is dragged, an empty one (:empty)
    // shows where to drop it to take it out of its group.
    cwnav.innerHTML =
      `<div class="grp loose" data-g="0">${state.coworkers
        .filter((c) => !known.has(c.Group))
        .map(row)
        .join("")}</div>` +
      state.groups
        .map((g) => {
          const mine = state.coworkers.filter((c) => c.Group === g.ID);
          const shut = folded.has(g.ID);
          // A collapsed group still shows the coworker whose page is open, so the sidebar says where
          // you are, and the coworkers with a turn running, each saying it is running.
          const shown = shut ? mine.filter((c) => c.ID === cur || c.Running) : mine;
          return `<div class="grp${shut ? " shut" : ""}" data-g="${g.ID}"><div class="gh">
      <button class="gt" aria-expanded="${!shut}" onclick="fold(${g.ID})">${icon("chevron-right", "icon chev")}<span class="gn">${esc(g.Name)}</span><span class="gc">${mine.length}</span></button>
      <button class="ge" title="Rename or delete" aria-label="Rename or delete ${esc(g.Name)}" onclick="groupDialog(${g.ID})">${icon("pencil")}</button></div>
      ${shown.map(row).join("")}${shut || mine.length ? "" : `<div class="gempty">Drag coworkers here</div>`}</div>`;
        })
        .join("");
  }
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

export function fold(id: number): void {
  if (folded.has(id)) folded.delete(id);
  else folded.add(id);
  saveFolded();
  drawCoworkers();
  $<HTMLButtonElement>(`.grp[data-g="${id}"] .gt`)?.focus(); // the redraw replaced the button that had focus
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
  drawCoworkers();
  const send = () =>
    api(`/api/coworkers/${encodeURIComponent(id)}/group`, { Group: group }).catch((e) => {
      toast(errorMessage(e));
      return sidebar().catch(() => {});
    });
  moves[id] = (moves[id] || Promise.resolve()).then(send);
}

// Dragging a coworker's row: the group under the pointer (.over) is where it will go. Only a
// drag that started on a coworker's row carries dragType, so a link or file dragged in from
// elsewhere is not taken for one.
const dragType = "application/x-tahoma-coworker";

export function initGroupDrag(): void {
  const navEl = $<HTMLElement>("#cwnav");
  if (!navEl) return;
  let over: HTMLElement | null = null;
  const mark = (g: HTMLElement | null) => {
    if (over !== g) {
      over?.classList.remove("over");
      over = g;
      g?.classList.add("over");
    }
  };
  const target = (e: DragEvent): HTMLElement | null =>
    e.dataTransfer?.types.includes(dragType)
      ? ((e.target as Element | null)?.closest<HTMLElement>(".grp") ?? null)
      : null;

  navEl.addEventListener("dragstart", (e) => {
    const a = (e.target as Element | null)?.closest<HTMLAnchorElement>("a[data-cw]");
    if (!a || !a.dataset.cw || !e.dataTransfer) return;
    e.dataTransfer.setData(dragType, a.dataset.cw);
    e.dataTransfer.effectAllowed = "move";
    e.dataTransfer.setDragImage(a, 16, 14); // the whole row, not only its picture when that was grabbed
    navEl.classList.add("dragging");
  });
  navEl.addEventListener("dragover", (e) => {
    const g = target(e);
    mark(g);
    if (g && e.dataTransfer) {
      e.preventDefault();
      e.dataTransfer.dropEffect = "move";
    }
  });
  navEl.addEventListener("dragleave", (e) => {
    if (!navEl.contains(e.relatedTarget as Node | null)) mark(null);
  });
  // A drop redraws the sidebar, which removes the dragged row before its dragend could reach
  // navEl, so the drop ends the drag here too.
  const end = () => {
    navEl.classList.remove("dragging");
    mark(null);
  };
  navEl.addEventListener("dragend", end);
  navEl.addEventListener("drop", (e) => {
    const g = target(e);
    end();
    if (!g || !e.dataTransfer) return;
    e.preventDefault();
    moveToGroup(e.dataTransfer.getData(dragType), +(g.dataset.g || 0));
  });
}

// groupDialog makes a group or, given one's ID, renames or deletes it.
export function groupDialog(id?: number): void {
  setNavigation(false);
  const g = state.groups.find((x) => x.ID === id);
  const m = openModal(
    `<div class="narrow"><form><h1 id="g-title">${g ? "Edit group" : "New group"}</h1>
    <div class="sub" style="margin-bottom:14px">${
      g
        ? `Deleting ${esc(g.Name)} keeps its coworkers: they move out of every group.`
        : "Drag coworkers onto it in the sidebar, or pick it on a coworker's page. Everyone signed in sees the same groups."
    }</div>
    <div class="form"><label for="g_name">Name</label><input id="g_name" required placeholder="Reviewers" value="${esc(g?.Name)}"></div>
    <div class="row" style="margin-top:16px">${g ? `<button type="button" class="danger" id="g_del">Delete group</button>` : ""}<span class="grow"></span>
      <button type="button" onclick="this.closest('.modal').close()">Cancel</button><button class="primary" id="g_go">${g ? "Rename" : "Create"}</button></div></form></div>`,
    { labelBy: "g-title" }
  );
  const name = $<HTMLInputElement>("#g_name", m)!;
  name.select();
  // Each button is disabled while its request is out, so a second press sends nothing twice.
  const send = async (b: HTMLButtonElement, f: () => Promise<unknown>) => {
    b.disabled = true;
    try {
      await f();
      m.close();
      await sidebar();
    } catch (e) {
      toast(errorMessage(e));
    } finally {
      b.disabled = false;
    }
  };
  const form = $<HTMLFormElement>("form", m)!;
  form.onsubmit = (e) => {
    e.preventDefault();
    if (g && name.value.trim() === g.Name) {
      m.close();
      return; // nothing to change
    }
    void send($<HTMLButtonElement>("#g_go", m)!, () =>
      g
        ? api(`/api/groups/${g.ID}/rename`, { Name: name.value })
        : api("/api/groups", { Name: name.value })
    );
  };
  if (g) {
    const delBtn = $<HTMLButtonElement>("#g_del", m)!;
    delBtn.onclick = (e) =>
      void send(e.currentTarget as HTMLButtonElement, async () => {
        await api(`/api/groups/${g.ID}/delete`, {});
        folded.delete(g.ID);
        saveFolded();
      });
  }
}
