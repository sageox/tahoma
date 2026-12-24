import { useCallback, useEffect, useRef, useState } from "react";
import { ConversationBody } from "./conversation";
import { goalCheckBadgeClass, goalStateBadgeClass } from "./goals";
import { ago, api, errorMessage, span, toast, waitFor } from "./lib";
import { sidebar } from "./nav";
import { coworkerName, state } from "./state";
import type { GoalApproval, GoalDetail } from "./types";
import { Actor, Icon } from "./ui";
import { goalCheckWords, goalStateWords } from "./words";

function safeExternalUrl(raw?: string): string {
  if (!raw) return "";
  try {
    const u = new URL(raw);
    return u.protocol === "https:" || u.protocol === "http:" ? u.href : "";
  } catch {
    return "";
  }
}

function sourceLabel(source?: string): string {
  switch (source) {
    case "mcp":
      return "coding agent";
    case "dashboard":
      return "dashboard";
    case "slack":
      return "Slack";
    default:
      return source || "";
  }
}

function needsReasonLabel(reason?: string): string {
  switch (reason) {
    case "":
    case "question":
      return "";
    case "time_limit":
      return "Active time limit reached";
    case "max_attempts":
      return "Failed check attempt limit reached";
    case "checks_denied":
      return "Could not read CI checks";
    case "stalled":
      return "No pending work";
    default:
      return reason || "";
  }
}

