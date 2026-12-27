import { useRef, useState, type FormEvent } from "react";
import { api, errorMessage, toast, useGet } from "./lib";
import { go, sidebar } from "./nav";
import { state } from "./state";
import type { CoworkerDetail, GoalDetail, GoalRecord } from "./types";
import { Dialog } from "./ui";

const AD_HOC_SANDBOXES = ["nitro", "e2b", "docker", "daytona"];

function makeRequestId(): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return crypto.randomUUID();
  }
  return `goal-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
}

type StartGoalResponse =
  | { goal?: GoalDetail | GoalRecord; id?: number }
  | GoalDetail;

function extractGoalId(res: StartGoalResponse): number {
  if (res && "goal" in res && res.goal) {
    if ("id" in res.goal && typeof res.goal.id === "number") return res.goal.id;
    if ("goal" in res.goal && res.goal.goal && typeof res.goal.goal.id === "number") {
      return res.goal.goal.id;
    }
  }
  if (res && "id" in res && typeof res.id === "number") return res.id;
  return 0;
}

export function StartGoalDialog({ close }: { close: () => void }) {
  const coworkers = state.coworkers.filter((c) => c.ID !== "tahoma");
  const [request, setRequest] = useState("");
  const [coworker, setCoworker] = useState("");
  const [repo, setRepo] = useState("");
  const [branch, setBranch] = useState("");
  const [sandbox, setSandbox] = useState("");
  const [checksText, setChecksText] = useState("");
  const [planFirst, setPlanFirst] = useState(false);
  const [multiSandbox, setMultiSandbox] = useState(false);
  const [busy, setBusy] = useState(false);
  const requestId = useRef(makeRequestId());
  const mounted = useRef(true);

  const { data: cwDetail } = useGet<CoworkerDetail>(
    coworker ? "/api/coworkers/" + encodeURIComponent(coworker) : null
  );
  const suggestedRepos = cwDetail?.config?.repos || [];

  function dirty() {
    requestId.current = makeRequestId();
  }

  async function submit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const objective = request.trim();
    if (!objective || busy || !state.goalsCanStart) return;
    const checks = checksText
      .split("\n")
      .map((line) => line.trim())
      .filter(Boolean);
    const body: Record<string, unknown> = {
      request: objective,
      request_id: requestId.current,
    };
    if (coworker) body.coworker = coworker;
    if (repo.trim()) body.repo = repo.trim();
    if (branch.trim()) body.branch = branch.trim();
    if (!coworker && sandbox) body.sandbox = sandbox;
    if (checks.length) body.checks = checks;
    if (planFirst) body.plan_first = true;
    if (multiSandbox) body.multi_sandbox = true;

    const n = state.navs;
    setBusy(true);
    try {
      const res = await api<StartGoalResponse>("/api/goals", body);
      if (!mounted.current || n !== state.navs || state.leaving) return;
      const id = extractGoalId(res);
      close();
      void sidebar().catch(() => undefined);
      if (id > 0) go("/goals/" + id);
      else go("/goals");
    } catch (err) {
      if (mounted.current && n === state.navs) toast(errorMessage(err), 6000);
    } finally {
      if (mounted.current) setBusy(false);
    }
  }

  return (
    <Dialog
      aria-labelledby="start-goal-title"
      onClose={() => {
        mounted.current = false;
        close();
      }}
    >
      <div>
        <h1 id="start-goal-title" tabIndex={-1} data-focus>Start a goal</h1>
        <div className="sub" style={{ marginBottom: 14 }}>
          State the outcome once. The lead plans the work, iterates when checks fail, and asks you only for decisions
          that are yours to make.
        </div>
        <form onSubmit={submit}>
          <div className="form">
            <label htmlFor="g_req">Objective</label>
            <textarea
              id="g_req"
              rows={4}
              required
              data-focus
              placeholder="Move notifications to the new retry queue across the API, worker, and dashboard."
              value={request}
              onChange={(e) => {
                setRequest(e.target.value);
                dirty();
              }}
            />

            <label htmlFor="g_cw">Coworker</label>
            <select
              id="g_cw"
              value={coworker}
              onChange={(e) => {
                setCoworker(e.target.value);
                dirty();
              }}
            >
              <option value="">Ad hoc (temporary isolated sandbox)</option>
              {coworkers.map((c) => (
                <option key={c.ID} value={c.ID}>{c.Name}</option>
              ))}
            </select>

            <label htmlFor="g_repo">Repository</label>
            <div>
              <input
                id="g_repo"
                type="text"
                list="g_repo_list"
                placeholder="example/repo (optional for non-code work)"
                value={repo}
                onChange={(e) => {
                  setRepo(e.target.value);
                  dirty();
                }}
              />
              {suggestedRepos.length > 0 && (
                <datalist id="g_repo_list">
                  {suggestedRepos.map((r) => <option key={r} value={r} />)}
                </datalist>
              )}
            </div>

            <label htmlFor="g_branch">Branch or commit</label>
            <input
              id="g_branch"
              type="text"
              placeholder="Default branch (must already be pushed to the remote)"
              value={branch}
              onChange={(e) => {
                setBranch(e.target.value);
                dirty();
              }}
            />

            {!coworker && (
              <>
                <label htmlFor="g_sb">Sandbox</label>
                <div>
                  <select
                    id="g_sb"
                    value={sandbox}
                    onChange={(e) => {
                      setSandbox(e.target.value);
                      dirty();
                    }}
                  >
                    <option value="">Deployment default</option>
                    {AD_HOC_SANDBOXES.map((sb) => (
                      <option key={sb} value={sb}>{sb}</option>
                    ))}
                  </select>
                  <div className="sub cfg-hint">
                    Ad hoc goals run in an isolated sandbox and never on <code>local</code>, <code>machine</code>, or <code>rex</code>.
                  </div>
                </div>
              </>
            )}

            <label htmlFor="g_checks">CI workflows</label>
            <div>
              <textarea
                id="g_checks"
                rows={2}
                placeholder="Optional GitHub Actions workflow names (e.g. CI), one per line"
                value={checksText}
                onChange={(e) => {
                  setChecksText(e.target.value);
                  dirty();
                }}
              />
              <div className="sub cfg-hint">
                Exact <code>name:</code> values from <code>.github/workflows/*.yml</code>, not shell commands. Leave
                blank to check all GitHub Actions workflows triggered on the commit.
              </div>
            </div>

            <label htmlFor="g_plan_first">Plan first</label>
            <div>
              <label className="row goal-plan-toggle">
                <input
                  id="g_plan_first"
                  type="checkbox"
                  checked={planFirst}
                  onChange={(e) => {
                    setPlanFirst(e.target.checked);
                    dirty();
                  }}
                />
                <span>Explore and bring back a plan for approval before implementing</span>
              </label>
              <div className="sub cfg-hint">
                Useful for large or unclear goals: the swarm explores read-only, proposes tasks, checks, and open
                questions at once, and waits for you to edit or approve before writing code.
              </div>
            </div>

            <label htmlFor="g_multi_sandbox">Multi-sandbox</label>
            <div>
              <label className="row goal-plan-toggle">
                <input
                  id="g_multi_sandbox"
                  type="checkbox"
                  checked={multiSandbox}
                  onChange={(e) => {
                    setMultiSandbox(e.target.checked);
                    dirty();
                  }}
                />
                <span>Allow multiple sandboxes for this goal (push-safety opt-in)</span>
              </label>
              <div className="sub cfg-hint">
                Off by default so repositories that disallow pushing or run deploy automation on branch pushes stay in
                one sandbox. When enabled on a repository goal, members coordinate via dedicated git branches across
                extra sandboxes (or overflow automatically on OOM, high memory, or full concurrency).
              </div>
            </div>
          </div>

          <div className="row" style={{ marginTop: 16, justifyContent: "flex-end" }}>
            <button type="button" onClick={close}>Cancel</button>
            <button
              type="submit"
              className="primary"
              id="g_start_submit"
              disabled={busy || !request.trim() || !state.goalsCanStart}
            >
              {busy ? "Starting…" : "Start goal"}
            </button>
          </div>
        </form>
      </div>
    </Dialog>
  );
}
