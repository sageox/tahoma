import { $, ago, coworkerSelect, esc, later, pager, tableBox } from "./lib";
import type { AuditRow } from "./types";
import { nameHTML } from "./words";

// auditLog fills el with intro, the audit log's filters and its rows: every coworker's,
// or only coworker's.
export function auditLog(el: HTMLElement, coworker: string, intro: string): void {
  el.innerHTML = `${intro}<div class="filters">${coworker ? "" : coworkerSelect("acw", "")}
    <select id="akind"><option value="">All</option><option value="changes">Config changes</option><option value="secrets">Secrets</option>
    <option value="connections">Connect / revoke</option><option value="calls">Service calls</option></select>
    <input id="aq" placeholder="Search actor, action, detail…"></div><div id="auditrows"></div>`;
  const load = () =>
    pager<AuditRow>(
      $<HTMLElement>("#auditrows")!,
      (next) =>
        "/api/audit?" +
        new URLSearchParams({
          coworker: coworker || $<HTMLSelectElement>("#acw")?.value || "",
          kind: $<HTMLSelectElement>("#akind")?.value || "",
          q: $<HTMLInputElement>("#aq")?.value || "",
          before: next || "",
        }),
      (rows) =>
        tableBox(
          "Audit log",
          `<th>When</th><th>Actor</th>${coworker ? "" : "<th>Coworker</th>"}<th>Action</th><th>Detail</th>`,
          rows
            .map(
              (a) =>
                `<tr><td class="sub">${ago(a.at)}</td><td>${nameHTML(a.actor)}</td>${coworker ? "" : `<td>${esc(a.coworker)}</td>`}<td>${esc(a.action)}</td><td class="full">${esc(String(a.detail).slice(0, 200))}</td></tr>`
            )
            .join("")
        ),
      `<div class="empty">Nothing yet.</div>`
    );
  const akind = $<HTMLSelectElement>("#akind");
  const aq = $<HTMLInputElement>("#aq");
  if (akind) akind.onchange = load;
  if (aq) aq.oninput = later(load);
  if (!coworker) {
    const acw = $<HTMLSelectElement>("#acw");
    if (acw) acw.onchange = load;
  }
  load();
}

export async function audit(): Promise<void> {
  auditLog(
    $<HTMLElement>("#main")!,
    "",
    `<h1>Audit log</h1><div class="sub" style="margin-bottom:16px">Who changed what. Secret values are never recorded.</div>`
  );
}
