import { useEffect, useRef, useState } from "react";
import { NewCoworker } from "./new-coworker";
import { ago, api, clock, errorMessage, lightOf, lights, money, stepOf, toast, waitFor } from "./lib";
import { setGoalsWaiting } from "./nav";
import { Pager, usePagination } from "./records";
import { coworkerById, state } from "./state";
import type { BoardRow, CoworkerSummary, OverviewResponse, OverviewTotals, Problem, StatusStop } from "./types";
import { Picture, StatusLight } from "./ui";
import { plainTitle } from "./words";

const cwStates: Record<string, (c: CoworkerSummary) => boolean> = {
  running: (c) => c.State === "running",
  queued: (c) => c.State === "queued",
  idle: (c) => c.State === "idle",
  paused: (c) => c.State === "paused",
  failed: (c) => c.Failed24h > 0,
  flagged: (c) => c.Flagged > 0,
};

// operatorItems is what someone who runs Tahoma must look at: the open problems Tahoma
// found in failed turns, turns flagged for a credential, coworkers whose Slack app is not
// working, and turns that failed in the last day, each linked to where it is dealt with.
function operatorItems(
  cws: CoworkerSummary[],
  t: OverviewTotals,
  problems?: Problem[]
): Array<[string, string]> {
  const items: Array<[string, string]> = [];
  const plural = (n: number, one: string, many: string) => `${n} ${n === 1 ? one : many}`;
  const times = (n: number) => (n === 1 ? "once" : n === 2 ? "twice" : n + " times");
  const detail = (p: Problem) =>
    p.Kind === "stalled"
      ? plural(p.Failures, "turn", "turns") + " waiting to start"
      : p.Kind === "disk_low"
        ? `${p.Failures}% used`
        : "Happened " + times(p.Failures) + " since " + clock(p.OpenedAt);
  for (const p of problems || [])
    items.push([p.Href, `${p.Words}. ${detail(p)}. Whose move: ${p.Whose}.`]);
  if (t.flagged)
    items.push(["/runs/flagged", plural(t.flagged, "turn was", "turns were") + " flagged for a credential"]);
  for (const c of cws)
    if (c.Slack === "needs_reinstall") items.push(["/c/" + c.ID, `${c.Name}'s Slack app needs reinstalling`]);
  if (t.failed24h)
    items.push(["/runs/failed", plural(t.failed24h, "turn", "turns") + " failed in the last 24 hours"]);
  return items;
}

const STATE_CARD_WORDS: Record<string, string> = {
  running: "At work",
  queued: "Starting",
  paused: "Paused",
};

function CoworkerCard({ c }: { c: CoworkerSummary }) {
  const what =
    c.State === "running"
      ? plainTitle(c.Doing) || "Working"
      : c.State === "queued"
        ? "About to start"
        : c.State === "paused"
          ? "Paused: it takes no turns until someone resumes it."
          : c.LastActive
            ? "Last worked " + ago(c.LastActive)
            : "It hasn't worked yet.";
  const tags: Array<[string, string]> = [];
  if (c.Failed24h)
    tags.push([
      `${c.Failed24h} failed in 24h`,
      `${c.Failed24h} turn${c.Failed24h === 1 ? "" : "s"} failed in the last 24 hours`,
    ]);
  if (c.Flagged)
    tags.push([
      `${c.Flagged} flagged`,
      `${c.Flagged} turn${c.Flagged === 1 ? " was" : "s were"} flagged for a credential and not yet reviewed`,
    ]);
  return (
    <a className={"cwc " + c.State} href={"/c/" + c.ID}>
      <div className="h">
        {c.Picture ? <Picture src={c.Picture} />
          : <span className="pic ini">{[...(c.Name || c.ID)][0]?.toUpperCase()}</span>}
        <span className="nm">{c.Name || c.ID}</span>
        <span className="st"><span className={"dot " + c.State} />{STATE_CARD_WORDS[c.State] || "Idle"}</span>
      </div>
      <div className="w" title={what}>{what}</div>
      {tags.length > 0 && (
        <div className="f">{tags.map(([t, long]) => <span key={t} className="tag bad" title={long}>{t}</span>)}</div>
      )}
    </a>
  );
}

