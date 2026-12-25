import { useEffect, useState } from "react";
import { StartGoalDialog } from "./goal-start";
import { ago } from "./lib";
import { go } from "./nav";
import { Records, usePages } from "./records";
import { coworkerName, state } from "./state";
import type { GoalCheckState, GoalState, GoalSummary } from "./types";
import { Actor, CoworkerSelect, Icon } from "./ui";
import { goalCheckWords, goalStateWords } from "./words";

const STATE_TABS: Array<[string, string]> = [
  ["", "All"],
  ["planning", "Planning"],
  ["working", "Working"],
  ["checking", "Checking"],
  ["needs_person", "Needs person"],
  ["ready", "Ready"],
  ["accepted", "Accepted"],
  ["stopped", "Stopped"],
];

export function goalStateBadgeClass(s: GoalState | string): string {
  switch (s) {
    case "planning":
    case "working":
    case "checking":
      return "run";
    case "needs_person":
      return "warn";
    case "ready":
    case "accepted":
      return "ok";
    default:
      return "";
  }
}

export function goalCheckBadgeClass(s: GoalCheckState | string): string {
  switch (s) {
    case "passed":
      return "ok";
    case "failed":
      return "bad";
    case "pending":
      return "run";
    default:
      return "";
  }
}

function shortObjective(text: string): string {
  const first = text.trim().split(/\r?\n/, 1)[0] || "";
  return first.length > 140 ? first.slice(0, 138) + "…" : first;
}

export default function Goals() {
  const [starting, setStarting] = useState(false);
  const [filter, setFilter] = useState({
    state: "",
    coworker: "",
    mine: false,
    q: "",
    delay: 0,
  });

  const params = new URLSearchParams();
  if (filter.state) params.set("state", filter.state);
  if (filter.coworker) params.set("coworker", filter.coworker);
  if (filter.mine) params.set("mine", "1");
  if (filter.q.trim()) params.set("q", filter.q.trim());
  const qs = params.toString();
  const page = usePages<GoalSummary>("/api/goals" + (qs ? "?" + qs : ""), filter.delay);

  useEffect(() => {
    if (!page) return;
    const timer = setInterval(() => {
      if (!document.hidden && !state.leaving) void page.refresh();
    }, 5000);
    return () => clearInterval(timer);
  }, [page]);

  function update<K extends "state" | "coworker" | "mine" | "q">(key: K, value: (typeof filter)[K]) {
    setFilter((prev) => ({ ...prev, [key]: value, delay: key === "q" ? 250 : 0 }));
  }

  return (
    <>
      <div className="row">
        <h1 className="grow">Goals</h1>
        <button
          type="button"
          id="start-goal-btn"
          className="primary"
          disabled={!state.goalsCanStart}
          onClick={() => setStarting(true)}
        >
          <Icon name="plus" />Start a goal
        </button>
      </div>
      <div className="sub">
        Autonomous work run until checks pass and you accept the result.
      </div>

      {!state.goalsCanStart && (
        <div className="tile row notice paused" role="status">
          <div className="grow">
            <b>Goals are draining.</b> Starting new goals is paused; existing goals remain readable, approvable, and stoppable.
          </div>
        </div>
      )}

      <div className="tabs" role="tablist" aria-label="Filter goals by state">
        {STATE_TABS.map(([val, label]) => (
          <a
            key={val || "all"}
            href="#goals"
            role="tab"
            aria-selected={filter.state === val}
            className={filter.state === val ? "on" : ""}
            onClick={(e) => {
              e.preventDefault();
              update("state", val);
            }}
          >
            {label}
          </a>
        ))}
      </div>

      <div className="filters">
        <CoworkerSelect id="gcw" value={filter.coworker} onChange={(c) => update("coworker", c)} />
        <input
          id="gq"
          type="search"
          aria-label="Search goals"
          placeholder="Search objective or repo…"
          value={filter.q}
          onChange={(e) => update("q", e.target.value)}
        />
        <label className="row goal-mine-toggle">
          <input
            type="checkbox"
            checked={filter.mine}
            onChange={(e) => update("mine", e.target.checked)}
          />
          Mine only
        </label>
      </div>

      <Records
        id="goalrows"
        label="Goals"
        empty={
          filter.state || filter.coworker || filter.mine || filter.q.trim()
            ? "No goals match these filters."
            : "No goals yet."
        }
        page={page}
      >
        <tr>
          <th>Goal</th>
          <th>State</th>
          <th>Coworker</th>
          <th>Repository</th>
          <th>Checks</th>
          <th>Owner</th>
          <th>Updated</th>
        </tr>
        {page?.rows.map((g) => (
          <tr
            key={g.id}
            data-goal={g.id}
            className="click"
            onClick={() => go("/goals/" + g.id)}
          >
            <td className="full">
              <div className="goal-row-title">
                <b>#{g.id}</b> {shortObjective(g.request) || "(no objective)"}
              </div>
              <div className="goal-row-sub">
                {g.waiting_on_me && <span className="badge warn">waiting on you</span>}
                {g.parent_goal_id ? <span className="badge">sub-goal of #{g.parent_goal_id}</span> : null}
                {g.multi_sandbox && <span className="badge">multi-sandbox</span>}
                {g.source && <span className="sub">via {g.source === "subgoal" ? "sub-goal" : g.source}</span>}
                {g.attempts > 1 && <span className="sub">attempt {g.attempts}</span>}
              </div>
            </td>
            <td>
              <span className={"badge " + goalStateBadgeClass(g.state)}>{goalStateWords(g.state)}</span>
            </td>
            <td>
              {g.ad_hoc ? (
                <span className="badge">Ad hoc</span>
              ) : (
                <span>{g.coworker_name || coworkerName(g.coworker)}</span>
              )}
              {g.member_count > 1 && (
                <div className="sub">{g.member_count} agents</div>
              )}
            </td>
            <td>
              {g.repo ? (
                <>
                  <code>{g.repo}</code>
                  {(g.branch || g.commit_sha) && (
                    <div className="sub">
                      {g.branch}
                      {g.branch && g.commit_sha ? " · " : ""}
                      {g.commit_sha && <code>{g.commit_sha.slice(0, 7)}</code>}
                    </div>
                  )}
                </>
              ) : (
                <span className="sub">–</span>
              )}
            </td>
            <td>
              <span className={"badge " + goalCheckBadgeClass(g.check_state)}>
                {goalCheckWords(g.check_state)}
              </span>
            </td>
            <td><Actor actor={g.owner} /></td>
            <td className="sub">{ago(g.updated_at)}</td>
          </tr>
        ))}
      </Records>

      {starting && <StartGoalDialog close={() => setStarting(false)} />}
    </>
  );
}
