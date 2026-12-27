import { useCallback, useEffect, useRef, useState } from "react";
import { ConversationBody } from "./conversation";
import { goalCheckBadgeClass, goalStateBadgeClass } from "./goals";
import { ago, api, errorMessage, span, toast, waitFor } from "./lib";
import { md, mdPage } from "./markdown";
import { sidebar } from "./nav";
import { coworkerName, state } from "./state";
import type {
  GoalApproval,
  GoalBoardPost,
  GoalBoardResponse,
  GoalDetail,
  GoalMemberItem,
  GoalPlacementItem,
  GoalPlanDecision,
  GoalTaskEdit,
  GoalTaskItem,
} from "./types";
import { Actor, Icon, Logo } from "./ui";
import { goalCheckWords, goalStateWords } from "./words";

type GoalTab = "lead" | "swarm" | "board";

const BOARD_PAGE_LIMIT = 50;
const BOARD_AUTO_DRAIN_MAX_PAGES = 20;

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
    case "subgoal":
      return "sub-goal";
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

function taskStateBadgeClass(s: GoalTaskItem["state"]): string {
  switch (s) {
    case "done":
      return "ok";
    case "claimed":
      return "run";
    case "proposed":
      return "warn";
    default:
      return "";
  }
}

function diffChecks(current: string[] = [], effective: string[] = []): { added: string[]; removed: string[] } {
  if (current.length === 0 && effective.length === 0) return { added: [], removed: [] };
  if (current.length === 0 && effective.length > 0) return { added: [], removed: ["all other repository workflows"] };
  if (current.length > 0 && effective.length === 0) return { added: ["all repository workflows"], removed: [] };
  const cur = new Set(current);
  const eff = new Set(effective);
  return {
    added: Array.from(eff).filter((c) => !cur.has(c)),
    removed: Array.from(cur).filter((c) => !eff.has(c)),
  };
}