function ApprovalBanner({
  approval,
  onResolved,
}: {
  approval: GoalApproval;
  onResolved: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [note, setNote] = useState("");
  const mounted = useRef(true);
  useEffect(() => () => { mounted.current = false; }, []);

  const isReview = approval.kind === "goal_review";
  const yesLabel = approval.yes || (isReview ? "Accept" : "Approve");
  const noLabel = approval.no || (isReview ? "Send back" : "Decline");
  const remaining = approval.expires_at ? approval.expires_at - Date.now() / 1000 : 0;
  const expired = approval.expires_at > 0 && remaining <= 0;

  async function decide(yes: boolean) {
    if (busy || expired) return;
    const n = state.navs;
    setBusy(true);
    try {
      const payload: { Yes: boolean; Value?: string } = { Yes: yes };
      if (!yes && note.trim()) payload.Value = note.trim();
      const res = await api<{ message?: string }>("/api/approvals/" + encodeURIComponent(approval.id), payload);
      if (!mounted.current || n !== state.navs || state.leaving) return;
      toast(res.message || (yes ? yesLabel : noLabel));
      setNote("");
      onResolved();
    } catch (e) {
      if (mounted.current) {
        setBusy(false);
        if (n === state.navs) toast(errorMessage(e), 6000);
      }
    }
  }

  return (
    <div className={"goal-approval approval" + (expired ? " done" : "")} data-approval-id={approval.id}>
      <div className="row goal-approval-head">
        <span className="badge warn">{isReview ? "Result ready for review" : "Question for owner"}</span>
        {approval.expires_at > 0 && (
          <span className="sub">
            {expired ? "Expired" : `Waiting · ${waitFor(remaining)} left`}
          </span>
        )}
      </div>
      <b>{approval.title}</b>
      {approval.text && <div className="q">{approval.text}</div>}
      {expired ? (
        <div className="sub">Expired: nothing was done.</div>
      ) : !approval.can_decide ? (
        <div className="sub">
          Waiting on <Actor actor={approval.asker} /> — only the goal's owner can answer.
        </div>
      ) : (
        <div className="goal-approval-actions">
          <div className="row">
            <button
              type="button"
              className={approval.style || "primary"}
              disabled={busy}
              onClick={() => void decide(true)}
            >
              {yesLabel}
            </button>
            <button
              type="button"
              disabled={busy}
              onClick={() => void decide(false)}
            >
              {noLabel}
            </button>
          </div>
          <input
            type="text"
            className="goal-approval-note"
            aria-label={isReview ? "Optional feedback when sending back" : "Optional note when declining"}
            placeholder={isReview ? "Optional feedback if sending back…" : "Optional note if declining…"}
            value={note}
            disabled={busy}
            onChange={(e) => setNote(e.target.value)}
          />
        </div>
      )}
    </div>
  );
}

export default function Goal({ id }: { id: number }) {
  const [detail, setDetail] = useState<GoalDetail>();
  const [error, setError] = useState("");
  const [stopping, setStopping] = useState(false);

  const inFlight = useRef(false);
  const queued = useRef(false);
  const controllerRef = useRef<AbortController | null>(null);

  const fetchGoal = useCallback(async (refreshSidebar = false) => {
    if (state.leaving) return;
    if (inFlight.current) {
      queued.current = true;
      return;
    }
    inFlight.current = true;
    const signal = controllerRef.current?.signal;
    try {
      const res = await api<GoalDetail>("/api/goals/" + id, undefined, signal);
      if (signal?.aborted || state.leaving) return;
      setDetail(res);
      setError("");
      if (refreshSidebar) void sidebar().catch(() => undefined);
    } catch (e) {
      if (!signal?.aborted) setError(errorMessage(e));
    } finally {
      inFlight.current = false;
      if (queued.current && !signal?.aborted && !state.leaving) {
        queued.current = false;
        void fetchGoal(false);
      }
    }
  }, [id]);

  useEffect(() => {
    setDetail(undefined);
    setError("");
    const controller = new AbortController();
    controllerRef.current = controller;
    void fetchGoal(false);
    return () => {
      controller.abort();
      controllerRef.current = null;
    };
  }, [id, fetchGoal]);

  const loaded = !!detail;
  const isTerminal = detail?.goal.state === "accepted" || detail?.goal.state === "stopped";
  const isCleaningUp = detail?.goal.cleanup_state === "pending";
  const waitingOnMe = !!detail?.open_approvals?.some((a) => a.can_decide);
  const prevWaitingOnMe = useRef<boolean | null>(null);

  useEffect(() => {
    if (!loaded) return;
    if (prevWaitingOnMe.current !== null && prevWaitingOnMe.current !== waitingOnMe) {
      void sidebar().catch(() => undefined);
    }
    prevWaitingOnMe.current = waitingOnMe;
  }, [loaded, waitingOnMe]);

  useEffect(() => {
    if (!loaded || (isTerminal && !isCleaningUp)) return;
    const timer = setInterval(() => {
      if (!document.hidden && !state.leaving) void fetchGoal(false);
    }, 5000);
    return () => clearInterval(timer);
  }, [loaded, isTerminal, isCleaningUp, fetchGoal]);

  const handleStreamUpdate = useCallback(() => {
    void fetchGoal(false);
  }, [fetchGoal]);

  async function sendMessage(text: string) {
    await api(`/api/goals/${id}/message`, { text });
    void fetchGoal(false);
  }

  async function stopGoal() {
    if (stopping || isTerminal) return;
    if (!confirm("Stop this goal? Every queued and running turn will be cancelled.")) return;
    const n = state.navs;
    setStopping(true);
    try {
      await api(`/api/goals/${id}/stop`, {});
      if (n !== state.navs || state.leaving) return;
      toast("Goal stopped");
      await fetchGoal(true);
    } catch (e) {
      if (n === state.navs) toast(errorMessage(e), 6000);
    } finally {
      setStopping(false);
    }
  }

  if (error && !detail) return <div className="empty" role="alert">{error}</div>;
  if (!detail) return null;

  const { goal, checks, open_approvals: approvals = [] } = detail;
  const prHref = safeExternalUrl(goal.submitted_pr);
  const checkHref = safeExternalUrl(checks?.url);
  const checkState = checks?.state || "";
  const origin = sourceLabel(goal.source);
  const requestLines = goal.request.trim().split(/\r?\n/);
  const heading = requestLines[0] || `Goal #${goal.id}`;
  const hasMoreRequest = requestLines.length > 1 || heading.length > 160;

  return (
    <div className="goal-page">
      <div className="row goal-crumb">
        <a href="/goals">← Goals</a>
        <span className="sub grow">Goal #{goal.id}</span>
        {!isTerminal && (
          <button
            type="button"
            id="goal-stop-btn"
            className="danger btn-sm"
            disabled={stopping}
            onClick={() => void stopGoal()}
          >
            <Icon name="square" />
            {stopping ? "Stopping…" : "Stop goal"}
          </button>
        )}
      </div>

      <section className="panel goal-head" aria-labelledby="goal-title">
        <div className="row goal-head-badges">
          <span className={"badge " + goalStateBadgeClass(goal.state)}>{goalStateWords(goal.state)}</span>
          {origin && <span className="badge">via {origin}</span>}
          {goal.ad_hoc ? (
            <span className="badge">Ad hoc</span>
          ) : (
            <a className="badge" href={"/c/" + encodeURIComponent(goal.coworker)}>
              {goal.coworker_name || coworkerName(goal.coworker)}
            </a>
          )}
          <span className="sub">Owner: <Actor actor={goal.owner} /></span>
          <span className="sub">Started {ago(goal.created_at)}</span>
        </div>

        <h1 id="goal-title">{hasMoreRequest ? heading.slice(0, 158) + (heading.length > 158 ? "…" : "") : heading}</h1>
        {hasMoreRequest && <div className="goal-request-full">{goal.request}</div>}

        {goal.context && (
          <details className="goal-context">
            <summary>Context from coding agent</summary>
            <pre>{goal.context}</pre>
          </details>
        )}

        <dl className="goal-facts">
          <div>
            <dt>Repository</dt>
            <dd>
              {goal.repo ? <code>{goal.repo}</code> : <span className="sub">None</span>}
              {goal.base_ref && <span className="sub"> · {goal.base_ref}</span>}
              {goal.base_sha && <> · <code title={goal.base_sha}>{goal.base_sha.slice(0, 12)}</code></>}
            </dd>
          </div>
          <div>
            <dt>Checks</dt>
            <dd>
              <span className={"badge " + goalCheckBadgeClass(checkState)}>{goalCheckWords(checkState)}</span>
              {checks?.commit_sha && <> <code title={checks.commit_sha}>{checks.commit_sha.slice(0, 7)}</code></>}
              {checks?.summary && <span className="sub"> · {checks.summary}</span>}
              {checkHref && (
                <> · <a href={checkHref} target="_blank" rel="noopener noreferrer">View run ↗</a></>
              )}
              {checks?.checked_at > 0 && <span className="sub"> · {ago(checks.checked_at)}</span>}
            </dd>
          </div>
          <div>
            <dt>Budget</dt>
            <dd>
              <span>{span(goal.active_seconds)}{goal.time_limit_secs > 0 ? ` / ${span(goal.time_limit_secs)}` : ""} active</span>
              <span className="sub"> · {goal.failed_attempts}{goal.max_attempts > 0 ? ` / ${goal.max_attempts}` : ""} failed attempts</span>
            </dd>
          </div>
          {(goal.submitted_sha || goal.submitted_branch || goal.submitted_pr) && (
            <div>
              <dt>Submission</dt>
              <dd>
                {goal.submitted_branch && <code>{goal.submitted_branch}</code>}
                {goal.submitted_sha && <> <code title={goal.submitted_sha}>{goal.submitted_sha.slice(0, 12)}</code></>}
                {prHref ? (
                  <> · <a href={prHref} target="_blank" rel="noopener noreferrer">Pull request ↗</a></>
                ) : goal.submitted_pr ? (
                  <> · <code>{goal.submitted_pr}</code></>
                ) : null}
              </dd>
            </div>
          )}
        </dl>

        {goal.submitted_summary && (
          <div className="goal-summary">
            <span className="slabel">Result</span>
            <span>{goal.submitted_summary}</span>
          </div>
        )}

        {goal.state === "needs_person" && needsReasonLabel(goal.needs_reason) && (
          <div className="tile row notice">
            <div className="grow"><b>Needs attention:</b> {needsReasonLabel(goal.needs_reason)}</div>
          </div>
        )}
        {goal.state === "stopped" && goal.stop_reason && (
          <div className="tile row notice paused">
            <div className="grow"><b>Stopped:</b> {goal.stop_reason}</div>
          </div>
        )}
        {goal.cleanup_state === "pending" && (
          <div className="sub" style={{ marginTop: 8 }}>Saving unpushed work and removing ad-hoc sandbox…</div>
        )}
        {goal.cleanup_state === "done" && goal.cleanup_note && (
          <details className="goal-context" style={{ marginTop: 8 }}>
            <summary>Ad-hoc sandbox cleanup notes</summary>
            <pre>{goal.cleanup_note}</pre>
          </details>
        )}
      </section>

      {approvals.length > 0 && (
        <section className="goal-approvals" aria-label="Open decisions">
          {approvals.map((ap) => (
            <ApprovalBanner key={ap.id} approval={ap} onResolved={() => void fetchGoal(true)} />
          ))}
        </section>
      )}

      {goal.lead_conversation > 0 ? (
        <ConversationBody
          key={goal.lead_conversation}
          id={goal.lead_conversation}
          autoScroll={false}
          hideHeader
          hideStatusCard
          readOnly={isTerminal}
          onSend={sendMessage}
          composerPlaceholder="Message the lead to redirect work…"
          composerNote={
            approvals.length > 0
              ? "Messages redirect the lead; use the buttons above to approve, decline, accept, or send back."
              : undefined
          }
          onStreamUpdate={handleStreamUpdate}
        />
      ) : (
        <div className="empty">Lead conversation is starting…</div>
      )}
    </div>
  );
}
