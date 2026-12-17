import { useEffect, useState } from "react";
import { ago, api, BADGE_CLASSES, dur, errorMessage, money, toast } from "./lib";
import { go } from "./nav";
import { Actor, Records, usePages } from "./records";
import { state } from "./state";
import type { Run } from "./types";

export default function Turns({ base, runState, coworker }: {
  base: string;
  runState: string;
  coworker: string;
}) {
  const href = (s: string, c: string) =>
    base + (s ? "/" + s : "") + (c ? "?coworker=" + encodeURIComponent(c) : "");
  const flagged = runState === "flagged";
  const page = usePages<Run>("/api/runs?" + new URLSearchParams({ state: runState, coworker }));
  useEffect(() => {
    if (!page) return;
    const timer = setInterval(() => {
      if (!document.hidden && !state.leaving) void page.refresh();
    }, 3000);
    return () => clearInterval(timer);
  }, [page]);

  return (
    <>
      <h1>Turns</h1>
      <div className="sub">
        {flagged
          ? "Turns whose output held a credential, which Tahoma redacted. Decide whether to revoke it, then mark the turn reviewed."
          : "Every turn across all coworkers, newest first."}
      </div>
      <div className="tabs">
        {["", "running", "queued", "failed", "succeeded", "cancelled", "flagged"].map((s) => (
          <a key={s} href={href(s, coworker)} className={runState === s ? "on" : ""}>{s || "all"}</a>
        ))}
      </div>
      <div className="filters">
        <select id="rcw" aria-label="Coworker" value={coworker} onChange={(e) => go(href(runState, e.target.value))}>
          <option value="">All coworkers</option>
          {state.coworkers.map((c) => <option key={c.ID} value={c.ID}>{c.Name}</option>)}
        </select>
      </div>
      <Records id="runrows" label={flagged ? "Flagged turns" : "Turns"}
        empty={flagged ? "No flagged turns." : "No turns."} page={page}>
        <tr>
          <th>Turn</th><th>Coworker</th><th>{flagged ? "What it held" : "Trigger"}</th><th>Prompt</th>
          {!flagged && <><th>State</th><th className="num">Attempts</th><th className="num">Time</th><th className="num">Cost</th></>}
          <th>When</th>{flagged && <th>Review</th>}
        </tr>
        {page?.rows.map((r) => (
          <tr key={r.ID} data-run={r.ID} className={flagged && r.FlagReviewedAt ? "click reviewed" : "click"}
            onClick={() => go("/conv/" + r.Conversation)}>
            <td>{r.ID}</td>
            <td>{r.Coworker}</td>
            <td>{flagged ? flagWords(r.Flagged) : r.TriggerKind}</td>
            <td className="full">{r.Prompt}</td>
            {!flagged && (
              <>
                <td>
                  <span className={"badge " + (BADGE_CLASSES[r.State] || "")}>{r.State}</span>
                  {r.Flagged && <> <span className={r.FlagReviewedAt ? "badge" : "badge bad"}>flagged</span></>}
                </td>
                <td className="num">{r.Attempts}</td>
                <td className="num">{dur(r.StartedAt, r.EndedAt || null)}</td>
                <td className="num">{money(r.CostUSD)}</td>
              </>
            )}
            <td className="sub">{ago(r.CreatedAt)}</td>
            {flagged && <Review run={r} refresh={page.refresh} />}
          </tr>
        ))}
      </Records>
    </>
  );
}

function Review({ run, refresh }: { run: Run; refresh: () => Promise<void> }) {
  const [saving, setSaving] = useState(false);
  const reviewed = !!run.FlagReviewedAt;
  async function toggle() {
    const n = state.navs;
    setSaving(true);
    try {
      // Send the count the reviewer saw. A newer scan can make this review stale.
      await api(`/api/runs/${run.ID}/review`, { Reviewed: !reviewed, FlagHits: reviewed ? 0 : run.FlagHits ?? 0 });
      if (n === state.navs) toast(reviewed ? `Turn ${run.ID} is unreviewed again` : `Marked turn ${run.ID} reviewed`);
    } catch (e) {
      if (n === state.navs) toast(errorMessage(e));
    } finally {
      await refresh();
      setSaving(false);
    }
  }
  return (
    <td className="review">
      {reviewed && <><span className="sub">Reviewed by <Actor actor={run.FlagReviewedBy} /> {ago(run.FlagReviewedAt)}</span>{" "}</>}
      <button data-review={!reviewed} className={reviewed ? undefined : "primary"} disabled={saving}
        onClick={(e) => { e.stopPropagation(); void toggle(); }}>
        {reviewed ? "Undo" : (
          <><svg className="icon" aria-hidden="true" focusable="false"><use href="/icons.svg#circle-check" /></svg>Mark reviewed</>
        )}
      </button>
    </td>
  );
}

// flagWords says what a flag's labels (runs.flagged: the leak scan's names for what it found)
// are, in words: "AKIA…,GITHUB_TOKEN" is "an AWS access key and the secret GITHUB_TOKEN". A
// token's label is the start of its shape; a secret's, the name it is set under.
function flagWords(flagged?: string): string {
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
