# Goals

Give Tahoma a multi-step goal from your own coding agent or the dashboard. A coworker plans the
work, iterates when commit checks fail, and asks you only when a decision is yours to make.

Tahoma's own code — not another agent — decides when commits are checked, when limits are
reached, and when a goal pauses or stops.

```mermaid
flowchart LR
    agent["Your coding agent (Claude Code, Codex)"]
    dash["Dashboard"]
    goal["Goal in Postgres (objective, checks, limits, Stop)"]
    lead["Coworker lead turn"]
    check["Tahoma checks commits"]
    agent <--> goal
    dash <--> goal
    goal <--> lead
    lead -->|"submits commits"| check
    check -->|"fail, back to lead"| lead
    check -->|"pass or not checked, ready for you"| goal
```

## Terms

| Term | What it is | How long it lasts |
|---|---|---|
| **Coworker** | Shared know-how, config, memory, and access | Permanent. Multiple people can give the same coworker goals at once. |
| **Goal** | One piece of work, owned by the person who started it | Until the owner accepts it or someone stops it (or it times out after 7 days waiting). |

The root `tahoma` coworker never runs goals directly because it holds permission to edit or
delete every coworker.

## Starting and following a goal

Tahoma exposes one set of goal commands (`start`, `status`, `list`, `message`, `stop`, `accept`,
and `send back`). Both the coding-agent MCP server and the dashboard call the same commands, so
you can start a goal in your terminal and follow or decide on it in the dashboard.

### From your coding agent

1. Enable goals on Tahoma (`TAHOMA_GOALS_ENABLED=true`) and sign in to the dashboard.
2. Open **Settings → Access tokens** and create a personal access token (`tat_…`). Each token
   is shown once, stored as a SHA-256 hash, expires in up to 30 days, and stops working if you
   have not signed in to the dashboard within the last 7 days ([Credential lifetimes](lifetimes.md)).