function Directory({ coworkers, onNew }: { coworkers: CoworkerSummary[]; onNew: () => void }) {
  const [query, setQuery] = useState("");
  const [filter, setFilter] = useState("");
  const input = useRef<HTMLInputElement>(null);
  const q = query.trim().toLowerCase();
  const shown = coworkers.filter((c) =>
    (!filter || cwStates[filter](c)) &&
    [c.Name, c.Harness, c.Model, c.TurnModel, c.Sandbox, c.Doing].join(" ").toLowerCase().includes(q)
  );
  // 12 fills complete rows across every .cwgrid column count (1, 2, 3, or 4).
  const page = usePagination(shown, "Coworker", filter + ":" + query, 12);
  function clear() {
    setQuery("");
    setFilter("");
    input.current?.focus();
  }
  return (
    <section className="ovs">
      <div className="directory">
        <h2>Coworkers <span id="matches" role="status">
          {shown.length === coworkers.length ? coworkers.length : `${shown.length} of ${coworkers.length}`}
        </span></h2>
        <div className="filters">
          <input id="ovq" ref={input} type="search" placeholder="Filter coworkers…" aria-label="Filter coworkers"
            title="Search by name, harness, model, sandbox or current work" value={query} onChange={(e) => setQuery(e.target.value)} />
          <select id="ovst" aria-label="Coworkers in a state" value={filter} onChange={(e) => setFilter(e.target.value)}>
            <option value="">Any state</option><option value="running">Running</option><option value="queued">Queued</option>
            <option value="idle">Idle</option><option value="paused">Paused</option><option value="failed">Failed in 24h</option>
            <option value="flagged">Credential flagged</option>
          </select>
        </div>
        {page.controls}
      </div>
      <div id="cards">
        {shown.length ? (
          <div className="cwgrid">{page.rows.map((c) => <CoworkerCard key={c.ID} c={c} />)}</div>
        ) : (
          <div className="empty">{coworkers.length
            ? <>No matching coworkers. <button onClick={clear}>Clear filters</button></>
            : <>No coworkers yet. <button onClick={onNew}>New coworker</button></>}
          </div>
        )}
      </div>
    </section>
  );
}

function Steps({ stops }: { stops: StatusStop[] }) {
  const step = stepOf(stops);
  if (!step) return null;
  return (
    <>
      <span className="seg" aria-hidden="true">
        {stops.map((p, i) => <i key={i} className={p.state === "done" ? "d" : p.state === "now" ? "n" : ""} />)}
      </span>
      <span>{step.title} · {step.progress}</span>
    </>
  );
}

