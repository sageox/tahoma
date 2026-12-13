import {
  $,
  ago,
  api,
  coworkerSelect,
  dur,
  errorMessage,
  esc,
  getPager,
  icon,
  money,
  pager,
  stateBadge,
  tableBox,
  toast,
} from "./lib";
import { go } from "./nav";
import { state } from "./state";
import type { Run } from "./types";
import { nameHTML } from "./words";

// The Turns page: every turn across all coworkers, by state, and the turns whose leak scan
// flagged a credential (state "flagged"), which a person marks reviewed once they have
// decided whether to revoke it. base is the path it was opened at, /runs or /turns.
export async function runs(runState: string, cw: string, base = "/runs"): Promise<void> {
  const href = (s: string, c: string) =>
    base + (s ? "/" + s : "") + (c ? "?coworker=" + encodeURIComponent(c) : "");
  const flagged = runState === "flagged";
  $<HTMLElement>("#main")!.innerHTML = `<h1>Turns</h1><div class="sub">${
    flagged
      ? "Turns whose output held a credential, which Tahoma redacted. Decide whether to revoke it, then mark the turn reviewed."
      : "Every turn across all coworkers, newest first."
  }</div>
    <div class="tabs">${["", "running", "queued", "failed", "succeeded", "cancelled", "flagged"]
      .map((s) => `<a href="${href(s, cw)}" class="${runState === s ? "on" : ""}">${s || "all"}</a>`)
      .join("")}</div>
    <div class="filters">${coworkerSelect("rcw", cw)}</div><div id="runrows"></div>`;
  const rcw = $<HTMLSelectElement>("#rcw");
  if (rcw) rcw.onchange = (e) => go(href(runState, (e.target as HTMLSelectElement).value));
  const url = (next: string | undefined) =>
    "/api/runs?" + new URLSearchParams({ state: runState, coworker: cw, before: next || "" });
  const p = pager<Run>(
    $<HTMLElement>("#runrows")!,
    url,
    flagged
      ? flaggedRows
      : (rs) =>
          tableBox(
            "Turns",
            `<th>Turn</th><th>Coworker</th><th>Trigger</th><th>Prompt</th><th>State</th><th class="num">Attempts</th><th class="num">Time</th><th class="num">Cost</th><th>When</th>`,
            rs
              .map(
                (r) => `<tr class="click" onclick="go('/conv/${r.Conversation}')"><td>${r.ID}</td><td>${esc(r.Coworker)}</td><td>${esc(r.TriggerKind)}</td>
        <td class="full">${esc(r.Prompt)}</td><td>${stateBadge(r.State)}${r.Flagged ? ` <span class="badge ${r.FlagReviewedAt ? "" : "bad"}">flagged</span>` : ""}</td><td class="num">${r.Attempts}</td>
        <td class="num">${dur(r.StartedAt, r.EndedAt || null)}</td><td class="num">${money(r.CostUSD)}</td><td class="sub">${ago(r.CreatedAt)}</td></tr>`
              )
              .join("")
          ),
    `<div class="empty">${flagged ? "No flagged turns." : "No turns."}</div>`
  );
  state.timer = setInterval(() => {
    if (!document.hidden && !state.leaving) void p.refresh();
  }, 3000);
}

// flaggedRows is the Flagged tab's table: the unreviewed turns, then the reviewed ones, muted,
// with who reviewed each and when.
function flaggedRows(rs: Run[]): string {
  return tableBox(
    "Flagged turns",
    `<th>Turn</th><th>Coworker</th><th>What it held</th><th>Prompt</th><th>When</th><th>Review</th>`,
    rs
      .map(
        (r) => `<tr class="click${r.FlagReviewedAt ? " reviewed" : ""}" onclick="go('/conv/${r.Conversation}')"><td>${r.ID}</td><td>${esc(r.Coworker)}</td>
      <td>${esc(flagWords(r.Flagged))}</td><td class="full">${esc(r.Prompt)}</td><td class="sub">${ago(r.CreatedAt)}</td>
      <td class="review">${
        r.FlagReviewedAt
          ? `<span class="sub">Reviewed by ${nameHTML(r.FlagReviewedBy)} ${ago(r.FlagReviewedAt)}</span> <button onclick="event.stopPropagation();reviewFlag(${r.ID},false,0,this)">Undo</button>`
          : `<button class="primary" onclick="event.stopPropagation();reviewFlag(${r.ID},true,${r.FlagHits ?? 0},this)">${icon("circle-check")}Mark reviewed</button>`
      }</td></tr>`
      )
      .join("")
  );
}

// reviewFlag marks turn id's flag reviewed, or not reviewed again (reviewed false), then
// reads the list again. hits is the turn's FlagHits as the row shows it: Tahoma refuses
// the review if the scan has found more since, and the list read again shows that.
export async function reviewFlag(
  id: number,
  reviewed: boolean,
  hits: number,
  b: HTMLButtonElement
): Promise<void> {
  b.disabled = true;
  try {
    await api(`/api/runs/${id}/review`, { Reviewed: reviewed, FlagHits: hits });
  } catch (e) {
    b.disabled = false;
    toast(errorMessage(e));
    void getPager($("#runrows"))?.refresh();
    return;
  }
  toast(reviewed ? `Marked turn ${id} reviewed` : `Turn ${id} is unreviewed again`);
  void getPager($("#runrows"))?.refresh();
}

// flagWords says what a flag's labels (runs.flagged: the leak scan's names for what it found)
// are, in words: "AKIA…,GITHUB_TOKEN" is "an AWS access key and the secret GITHUB_TOKEN". A
// token's label is the start of its shape; a secret's, the name it is set under.
export function flagWords(flagged?: string): string {
  const shapes: Record<string, string> = {
    AKIA: "an AWS access key",
    ASIA: "a temporary AWS access key",
    IQoJb3JpZ2luX2Vj: "an AWS session token",
    FwoGZXIvYXdz: "an AWS session token",
    FQoGZXIvYXdz: "an AWS session token",
    ghp_: "a GitHub token",
    gho_: "a GitHub token",
    ghs_: "a GitHub token",
    github_pat_: "a GitHub token",
    "glpat-": "a GitLab token",
    "sk-ant-": "an Anthropic API key",
    "tskey-": "a Tailscale key",
    "ya29.": "a Google access token",
    "xoxb-": "a Slack bot token",
    "xoxp-": "a Slack user token",
    "xoxa-": "a Slack token",
    "xoxr-": "a Slack token",
    "xoxe-": "a Slack token",
    oxt_: "a SageOx token",
    oxp_: "a SageOx token",
  };
  const words = [
    ...new Set(
      String(flagged || "")
        .split(",")
        .filter(Boolean)
        .map((l) => {
          if (l.endsWith("…")) return shapes[l.slice(0, -1)] || `a token starting ${l}`;
          if (l === "token") return "a token";
          if (l === "tailscale key") return "a Tailscale key";
          return /^[A-Z][A-Z0-9_]*$/.test(l) ? `the secret ${l}` : l;
        })
    ),
  ];
  return words.length < 2
    ? words.join("")
    : words.slice(0, -1).join(", ") + " and " + words[words.length - 1];
}