function PlanApprovalPanel({
  approval,
  tasks,
  onResolved,
}: {
  approval: GoalApproval;
  tasks: GoalTaskItem[];
  onResolved: () => void;
}) {
  const plan = approval.plan!;
  const taskById = new Map(tasks.map((t) => [t.id, t]));
  const proposedTasks = plan.task_ids
    .map((tid) => taskById.get(tid))
    .filter((t): t is GoalTaskItem => !!t);

  const [selected, setSelected] = useState<Record<number, boolean>>(() => {
    const init: Record<number, boolean> = {};
    for (const tid of plan.task_ids) init[tid] = true;
    return init;
  });
  const [edits, setEdits] = useState<Record<number, { title: string; brief: string; check_cmd: string }>>({});
  const [editingId, setEditingId] = useState<number | null>(null);
  const initialChecks = (plan.proposed_checks?.length ? plan.proposed_checks : plan.current_checks) || [];
  const [checksText, setChecksText] = useState(() => initialChecks.join("\n"));
  const [checksTouched, setChecksTouched] = useState(false);
  const [answers, setAnswers] = useState("");
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const mounted = useRef(true);
  useEffect(() => () => { mounted.current = false; }, []);

  const remaining = approval.expires_at ? approval.expires_at - Date.now() / 1000 : 0;
  const expired = approval.expires_at > 0 && remaining <= 0;
  const keepIds = plan.task_ids.filter((tid) => selected[tid] !== false);
  const dropIds = plan.task_ids.filter((tid) => selected[tid] === false);
  const effectiveChecks = checksTouched
    ? checksText.split("\n").map((line) => line.trim()).filter(Boolean)
    : initialChecks;
  const { added: checksAdded, removed: checksRemoved } = diffChecks(plan.current_checks, effectiveChecks);

  function startEdit(t: GoalTaskItem) {
    if (editingId === t.id) {
      setEditingId(null);
      return;
    }
    setEdits((prev) =>
      prev[t.id]
        ? prev
        : {
            ...prev,
            [t.id]: {
              title: t.title,
              brief: t.brief,
              check_cmd: t.check_cmd || "",
            },
          }
    );
    setEditingId(t.id);
  }

  function updateEdit(id: number, field: "title" | "brief" | "check_cmd", value: string) {
    setEdits((prev) => ({
      ...prev,
      [id]: { ...(prev[id] || { title: "", brief: "", check_cmd: "" }), [field]: value },
    }));
  }

  async function decide(yes: boolean) {
    if (busy || expired) return;
    if (yes && keepIds.length === 0) return;
    const n = state.navs;
    setBusy(true);
    try {
      let payload: { Yes: boolean; Value?: string; Plan?: GoalPlanDecision };
      if (yes) {
        const taskEdits: GoalTaskEdit[] = [];
        for (const tid of keepIds) {
          const ed = edits[tid];
          const orig = taskById.get(tid);
          if (!ed || !orig) continue;
          const item: GoalTaskEdit = { task_id: tid };
          let changed = false;
          if (ed.title.trim() !== orig.title.trim()) {
            item.title = ed.title.trim();
            changed = true;
          }
          if (ed.brief.trim() !== orig.brief.trim()) {
            item.brief = ed.brief.trim();
            changed = true;
          }
          if (ed.check_cmd.trim() !== (orig.check_cmd || "").trim()) {
            item.check_cmd = ed.check_cmd.trim();
            changed = true;
          }
          if (changed) taskEdits.push(item);
        }
        const decision: GoalPlanDecision = {
          keep_task_ids: keepIds,
        };
        if (dropIds.length > 0) decision.drop_task_ids = dropIds;
        if (taskEdits.length > 0) decision.task_edits = taskEdits;
        if (checksTouched) {
          decision.checks = checksText
            .split("\n")
            .map((line) => line.trim())
            .filter(Boolean);
        }
        if (answers.trim()) decision.answers = answers.trim();
        if (note.trim()) decision.note = note.trim();
        payload = { Yes: true, Plan: decision };
      } else {
        const reviseDecision: GoalPlanDecision = {};
        if (answers.trim()) reviseDecision.answers = answers.trim();
        if (note.trim()) reviseDecision.note = note.trim();
        payload = {
          Yes: false,
          ...(reviseDecision.answers || reviseDecision.note ? { Plan: reviseDecision } : {}),
        };
      }
      const res = await api<{ message?: string }>("/api/approvals/" + encodeURIComponent(approval.id), payload);
      if (!mounted.current || n !== state.navs || state.leaving) return;
      toast(res.message || (yes ? "Plan approved" : "Sent back for revision"));
      onResolved();
    } catch (e) {
      if (mounted.current) {
        setBusy(false);
        if (n === state.navs) toast(errorMessage(e), 6000);
      }
    }
  }

  mdPage();
  const approachHtml = md(plan.approach || "");
  mdPage(Infinity);

  return (
    <div className={"goal-approval goal-plan-panel approval" + (expired ? " done" : "")} data-approval-id={approval.id}>
      <div className="row goal-approval-head">
        <span className="badge warn">Plan #{plan.plan_seq} ready for approval</span>
        {approval.expires_at > 0 && (
          <span className="sub">
            {expired ? "Expired" : `Waiting · ${waitFor(remaining)} left`}
          </span>
        )}
      </div>

      {approachHtml && (
        <div className="goal-plan-section">
          <div className="slabel">Approach</div>
          <div className="goal-plan-approach" dangerouslySetInnerHTML={{ __html: approachHtml }} />
        </div>
      )}

      <div className="goal-plan-section">
        <div className="row goal-plan-subhead">
          <span className="slabel">Proposed tasks</span>
          <span className="sub">
            {keepIds.length} of {plan.task_ids.length} selected
          </span>
        </div>
        <div className="goal-plan-tasks">
          {proposedTasks.map((t) => {
            const checked = selected[t.id] !== false;
            const ed = edits[t.id];
            const displayTitle = ed ? ed.title : t.title;
            const displayBrief = ed ? ed.brief : t.brief;
            const displayCheck = ed ? ed.check_cmd : (t.check_cmd || "");
            const isEditing = editingId === t.id;
            return (
              <div key={t.id} className={"goal-plan-task" + (checked ? "" : " dropped")}>
                <div className="row goal-plan-task-row">
                  <label className="row goal-plan-task-label grow">
                    <input
                      type="checkbox"
                      checked={checked}
                      disabled={busy || expired || !approval.can_decide}
                      onChange={(e) => setSelected((prev) => ({ ...prev, [t.id]: e.target.checked }))}
                    />
                    <span className="goal-plan-task-title">
                      <b>#{t.id}</b> {displayTitle}
                    </span>
                  </label>
                  {approval.can_decide && !expired && checked && (
                    <button
                      type="button"
                      className="btn-xs"
                      disabled={busy}
                      onClick={() => startEdit(t)}
                    >
                      {isEditing ? "Done" : "Edit"}
                    </button>
                  )}
                </div>
                {!isEditing && (
                  <div className="goal-plan-task-body">
                    {displayBrief && <div className="goal-task-brief">{displayBrief}</div>}
                    {displayCheck && <div className="sub">Check: <code>{displayCheck}</code></div>}
                  </div>
                )}
                {isEditing && ed && (
                  <div className="goal-plan-task-edit">
                    <label>
                      <span className="sub">Title</span>
                      <input
                        type="text"
                        value={ed.title}
                        disabled={busy}
                        onChange={(e) => updateEdit(t.id, "title", e.target.value)}
                      />
                    </label>
                    <label>
                      <span className="sub">Brief</span>
                      <textarea
                        rows={3}
                        value={ed.brief}
                        disabled={busy}
                        onChange={(e) => updateEdit(t.id, "brief", e.target.value)}
                      />
                    </label>
                    <label>
                      <span className="sub">Check command (optional)</span>
                      <input
                        type="text"
                        value={ed.check_cmd}
                        disabled={busy}
                        onChange={(e) => updateEdit(t.id, "check_cmd", e.target.value)}
                      />
                    </label>
                  </div>
                )}
              </div>
            );
          })}
        </div>
      </div>

      {(plan.proposed_checks?.length || plan.current_checks?.length || approval.can_decide) && (
        <div className="goal-plan-section">
          <div className="slabel">CI workflows</div>
          {(checksAdded.length > 0 || checksRemoved.length > 0) && (
            <div className="row goal-plan-checks-diff">
              {checksAdded.map((c) => (
                <span key={"add-" + c} className="badge ok">+ {c}</span>
              ))}
              {checksRemoved.map((c) => (
                <span key={"rm-" + c} className="badge bad">- {c}</span>
              ))}
            </div>
          )}
          {approval.can_decide && !expired ? (
            <>
              <textarea
                rows={2}
                aria-label="CI workflows (one per line)"
                placeholder="Optional GitHub Actions workflow names (e.g. CI), one per line"
                value={checksText}
                disabled={busy}
                onChange={(e) => {
                  setChecksText(e.target.value);
                  setChecksTouched(true);
                }}
              />
              <div className="sub cfg-hint">
                Exact <code>name:</code> values from <code>.github/workflows/*.yml</code>, not shell commands. Leave
                blank to check all GitHub Actions workflows triggered on the commit.
              </div>
            </>
          ) : (
            <div className="sub">
              {initialChecks.length > 0 ? initialChecks.join(", ") : "All repository GitHub Actions workflows"}
            </div>
          )}
        </div>
      )}

      {plan.open_questions && plan.open_questions.length > 0 && (
        <div className="goal-plan-section">
          <div className="slabel">Open questions</div>
          <ol className="goal-plan-questions">
            {plan.open_questions.map((q, idx) => (
              <li key={idx}>{q}</li>
            ))}
          </ol>
          {approval.can_decide && !expired && (
            <textarea
              rows={3}
              aria-label="Answers to open questions"
              placeholder="Answer the open questions above before approving…"
              value={answers}
              disabled={busy}
              onChange={(e) => setAnswers(e.target.value)}
            />
          )}
        </div>
      )}

      {expired ? (
        <div className="sub">Expired: nothing was done.</div>
      ) : !approval.can_decide ? (
        <div className="sub">
          Waiting on <Actor actor={approval.asker} /> — only the goal's owner can approve or revise this plan.
        </div>
      ) : (
        <div className="goal-approval-actions">
          <textarea
            rows={2}
            className="goal-plan-note"
            aria-label="Optional note or revision feedback"
            placeholder="Optional note when approving, or feedback if asking the lead to revise…"
            value={note}
            disabled={busy}
            onChange={(e) => setNote(e.target.value)}
          />
          {keepIds.length === 0 && (
            <div className="sub">Select at least one task to approve, or click Revise or Stop.</div>
          )}
          <div className="row">
            <button
              type="button"
              className={approval.style || "primary"}
              disabled={busy || keepIds.length === 0}
              onClick={() => void decide(true)}
            >
              {approval.yes || "Approve plan"}
            </button>
            <button
              type="button"
              disabled={busy}
              onClick={() => void decide(false)}
            >
              {approval.no || "Revise"}
            </button>
          </div>
        </div>
      )}
    </div>
  );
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

function GoalBoard({ goalId, terminal }: { goalId: number; terminal: boolean }) {
  const [posts, setPosts] = useState<GoalBoardPost[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [hasMore, setHasMore] = useState(false);
  const [error, setError] = useState("");
  const afterRef = useRef(0);
  const controllerRef = useRef<AbortController | null>(null);
  const busyRef = useRef(false);

  const fetchPages = useCallback(async (maxPages: number) => {
    const signal = controllerRef.current?.signal;
    if (!signal || busyRef.current || signal.aborted || state.leaving) return;
    busyRef.current = true;
    try {
      let pages = 0;
      let more = false;
      while (pages < maxPages && !signal.aborted && !state.leaving) {
        const res = await api<GoalBoardResponse>(
          `/api/goals/${goalId}/board?after=${afterRef.current}&limit=${BOARD_PAGE_LIMIT}`,
          undefined,
          signal
        );
        if (signal.aborted) return;
        const incoming = res.posts || [];
        if (incoming.length > 0) {
          setPosts((prev) => {
            const seen = new Set(prev.map((p) => p.id));
            const next = [...prev];
            for (const p of incoming) {
              if (!seen.has(p.id)) {
                seen.add(p.id);
                next.push(p);
              }
            }
            return next;
          });
        }
        const advanced = res.next_after > afterRef.current;
        if (advanced) afterRef.current = res.next_after;
        setLoaded(true);
        setError("");
        pages++;
        if (incoming.length < BOARD_PAGE_LIMIT || !advanced) {
          more = false;
          break;
        }
        more = true;
      }
      if (!signal.aborted) setHasMore(more);
    } catch (e) {
      if (!signal.aborted) setError(errorMessage(e));
    } finally {
      busyRef.current = false;
    }
  }, [goalId]);

  useEffect(() => {
    setPosts([]);
    setLoaded(false);
    setLoadingMore(false);
    setHasMore(false);
    setError("");
    afterRef.current = 0;
    busyRef.current = false;

    const controller = new AbortController();
    controllerRef.current = controller;

    // Drain saved pages even for terminal goals where live polling is off so full board
    // history beyond 50 posts is always reachable.
    void fetchPages(BOARD_AUTO_DRAIN_MAX_PAGES);
    const timer = terminal
      ? undefined
      : setInterval(() => {
          if (!document.hidden) void fetchPages(BOARD_AUTO_DRAIN_MAX_PAGES);
        }, 3000);
    return () => {
      if (timer) clearInterval(timer);
      controller.abort();
      controllerRef.current = null;
    };
  }, [goalId, terminal, fetchPages]);

  async function loadMore() {
    if (loadingMore) return;
    setLoadingMore(true);
    try {
      await fetchPages(BOARD_AUTO_DRAIN_MAX_PAGES);
    } finally {
      setLoadingMore(false);
    }
  }

  if (error && !loaded) return <div className="empty" role="alert">{error}</div>;
  if (!loaded) return null;
  if (posts.length === 0) return <div className="empty">No board posts yet.</div>;

  mdPage();
  const rendered = posts.map((p) => ({ post: p, html: md(p.text) }));
  mdPage(Infinity);

  return (
    <div className="goal-board" id="goal-board">
      {error && <div className="sub" role="alert">Board refresh error: {error}</div>}
      {rendered.map(({ post, html }) => (
        <article key={post.id} className="panel goal-post">
          <div className="row goal-post-head">
            <b>{post.author}</b>
            <span className="sub">#{post.id}</span>
            {post.mentions?.length > 0 && (
              <span className="goal-mentions">
                {post.mentions.map((m) => (
                  <span key={m} className="badge">@{m}</span>
                ))}
              </span>
            )}
            <span className="sub goal-post-time">{ago(post.created_at)}</span>
          </div>
          <div dangerouslySetInnerHTML={{ __html: html }} />
        </article>
      ))}
      {hasMore && (
        <div className="row">
          <button
            type="button"
            className="btn-sm"
            disabled={loadingMore}
            onClick={() => void loadMore()}
          >
            {loadingMore ? "Loading more posts…" : "Load more posts"}
          </button>
        </div>
      )}
    </div>
  );
}

function SwarmAndTasks({
  members,
  tasks,
  placements,
}: {
  members: GoalMemberItem[];
  tasks: GoalTaskItem[];
  placements: GoalPlacementItem[];
}) {
  const [inspectingId, setInspectingId] = useState<number | null>(null);
  const inspected = members.find((m) => m.id === inspectingId) || null;
  const showSlots = placements.length > 1 || members.some((m) => (m.placement_index ?? 0) > 0);

  return (
    <div className="goal-swarm">
      <section className="panel cfg-card" aria-labelledby="goal-members-title">
        <div className="cfg-card-head">
          <h2 id="goal-members-title">Swarm members</h2>
          <span className="badge">{members.length}</span>
        </div>
        {members.length === 0 ? (
          <div className="cfg-empty">Only the lead agent is working on this goal.</div>
        ) : (
          <div className="goal-member-list">
            {members.map((m) => {
              const active = inspected?.id === m.id;
              const slot = m.placement_index ?? 0;
              return (
                <div key={m.id} className={"goal-member" + (active ? " on" : "")}>
                  <div className="row">
                    <b>{m.name}</b>
                    {m.is_lead && <span className="badge ok">lead</span>}
                    {m.role && !m.is_lead && <span className="badge">{m.role}</span>}
                    <span className={"badge " + (m.state === "working" ? "run" : "")}>{m.state}</span>
                    {(showSlots || placements.length > 0) && (
                      <span className="badge goal-slot-badge" title={`Sandbox placement slot p${slot}`}>p{slot}</span>
                    )}
                    {m.conversation > 0 && (
                      <button
                        type="button"
                        className="btn-sm goal-member-inspect"
                        onClick={() => setInspectingId(active ? null : m.id)}
                      >
                        {active ? "Hide conversation" : "Inspect"}
                      </button>
                    )}
                  </div>
                  <div className="sub goal-member-meta">
                    {m.harness && <Logo name={m.harness} detail={m.model} />}
                    {m.coworker && <span>· {coworkerName(m.coworker)}</span>}
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </section>

      {placements.length > 0 && (
        <section className="panel cfg-card" id="goal-placements" aria-labelledby="goal-placements-title">
          <div className="cfg-card-head">
            <h2 id="goal-placements-title">Sandbox placements</h2>
            <span className="badge">{placements.length}</span>
          </div>
          <div className="goal-placement-list">
            {placements.map((p) => {
              const slot = p.placement_index ?? 0;
              const memPct = typeof p.mem_pct === "number" && p.mem_pct > 0 ? p.mem_pct : 0;
              const oomKills = p.oom_kills ?? 0;
              return (
                <div key={`${p.coworker}-${slot}`} className="goal-placement">
                  <div className="row">
                    <b>{coworkerName(p.coworker)}</b>
                    <span className="badge goal-slot-badge">p{slot}</span>
                    <span className="badge">{p.provider}{p.image ? ` · ${p.image}` : ""}</span>
                    <span className="sub">concurrency {p.sandbox_concurrency}</span>
                    {memPct > 0 && (
                      <span className={"badge " + (memPct >= 85 ? "warn" : "")}>
                        mem {memPct.toFixed(0)}%
                      </span>
                    )}
                    {oomKills > 0 && (
                      <span className="badge bad">OOM ×{oomKills}</span>
                    )}
                    {p.removed_at ? (
                      <span className="badge">removed</span>
                    ) : p.cleanup_state === "pending" ? (
                      <span className="badge warn">cleaning up</span>
                    ) : null}
                  </div>
                  {(p.external_name || p.sandbox_id) && (
                    <div className="sub goal-member-meta">
                      {p.external_name && <code>{p.external_name}</code>}
                      {p.sandbox_id && <span>· {p.sandbox_id}</span>}
                    </div>
                  )}
                </div>
              );
            })}
          </div>
        </section>
      )}

      {inspected && inspected.conversation > 0 && (
        <section className="panel cfg-card" aria-labelledby="member-conv-title">
          <div className="cfg-card-head">
            <h2 id="member-conv-title">{inspected.name} — conversation (read-only)</h2>
            <button type="button" className="btn-sm cfg-head-action" onClick={() => setInspectingId(null)}>
              Close
            </button>
          </div>
          <ConversationBody
            key={inspected.conversation}
            id={inspected.conversation}
            autoScroll={false}
            hideHeader
            hideStatusCard
            readOnly
          />
        </section>
      )}

      <section className="panel cfg-card" aria-labelledby="goal-tasks-title">
        <div className="cfg-card-head">
          <h2 id="goal-tasks-title">Tasks</h2>
          <span className="badge">{tasks.length}</span>
        </div>
        {tasks.length === 0 ? (
          <div className="cfg-empty">No tasks recorded yet.</div>
        ) : (
          <div className="goal-task-list">
            {tasks.map((t) => (
              <div key={t.id} className="goal-task">
                <div className="row">
                  <b>{t.title}</b>
                  <span className={"badge " + taskStateBadgeClass(t.state)}>{t.state}</span>
                  {t.verified_by === "tahoma" && <span className="badge ok">Tahoma checked</span>}
                  {t.verified_by === "agent" && <span className="badge warn">Agent reported</span>}
                  {t.assignee_name && <span className="sub">@{t.assignee_name}</span>}
                </div>
                {t.brief && <div className="goal-task-brief">{t.brief}</div>}
                {t.check_cmd && <div className="sub">Check: <code>{t.check_cmd}</code></div>}
                {t.check_summary && <div className="sub">{t.check_summary}</div>}
              </div>
            ))}
          </div>
        )}
      </section>
    </div>
  );
}

export default function Goal({ id }: { id: number }) {
  const [detail, setDetail] = useState<GoalDetail>();
  const [error, setError] = useState("");
  const [tab, setTab] = useState<GoalTab>("lead");
  const [stopping, setStopping] = useState(false);
  const [showHandoverForm, setShowHandoverForm] = useState(false);
  const [handoverFocus, setHandoverFocus] = useState("");
  const [handingOver, setHandingOver] = useState(false);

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
    setTab("lead");
    setShowHandoverForm(false);
    setHandoverFocus("");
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

  async function handoverLead() {
    if (handingOver || detail?.goal.state !== "working" || !detail?.is_owner) return;
    const n = state.navs;
    setHandingOver(true);
    try {
      const payload: { next_focus?: string } = {};
      if (handoverFocus.trim()) payload.next_focus = handoverFocus.trim();
      const res = await api<{ lead_generation?: number }>(`/api/goals/${id}/handover`, payload);
      if (n !== state.navs || state.leaving) return;
      toast(res.lead_generation ? `Handed over to Lead #${res.lead_generation}` : "Handed over to fresh lead");
      setShowHandoverForm(false);
      setHandoverFocus("");
      await fetchGoal(true);
    } catch (e) {
      if (n === state.navs) toast(errorMessage(e), 6000);
    } finally {
      setHandingOver(false);
    }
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

  const {
    goal,
    parent_goal: parentGoal,
    subgoals = [],
    checks,
    open_approvals: approvals = [],
    members = [],
    tasks = [],
    placements = [],
    handovers = [],
    board_count: boardCount = 0,
  } = detail;
  const leadGeneration = goal.lead_generation ?? 1;
  const canHandover = detail.is_owner && goal.state === "working";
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
        {parentGoal ? (
          <a href={"/goals/" + parentGoal.id} id="goal-parent-link" className="goal-parent-crumb">
            ↑ Parent goal #{parentGoal.id}
          </a>
        ) : goal.parent_goal_id ? (
          <a href={"/goals/" + goal.parent_goal_id} id="goal-parent-link" className="goal-parent-crumb">
            ↑ Parent goal #{goal.parent_goal_id}
          </a>
        ) : null}
        <span className="sub grow">Goal #{goal.id}</span>
        {canHandover && (
          <button
            type="button"
            id="goal-handover-btn"
            className="btn-sm"
            disabled={handingOver}
            onClick={() => setShowHandoverForm((v) => !v)}
          >
            Hand over to fresh lead
          </button>
        )}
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

      {canHandover && showHandoverForm && (
        <section className="panel goal-handover-form" aria-label="Hand over to fresh lead">
          <div className="slabel">Hand over to fresh lead (Lead #{leadGeneration + 1})</div>
          <p className="sub">
            Starts a fresh lead conversation and worktree from the latest milestone commit while keeping tasks, board posts, and swarm members intact. Any running lead turn will be cancelled.
          </p>
          <textarea
            rows={3}
            id="goal-handover-focus"
            aria-label="Next milestone focus (optional)"
            placeholder="Optional next-milestone focus or guidance for the fresh lead…"
            value={handoverFocus}
            disabled={handingOver}
            onChange={(e) => setHandoverFocus(e.target.value)}
          />
          <div className="row">
            <button
              type="button"
              id="goal-handover-confirm"
              className="primary btn-sm"
              disabled={handingOver}
              onClick={() => void handoverLead()}
            >
              {handingOver ? "Handing over…" : "Confirm handover"}
            </button>
            <button
              type="button"
              className="btn-sm"
              disabled={handingOver}
              onClick={() => setShowHandoverForm(false)}
            >
              Cancel
            </button>
          </div>
        </section>
      )}

      <section className="panel goal-head" aria-labelledby="goal-title">
        <div className="row goal-head-badges">
          <span className={"badge " + goalStateBadgeClass(goal.state)}>{goalStateWords(goal.state)}</span>
          {leadGeneration > 1 && <span className="badge" id="goal-lead-gen-badge">Lead #{leadGeneration}</span>}
          {goal.plan_first && <span className="badge">Plan first</span>}
          {goal.multi_sandbox && <span className="badge" id="goal-multi-sandbox-badge">Multi-sandbox</span>}
          {parentGoal && (
            <a className="badge" href={"/goals/" + parentGoal.id}>
              Sub-goal of #{parentGoal.id}
            </a>
          )}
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

        {!!goal.plan_approved_at && goal.plan_summary && (
          <details className="goal-context">
            <summary>Approved plan ({ago(goal.plan_approved_at)})</summary>
            <pre>{goal.plan_summary}</pre>
          </details>
        )}

        {handovers.length > 0 && (
          <details className="goal-context goal-handovers" id="goal-handovers">
            <summary>Milestone handovers ({handovers.length})</summary>
            <div className="goal-handover-list">
              {handovers.map((h) => (
                <div key={h.id} className="goal-handover-item">
                  <div className="row goal-handover-head">
                    <span className="badge">Lead #{h.generation}</span>
                    <span className="sub">
                      initiated by {h.initiated_by === "lead" ? "@lead" : <Actor actor={h.initiated_by} />}
                    </span>
                    {h.commit_sha && <code title={h.commit_sha}>{h.commit_sha.slice(0, 12)}</code>}
                    <span className="sub">{ago(h.created_at)}</span>
                    <span className="goal-handover-links">
                      <a href={`/conv/${h.from_conversation}`}>Lead #{h.generation - 1}</a>
                      {" → "}
                      <a href={`/conv/${h.to_conversation}`}>Lead #{h.generation}</a>
                    </span>
                  </div>
                  {h.milestone_summary && (
                    <div className="goal-handover-text">
                      <span className="slabel">Milestone summary</span>
                      <div className="goal-task-brief">{h.milestone_summary}</div>
                    </div>
                  )}
                  {h.next_focus && (
                    <div className="goal-handover-text">
                      <span className="slabel">Next focus</span>
                      <div className="goal-task-brief">{h.next_focus}</div>
                    </div>
                  )}
                </div>
              ))}
            </div>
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

      {subgoals.length > 0 && (
        <section className="panel cfg-card goal-subgoals" id="goal-subgoals" aria-labelledby="goal-subgoals-title">
          <div className="cfg-card-head">
            <h2 id="goal-subgoals-title">Sub-goals</h2>
            <span className="badge">{subgoals.length}</span>
          </div>
          <div className="goal-subgoal-list">
            {subgoals.map((sg) => {
              const sgHeading = sg.request.trim().split(/\r?\n/, 1)[0] || `Goal #${sg.id}`;
              const sgPrHref = safeExternalUrl(sg.submitted_pr);
              return (
                <div key={sg.id} className="goal-subgoal-item">
                  <div className="row goal-subgoal-head">
                    <a href={"/goals/" + sg.id}><b>#{sg.id}</b> {sgHeading.length > 120 ? sgHeading.slice(0, 118) + "…" : sgHeading}</a>
                    <span className={"badge " + goalStateBadgeClass(sg.state)}>{goalStateWords(sg.state)}</span>
                    {sg.ad_hoc ? (
                      <span className="badge">Ad hoc</span>
                    ) : (
                      <span className="badge">{sg.coworker_name || coworkerName(sg.coworker)}</span>
                    )}
                    {sg.submitted_branch && <code>{sg.submitted_branch}</code>}
                    {sgPrHref && (
                      <a href={sgPrHref} target="_blank" rel="noopener noreferrer" className="sub">PR ↗</a>
                    )}
                    <span className="sub goal-subgoal-time">{ago(sg.updated_at)}</span>
                  </div>
                </div>
              );
            })}
          </div>
        </section>
      )}

      {approvals.length > 0 && (
        <section className="goal-approvals" aria-label="Open decisions">
          {approvals.map((ap) =>
            ap.kind === "goal_plan" && ap.plan ? (
              <PlanApprovalPanel key={ap.id} approval={ap} tasks={tasks} onResolved={() => void fetchGoal(true)} />
            ) : (
              <ApprovalBanner key={ap.id} approval={ap} onResolved={() => void fetchGoal(true)} />
            )
          )}
        </section>
      )}

      <div className="subtabs" role="tablist" aria-label="Goal views">
        <a
          href="#lead"
          role="tab"
          aria-selected={tab === "lead"}
          className={tab === "lead" ? "on" : ""}
          onClick={(e) => {
            e.preventDefault();
            setTab("lead");
          }}
        >
          Lead conversation
        </a>
        <a
          href="#swarm"
          role="tab"
          aria-selected={tab === "swarm"}
          className={tab === "swarm" ? "on" : ""}
          onClick={(e) => {
            e.preventDefault();
            setTab("swarm");
          }}
        >
          Swarm &amp; tasks ({members.length} · {tasks.length})
        </a>
        <a
          href="#board"
          role="tab"
          aria-selected={tab === "board"}
          className={tab === "board" ? "on" : ""}
          onClick={(e) => {
            e.preventDefault();
            setTab("board");
          }}
        >
          Board ({boardCount})
        </a>
      </div>

      {tab === "lead" && (
        goal.lead_conversation > 0 ? (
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
                ? "Messages redirect the lead; use the buttons above to approve, revise, decline, accept, or send back."
                : undefined
            }
            onStreamUpdate={handleStreamUpdate}
          />
        ) : (
          <div className="empty">Lead conversation is starting…</div>
        )
      )}

      {tab === "swarm" && <SwarmAndTasks members={members} tasks={tasks} placements={placements} />}
      {tab === "board" && <GoalBoard goalId={goal.id} terminal={isTerminal} />}
    </div>
  );
}