function WorkCard({ row, replying, onReply, onClose }: {
  row: BoardRow;
  replying: boolean;
  onReply: () => void;
  onClose: () => void;
}) {
  const input = useRef<HTMLTextAreaElement>(null);
  const [sending, setSending] = useState(false);
  const st = row.Status;
  const light = lightOf(st);
  const dot = <StatusLight light={light} />;
  const src = coworkerById(row.Coworker)?.Picture;
  const face = <span className="cw"><Picture src={src} /><span>{row.Name}</span></span>;
  const steps = st.stops?.length ? <Steps stops={st.stops} /> : null;
  const title = plainTitle(row.Title);
  const isGoal = !!row.GoalID;
  const href = isGoal ? "/goals/" + row.GoalID : "/conv/" + row.ID;
  if (light === "moving") {
    return (
      <a className="ka l-moving" href={href}>
        <div className="km">{dot}<span className="st">Moving</span><span>· updated {ago(row.StatusAt)}</span><span className="r">{face}</span></div>
        <div className="kl">{st.headline}</div>
        <div className="kt">{steps || <span>{title}</span>}</div>
        {st.next && <div className="kn one"><span className="slabel">Next</span><span>{st.next}</span>{st.who && <span className="swho">{st.who}</span>}</div>}
      </a>
    );
  }
  const who = row.Name || "the coworker";
  async function send() {
    const box = input.current;
    const text = box?.value.trim();
    if (!box || !text || sending || isGoal) return;
    setSending(true);
    try {
      const result = await api<{ posted?: boolean }>("/api/chat", {
        conversation: row.ID, text, slack: !!row.InSlack,
      });
      toast(result.posted ? `Sent to ${who}, and posted in the Slack thread.`
        : row.InSlack ? `Sent to ${who}. It couldn't be posted in Slack.` : `Sent to ${who}.`);
      // Leave edits made during the send, and any newly opened draft, alone.
      if (input.current === box && box.value.trim() === text) onClose();
    } catch (e) {
      toast("Not sent: " + errorMessage(e), 6000);
    } finally {
      setSending(false);
    }
  }
  return (
    <>
      <div className={"kr l-" + light} data-id={row.ID} data-goal-id={row.GoalID || undefined}>
        <span className="st">{dot}<span>{lights[light]} {waitFor(Date.now() / 1000 - (row.StatusSince || row.StatusAt))}</span></span>
        <a className="what" href={href}>
          <b>{st.needs || st.headline}</b><span className="t2">{st.needs ? st.headline : title}</span>
        </a>
        <span className="kt">{steps}</span>
        {face}
        <span className="go">
          {isGoal ? (
            <a className="slk" href={href}>Open goal ›</a>
          ) : (
            <>
              {st.needs && <button type="button" className="primary" onClick={() => replying ? input.current?.focus() : onReply()}>Reply</button>}
              {row.SlackLink && <a className="slk" href={row.SlackLink} target="_blank" rel="noopener noreferrer">{st.needs ? "or in Slack ›" : "Open in Slack ›"}</a>}
            </>
          )}
        </span>
      </div>
      {replying && !isGoal && (
        <div className="kreply">
          <div className="kh">
            <span>Reply to </span><b>{who}</b><span>{row.InSlack ? `· it goes in the Slack thread too, in ${row.SlackWhere || "Slack"}` : ""}</span>
            <button type="button" className="lnk" onClick={onClose}>Cancel</button>
          </div>
          <div className="kw">
            <textarea ref={input} autoFocus rows={2} placeholder="Your answer…" aria-label={"Reply to " + who}
              onKeyDown={(e) => {
                if (e.key === "Escape") onClose();
                if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) { e.preventDefault(); void send(); }
              }} />
            <button type="button" className="primary" disabled={sending} onClick={send}>Send</button>
          </div>
        </div>
      )}
    </>
  );
}

// The API pages each light separately. Needs a person displays stuck
// and waiting together, so either light can have another page.
function boardPages(overview: OverviewResponse) {
  const { stuck = 0, waiting = 0, moving = 0 } = overview.board_totals || {};
  const size = overview.board_page_size || 20;
  return { needs: Math.max(1, Math.ceil(Math.max(stuck, waiting) / size)), moving: Math.max(1, Math.ceil(moving / size)) };
}

const firstPages = { needs: 1, moving: 1 };