3. Connect your coding agent to `https://tahoma.example.com/mcp/goals` with the bearer token.
   Deployments behind an authenticating AWS Application Load Balancer already forward `/mcp/*`
   without load-balancer sign-in ([Deploy](deploy.md#aws-application-load-balancer)).

**Claude Code:**

```bash
claude mcp add --transport http tahoma-goals https://tahoma.example.com/mcp/goals \
  --header "Authorization: Bearer tat_…"
```

**Codex (`~/.codex/config.toml`):**

```toml
[mcp_servers.tahoma_goals]
url = "https://tahoma.example.com/mcp/goals"
bearer_token_env_var = "TAHOMA_GOALS_TOKEN"
```

After connecting, your coding agent can:

- Start a goal on a permanent coworker or as an isolated ad hoc goal (`start_goal`), with a
  caller-supplied `request_id` so retries are idempotent
- Read status, checks, and any open question (`goal_status`, `list_goals`)
- Send the lead a message to redirect the work (`message_goal`, owner-only via `/mcp/goals`)
- Stop the goal immediately (`stop_goal`, owner-only via `/mcp/goals`)
- List permanent coworkers eligible for goals (`list_coworkers`, excluding `tahoma` and
  temporary ad hoc coworkers)

It **cannot**:

- Answer a question the goal puts to you or accept a finished result
- Create, change, or delete coworkers, secrets, or schedules

Decisions stay with you on the dashboard because the goal writes the question your coding agent
reads; letting the same coding agent answer it would allow agents to approve agents.
`goal_status` returns the open question and a direct link to the goal page. Status checks read
Postgres and never wake a model, and you can close your terminal at any time and check back in
a later session. See [Goal tools](tools.md#goal-tools) for the full tool reference.

### From the dashboard

Open **Goals** (`/goals`) to list goals, filter by state or owner, or start a new goal. Open a
goal (`/goals/<id>`) to inspect the objective, CI checks, and lead conversation, send a
redirecting message, answer approvals, or press **Stop goal**. Goals waiting on you appear in
Overview's **Needs a person** list and in the count badge beside **Goals** in the sidebar. See
[Dashboard](dashboard.md#goals).

## Handing over code

- **Code comes from GitHub, not your computer.** The coworker clones the repository in its
  sandbox; unpushed local edits are never transferred.
- **Push first when continuing local work.** If you name a branch or commit, Tahoma resolves it
  to a 40-character commit SHA before starting and verifies that the coworker's GitHub
  credentials can read it (failing closed on unpushed or unreachable refs). Without a branch,
  Tahoma uses the repository's default branch. The goal's git worktree for that repository
  starts from that recorded commit, while any other repositories configured on the coworker
  continue using their normal `origin/HEAD`.
- **Request and agent context stay separate.** `start_goal` stores your `request` and your
  coding agent's `context` in separate fields, and tags both in prompts as arriving via your
  coding agent so the lead sees your words separately from agent notes.
- **Results come back in Git.** Completed code work returns as a pushed branch and pull request
  that you or your coding agent can inspect and fetch.

## Ad hoc goals and credential isolation

You can run a goal on an existing permanent coworker or start an **ad hoc** goal without naming
one:

| | On a coworker | Ad hoc |
|---|---|---|
| **How you start** | Name a permanent coworker (e.g. `finch`) | Omit the coworker |
| **Know-how** | The coworker's `AGENTS.md`, `SOUL.md`, skills, and repos | Only your request, context, and the repository |
| **Credentials** | The coworker's own credentials and connections | Only dedicated ad hoc credentials (`TAHOMA_GOAL_ADHOC_*`) |
| **Sandbox** | The coworker's sandbox (per-goal sandboxes planned in Step 4) | A dedicated isolated sandbox created for the goal, removed after Accept or Stop |
| **Afterwards** | The coworker stays | Unpushed and dirty work is rescued, the sandbox is removed, the temporary coworker is archived, and the goal's history stays readable |

The root `tahoma` coworker never runs goals directly because it holds permission to edit or
delete every coworker. Ad hoc goals create an isolated temporary coworker (`kind = 'goal_adhoc'`,
reserved ID `goal-<id>`) that is excluded from normal coworker lists, `/api/coworkers/{id}/*`
routes, `ask_coworker`, schedules, direct `/api/chat`, AG-UI, voice calls, and all management
tools. Any pre-existing permanent coworker whose ID starts with `goal-` stays marked
`kind = 'permanent'` and continues working normally.

### Strict credential and sandbox isolation

- **Allow-listed credentials only:** An ad hoc goal receives only the credentials explicitly
  configured for ad hoc goals: `TAHOMA_GOAL_ADHOC_GITHUB_TOKEN` (mapped to `GITHUB_TOKEN` and
  `GH_TOKEN`), `TAHOMA_GOAL_ADHOC_ANTHROPIC_API_KEY`, `TAHOMA_GOAL_ADHOC_CODEX_API_KEY`, and any
  safe extra variables listed in `TAHOMA_GOAL_ADHOC_ENV`. It **never** inherits
  `TAHOMA_SANDBOX_ENV`, `global_secrets`, another coworker's secrets, OAuth/AWS/tailnet grants,
  or host fallback tokens — including during pre-start commit resolution, CI lookups, and rescue
  pushes. When `TAHOMA_PROXY_KEYS` is set, real ad hoc model keys stay in Tahoma and never enter
  the sandbox.
- **Token scope note:** `TAHOMA_GOAL_ADHOC_GITHUB_TOKEN` still reaches every repository that
  token grants access to; per-goal GitHub App installation tokens are not included in this
  release.
- **Isolated sandboxes only:** Ad hoc goals require an isolated sandbox provider (`nitro`,
  `e2b`, `daytona`, or `docker`) via `TAHOMA_GOAL_ADHOC_SANDBOX` (or an isolated
  `TAHOMA_DEFAULT_SANDBOX`). Ad hoc goals **refuse `local`, `machine`, and `rex`** because those
  providers share a host, home directory, or OS user with Tahoma or other coworkers.
- **Crash-safe cleanup without losing unpushed work:** On **Accept**, **Stop**, or 7-day
  waiting expiry, Tahoma atomically marks the goal terminal, archives the temporary coworker,
  cancels queued and running turns, and schedules asynchronous cleanup (running even in `drain`
  or after rolling back `TAHOMA_GOALS_ENABLED=false`). Cleanup claims one goal at a time with a
  renewable lease token so multiple Tahoma processes never overlap. Once all turns stop, Tahoma
  commits dirty worktrees (without repo hooks) and pushes unpushed branches to
  `tahoma/goal-<id>/<branch>` — or, if committing or pushing fails, captures a bounded,
  credential-redacted diff summary in `cleanup_note` — before handing sandbox removal to
  Tahoma's durable removal engine with retries.

## Approvals vs messages

When the lead needs an owner decision (`goal_ask_owner`) or submits finished work for review,
Tahoma creates an approval tied strictly to the **goal's owner** with fixed button labels:

- **Question (`goal_question`):** **Approve** and **Decline** (optional short note on Decline)
- **Result review (`goal_review`):** **Accept** and **Send back** (optional short note on Send back)

Rules enforced in code:

- **Owner-only:** Only the goal's owner can approve, decline, accept, or send back (checked
  before spending the approval). Other signed-in users can view the goal (subject to
  `TAHOMA_SCOPE_CONVERSATIONS`) and see who it waits on, but cannot decide it. Dashboard
  messages from non-owners are recorded as advisory `<teammate_messages trust="non_owner">`
  notes and never spoof owner messages or cancel CI checks.
- **Messages never spend approvals:** Sending a message on the goal page or through
  `message_goal` wakes the lead to redirect the work — even while a question or result is open —
  and **never** answers an approval.
- **Owner redirects are never lost:** Tahoma records which owner message sequence was delivered
  into each lead turn's prompt. If you send a newer message while a lead turn is running,
  `goal_submit` refuses the stale submission until a subsequent turn has seen your message.
- **Action-bound and staleness-checked:** Each question binds its exact action kind and
  sequence, and each review binds its `submission_seq`. Answering an approval that has been
  superseded returns `409 Conflict` without spending it or mutating the goal.
- **7-day window:** Both owner questions and ready results stay open for **7 days** (not the
  30-minute window used by manager confirmations). The goal's active time limit pauses while
  waiting on the owner. After 7 days without a decision, Tahoma stops the goal
  (`timed_out_waiting`) and leaves any pull request in place.

## CI checks, missing CI, and limits

When the lead calls `goal_submit`, Tahoma records the exact commit SHA (plus branch, pull
request URL, summary, and delivered owner message sequence) and moves the goal to `checking`:

- **Checked by commit SHA:** Tahoma queries GitHub Actions runs for `head_sha`, grouping by
  `workflow_id` and evaluating the latest run per workflow after a short appearance grace
  window so newly pushed workflows have time to register.
- **Failure loops back:** If any workflow fails (or an explicitly required check in `checks` is
  still missing or unpassed after the grace window), Tahoma increments `failed_attempts` and
  wakes the lead with the failure summary — or pauses in `needs_person` at the attempt cap.
- **Missing CI is never a pass:** When no explicit `checks` were specified and no GitHub Actions
  workflow runs for the commit (or every run is skipped or neutral), Tahoma marks the check
  state **`Not checked`** — never `passed` — and moves the goal to `ready` so you know CI did
  not verify it.
- **Owner messages invalidate in-flight checks:** If you message the lead while CI is running,
  the goal returns to `working` and a late pass for the superseded submission will not mark the
  goal `ready`.
- **Stall detection and limits:** Tahoma's Postgres sweep (running in both `postgres` and
  `temporal` scheduler modes, coordinated across processes with `FOR UPDATE SKIP LOCKED` leases)
  wakes the lead once per progress sequence if a `working` goal goes quiet with nothing pending,
  then pauses in `needs_person`. Defaults cap each user at 5 open goals
  (`TAHOMA_GOALS_MAX_OPEN_PER_USER`) and 20 starts per hour
  (`TAHOMA_GOALS_MAX_PER_HOUR_PER_USER`), and each goal at 4 concurrent runs
  (`TAHOMA_GOAL_MAX_CONCURRENT_AGENTS`, alongside `TAHOMA_PER_COWORKER` and `max_runs`), 24
  hours of active working/checking time (`TAHOMA_GOAL_TIME_LIMIT`), and 10 failed check
  attempts (`TAHOMA_GOAL_MAX_FAILED_ATTEMPTS`). Ordinary human turns take priority over queued
  goal turns in the run queue.
- **Owner still accepts:** Passing CI alone does not close a goal, and merging the pull request
  on GitHub does not automatically accept it. Non-code goals go straight to `ready` for owner
  review.

## Required safety preconditions

> [!IMPORTANT]
> Prompts cannot enforce safety rules on an agent that has a shell and a `GITHUB_TOKEN`.
> Configure these guardrails in GitHub and Tahoma **before** setting `TAHOMA_GOALS_ENABLED=true`.

1. **Protect default and release branches:** Enable GitHub branch protection or rulesets on
   default and protected branches requiring pull requests, required status checks, and human
   review, and blocking direct pushes and force-pushes.
2. **Use a non-merging, non-deploying `GITHUB_TOKEN`:** Coworkers running goals must use tokens
   that can clone, push feature branches, open pull requests, and read Actions workflows
   (`actions: read`), and **cannot** merge protected branches, bypass branch protection, approve
   pull requests, trigger production deployments, or administer repositories.
3. **Scope coworker connections and grants:** Goals on a coworker inherit that coworker's
   sandbox, connections, and non-alert grants (goal turns never receive manager authority,
   `remember`, `set_status`, Slack posting tools, schedules, or alert `aws_role`). Review a
   coworker's connections and AWS grants before running goals on it.
4. **Keep dashboard sign-in verified:** Use OIDC or ALB sign-in in shared deployments (never
   `TAHOMA_DEV_USER` beyond loopback) and revoke unused `tat_` tokens in **Settings → Access
   tokens**.

## Rollout and rollback

Goals are gated behind [`TAHOMA_GOALS_ENABLED`](configuration.md) (default `false`):

- **`false` (default):** Goals are completely off. `/mcp/goals`, `/goals`, `/goals/{id}`,
  `/api/goals*`, and `/api/tokens*` return `404`, the dashboard hides the **Goals** nav link and
  **Settings → Access tokens**, goal MCP tools are not registered, and the goal sweep does not
  start.
- **`true`:** Goals enabled.
- **`drain` (safe rollback):** Refuses new goal starts (`start_goal`, `POST /api/goals`) and new
  access tokens (`POST /api/tokens`), while keeping existing goals readable, approvable, and
  stoppable and keeping sweeps running so open goals finish cleanly. Ordinary conversations,
  schedules, webhooks, and `ask_coworker` are unaffected.

## Current release vs planned

- **Current release (Steps 1–2):**
  - Unified goal commands and crash-safe Postgres loop (works under both `postgres` and
    `temporal` schedulers across multiple Tahoma processes)
  - Commit-SHA GitHub Actions check evaluation with explicit `Not checked` handling
  - Coding-agent MCP server (`/mcp/goals`) with `tat_` personal access tokens
  - Dashboard Goals list, Goal detail page, 7-day owner approvals, **Needs a person**
    integration, waiting badge, and **Settings → Access tokens**
  - Ad hoc goals without naming a coworker in a dedicated isolated sandbox (`nitro`, `e2b`,
    `daytona`, or `docker`) with strict `TAHOMA_GOAL_ADHOC_*` credential isolation, route
    guards, and lease-fenced crash-safe unpushed-work rescue & sandbox cleanup on Accept/Stop
- **Planned:**
  - **Multi-agent swarms (Step 3):** lead-managed swarm members with mixed harnesses/models,
    task list, append-only shared board, anti-loop controls, and automatic verifier
  - **Per-goal coworker sandboxes (Step 4):** dedicated sandbox and read-only memory snapshot
    per goal on permanent coworkers
  - **Slack integration (Step 5):** start, follow, approve, and accept goals in Slack
  - **Plan-first mode (Step 6):** optional `planning` state to review a proposed plan before
    execution begins
  - **Very large goals (Step 7):** fresh lead handover between milestones and multi-sandbox goals