export default function Overview({ initial }: { initial?: OverviewResponse }) {
  const [pages, setPages] = useState(firstPages);
  const [loaded, setLoaded] = useState({ overview: initial, pages });
  const { overview } = loaded;
  const [error, setError] = useState("");
  // A draft keeps its original question and destination even if the next poll
  // moves the conversation to another section or drops it from the board.
  const [drafts, setDrafts] = useState<BoardRow[]>([]);

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    let busy = false;
    async function load() {
      if (busy || state.leaving) return;
      busy = true;
      try {
        const url = `/api/overview?needs_page=${pages.needs}&moving_page=${pages.moving}`;
        const ov = await api<OverviewResponse>(url, undefined, signal);
        if (signal.aborted) return;
        const last = boardPages(ov);
        if (pages.needs > last.needs || pages.moving > last.moving) {
          setPages({ needs: Math.min(pages.needs, last.needs), moving: Math.min(pages.moving, last.moving) });
          return;
        }
        setLoaded({ overview: ov, pages });
        setGoalsWaiting(ov.goals_waiting || 0);
        setError("");
      } catch (e) {
        if (!signal.aborted) setError(errorMessage(e));
      } finally {
        busy = false;
      }
    }
    if (!initial || pages !== firstPages) void load();
    const timer = setInterval(() => { if (!document.hidden) void load(); }, 3000);
    return () => {
      clearInterval(timer);
      controller.abort();
    };
  }, [initial, pages]);

  const [creating, setCreating] = useState(false);
  const onboarded = useRef(false);
  useEffect(() => {
    if (!overview || onboarded.current || state.leaving) return;
    onboarded.current = true;
    const cws = overview.coworkers || [];
    if (cws.length > 1 || cws.some((c) => c.ID !== "tahoma")) return;
    try {
      if (sessionStorage.getItem("tahoma_onboarded")) return;
      sessionStorage.setItem("tahoma_onboarded", "1");
    } catch {
      // Storage disabled.
    }
    if (!document.querySelector("dialog[open]")) setCreating(true);
  }, [overview]);

  const coworkers = overview?.coworkers || [];
  const totals = overview?.totals || {};
  const ops = usePagination(operatorItems(coworkers, totals, overview?.problems), "Operator issue");
  if (!overview) return error ? <div className="empty">{error}</div> : null;
  const board = overview.board || [];
  const counts = overview.board_totals || {};
  const last = boardPages(overview);
  const changing = loaded.pages !== pages;
  function pager(section: "needs" | "moving", label: string) {
    const index = loaded.pages[section];
    const total = last[section];
    const change = (n: number) => setPages({ ...loaded.pages, [section]: n });
    return <Pager label={label} index={index} total={total} busy={changing && !error}
      previous={() => change(index - 1)} next={index < total ? () => change(index + 1) : undefined} />;
  }
  const needs = board
    .filter((r) => lightOf(r.Status) !== "moving")
    .sort((a, b) => (a.StatusSince || a.StatusAt) - (b.StatusSince || b.StatusAt));
  const moving = board.filter((r) => lightOf(r.Status) === "moving");
  const held = drafts.filter((r) => !needs.some((item) => item.ID === r.ID));
  const asked = (counts.stuck || 0) + (counts.waiting || 0);
  const working = coworkers.filter((c) => c.State === "running").length;
  const card = (r: BoardRow) => {
    const draft = r.GoalID ? undefined : drafts.find((d) => d.ID === r.ID && lightOf(r.Status) !== "moving");
    return <WorkCard key={r.ID} row={draft || r} replying={!!draft}
      onReply={() => { if (!r.GoalID) setDrafts((prev) => [...prev, r]); }}
      onClose={() => setDrafts((prev) => prev.filter((d) => d.ID !== r.ID))} />;
  };
  return (
    <>
      <h1>Overview</h1>
      <dl className="facts" id="facts">
        <div><dt>Pending requests</dt><dd id="requests" className={asked ? "warn" : "ok"}>{asked}</dd></div>
        <div><dt>Working now</dt><dd id="working">{working} of {coworkers.length}</dd></div>
        <div><dt>Turns · 24h</dt><dd id="turns24">{(totals.runs24h || 0).toLocaleString()}</dd></div>
        <div><dt>Cost · 24h</dt><dd id="cost24">{money(totals.cost24h)}</dd></div>
      </dl>
      {changing && error && <div role="alert">{error}</div>}
      <div id="needs">
        {needs.length || held.length ? (
          <section className="ovs">
            <div className="row"><h2 className="grow">Needs a person</h2>{pager("needs", "Needs a person")}</div>
            <div className="krs">{[...held, ...needs].map(card)}</div>
          </section>
        ) : !ops.rows.length && <p className="quiet">No requests or issues need your attention.</p>}
      </div>
      <div id="ops">
        {ops.rows.length > 0 && (
          <section className="ops">
            <div className="row"><h2 className="grow">For operators</h2>{ops.controls}</div>
            <ul>{ops.rows.map(([href, text]) => <li key={href + text}><a href={href}>{text}</a></li>)}</ul>
          </section>
        )}
      </div>
      <div id="moving">
        {moving.length > 0 && (
          <section className="ovs">
            <div className="row"><h2 className="grow">Moving</h2>{pager("moving", "Moving")}</div>
            <div className="kgrid">{moving.map(card)}</div>
          </section>
        )}
      </div>
      <Directory coworkers={coworkers} onNew={() => setCreating(true)} />
      {creating && <NewCoworker close={() => setCreating(false)} />}
    </>
  );
}
