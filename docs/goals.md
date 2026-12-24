# Goals and swarms

Give Tahoma a multi-step goal from your own coding agent or the dashboard. A lead agent plans
the work, adds other agents on any harness or model as it needs them, and coordinates them
through a shared board. The swarm keeps iterating until the checks pass, and asks you only
when a decision is yours to make.

Tahoma's own code — not another agent — decides who wakes, when commits are checked, when
limits are reached, and when the swarm stops.

```mermaid
flowchart LR
    agent["Your coding agent (Claude Code, Codex)"]
    dash["Dashboard"]
    goal["Goal in Postgres (objective, checks, tasks, board, limits, Stop)"]
    lead["Lead agent"]
    agents["Swarm agents (mixed harnesses and models)"]
    check["Tahoma checks commits"]
    agent <--> goal
    dash <--> goal
    goal <--> lead
    lead <--> agents
    lead -->|"submits commits"| check
    check -->|"fail, back to lead"| lead
    check -->|"pass or not checked, ready for you"| goal
```

## Terms

| Term | What it is | How long it lasts |
|---|---|---|
| **Coworker** | Shared know-how, config, memory, and access | Permanent. Multiple people can give the same coworker goals at once. |
| **Goal** | One piece of work, owned by the person who started it | Until the owner accepts it or someone stops it (or it times out after 7 days waiting). |
| **Swarm** | The agents working on one goal (the lead plus any members it adds) | As long as the goal. |
| **Agent (member)** | A temporary worker with its own conversation, git worktree, harness, and model | At most as long as the goal (or until the lead removes it). |

Sleeping agents run no processes and consume no tokens.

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

- Start a goal on a permanent coworker or as an ad hoc goal (`start_goal`), with a
  caller-supplied `request_id` so retries are idempotent
- Read status, tasks, checks, board activity, and any open question (`goal_status`, `list_goals`)
- Send the lead a message to redirect the work (`message_goal`)
- Stop the goal immediately (`stop_goal`)
- List permanent coworkers eligible for goals (`list_coworkers`)

It **cannot**:

- Answer a question the swarm puts to you or accept a finished result
- Create, change, or delete coworkers, secrets, or schedules
- Join the swarm or add agents to it

Decisions stay with you on the dashboard because the swarm writes the question your coding
agent reads; letting the same coding agent answer it would allow agents to approve agents.
`goal_status` returns the open question and a direct link to the goal page. Status checks read
Postgres and never wake a model, and you can close your terminal at any time and check back in
a later session. See [Goal tools](tools.md#goal-tools) for the full tool reference.

### From the dashboard

Open **Goals** (`/goals`) to list goals, filter by state or owner, or start a new goal. Open a
goal (`/goals/<id>`) to inspect the objective, CI checks, task list, swarm members, shared
board, and lead conversation, send a redirecting message, answer approvals, or press **Stop**.
Goals waiting on you appear in Overview's **Needs a person** list and in the count badge beside
**Goals** in the sidebar. See [Dashboard](dashboard.md#goals).

## Handing over code

- **Code comes from GitHub, not your computer.** The swarm clones the repository in its own
  sandbox; unpushed local edits are never transferred.
- **Push first when continuing local work.** If you name a branch or commit, Tahoma resolves it
  to a 40-character commit SHA before starting and verifies that the goal's credentials can read
  it (failing closed on unpushed or unreachable refs). Without a branch, Tahoma uses the
  repository's default branch. Every member's git worktree starts from that recorded commit.
- **Request and agent context stay separate.** `start_goal` stores your `request` and your
  coding agent's `context` in separate fields, and tags both in prompts as arriving via your
  coding agent so the swarm sees your words separately from agent notes.
- **Results come back in Git.** Completed code work returns as a pushed branch and pull request
  that you or your coding agent can inspect and fetch.

## Ad hoc goals and credential isolation

You can run a goal on an existing coworker or start an **ad hoc** goal without naming one:

| | On a coworker | Ad hoc |
|---|---|---|
| **How you start** | Name a permanent coworker (e.g. `finch`) | Omit the coworker |
| **Know-how** | The coworker's `AGENTS.md`, `SOUL.md`, skills, and repos | Only your request, context, and the repository |
| **Credentials** | The coworker's own credentials and connections | Only dedicated ad hoc credentials (`TAHOMA_GOAL_ADHOC_*`) |
| **Sandbox** | The coworker's sandbox (per-goal sandboxes planned in Step 4) | A dedicated sandbox created for the goal, removed after Accept or Stop |
| **Afterwards** | The coworker stays | Unpushed work is rescued, the sandbox is removed, the temporary coworker is archived, and the goal's history stays readable |

The root `tahoma` coworker never runs goals directly because it holds permission to edit or
delete every coworker. Ad hoc goals create an isolated temporary coworker (`kind = 'goal_adhoc'`,
reserved ID `goal-<id>`) that is excluded from normal coworker lists, `ask_coworker`, schedules,
direct `/api/chat`, AG-UI, voice calls, and all management tools.

### Strict credential and sandbox isolation

- **Allow-listed credentials only:** An ad hoc goal receives only the credentials explicitly
  configured for ad hoc goals: `TAHOMA_GOAL_ADHOC_GITHUB_TOKEN` (mapped to `GITHUB_TOKEN` and
  `GH_TOKEN`), `TAHOMA_GOAL_ADHOC_ANTHROPIC_API_KEY`, `TAHOMA_GOAL_ADHOC_CODEX_API_KEY`, and any
  safe extra variables listed in `TAHOMA_GOAL_ADHOC_ENV`. It **never** inherits
  `TAHOMA_SANDBOX_ENV`, `global_secrets`, another coworker's secrets, or host fallback tokens —
  including during pre-start commit resolution, CI lookups, and rescue pushes. When
  `TAHOMA_PROXY_KEYS` is set, real ad hoc model keys stay in Tahoma and never enter the sandbox.
- **Token scope note:** `TAHOMA_GOAL_ADHOC_GITHUB_TOKEN` still reaches every repository that
  token grants access to; per-goal GitHub App installation tokens are not included in this
  release.
- **Isolated sandboxes only:** Ad hoc goals require an isolated sandbox provider (`nitro`,
  `e2b`, `daytona`, or `docker`) via `TAHOMA_GOAL_ADHOC_SANDBOX` (or an isolated
  `TAHOMA_DEFAULT_SANDBOX`). Ad hoc goals **refuse `local`, `machine`, and `rex`** because those
  providers share a host, home directory, or OS user with Tahoma or other coworkers.
- **Crash-safe cleanup without losing unpushed work:** On **Accept** or **Stop**, Tahoma
  atomically marks the goal terminal, archives the temporary coworker, cancels queued and
  running turns, and schedules asynchronous cleanup. Once all turns stop, Tahoma rescues dirty
  or unpushed commits to `tahoma/goal-<id>/<branch>` (or captures a bounded,
  leak-redacted diff summary if push fails) before removing the sandbox with retries so Nitro
  volumes and containers do not leak across process restarts.

## The swarm and shared board

Any goal lead can add swarm members inside its coworker's sandbox (or join another permanent
coworker that a manager allowed in config). Ad hoc goals get a dedicated isolated sandbox per
goal; goals on a permanent coworker share that coworker's sandbox until per-goal coworker
sandboxes arrive in Step 4.

- **Mixed harnesses and models:** Only the lead adds or removes members (`goal_add_member`,
  `goal_remove_member`). Each member has its own conversation, git worktree (checked for free
  disk space before creation), and complete validated harness configuration (`claude`, `codex`,
  `opencode`, or `acp` with an explicit command — never inheriting model, mode, or args from
  another harness). When a member turn ends (other than for a retry), Tahoma stops processes the
  turn left behind without removing its worktree.
- **Joining another coworker:** Adding a member backed by a permanent coworker requires a
  manager to allow it in config (`goal_coworkers` on the source coworker, or
  `allow_ad_hoc_goal_join` for ad hoc goals), and always refuses `tahoma` and archived or paused
  coworkers.
- **Task list:** The lead creates and updates tasks (`goal_create_task`, `goal_update_task`).
  Members claim approved tasks atomically (`goal_claim_task`) and mark them done
  (`goal_complete_task`), recording which owner message sequence they saw so stale results are
  flagged if the owner redirected the goal mid-flight. Tasks can carry check commands; the
  dashboard shows whether a task was **Tahoma checked** or **Agent reported**. Worker
  completions coalesce into a single wake for the lead once its current turn finishes.
- **Shared board and anti-loop rules:** Every goal has one append-only board
  (`goal_board_read`, `goal_board_post`) scanned for credentials on every post. In member
  prompts, board posts are fenced as untrusted agent data: only the owner's request, owner
  messages, and assigned tasks direct an agent. Mentioning `@name`, `@role`, or (for the lead
  only) `@all` wakes sleeping members with at most one pending wake per member. Two code rules
  stop ping-pong loops:
  1. **Pairwise reply rule:** Between any pair of members, a mention wakes once (`asked`) and
     the reply wakes once (`replied`); further mentions between that pair post to the board
     without waking either agent until objective work occurs (a new git commit, a task state
     change, a CI check result, or an owner message/decision).
  2. **Zero-progress turn caps:** Per-member and per-goal caps on turns that produce no
     objective progress suppress peer wakes so an unproductive swarm goes quiet instead of
     looping.
- **Automatic verifier:** On repository goals, once two or more agents write code (by `coder`
  role or distinct committing members) and no verifier exists, Tahoma automatically adds a
  verifier agent (configured with `TAHOMA_GOAL_VERIFIER_HARNESS` and
  `TAHOMA_GOAL_VERIFIER_MODEL`, defaulting to the lead's harness and model). The verifier
  reviews diffs and tests and reports findings to the lead; it is advisory and never blocks
  `goal_submit` or accepts a goal.
- **Stall detection:** Tahoma's Postgres sweep (running in both `postgres` and `temporal`
  scheduler modes) checks that every open goal has a queued or running turn, a CI check in
  progress, a scheduled wake, or a person to wait for. If a working swarm goes quiet with
  nothing pending, Tahoma wakes the lead once; if no new progress follows, the goal moves to
  `needs_person`.
- **Limits and human priority:** Defaults cap each user at 5 open goals
  (`TAHOMA_GOALS_MAX_OPEN_PER_USER`) and 20 starts per hour
  (`TAHOMA_GOALS_MAX_PER_HOUR_PER_USER`), and each goal at 4 concurrent active agents
  (`TAHOMA_GOAL_MAX_CONCURRENT_AGENTS`, further bounded by sandbox size), 24 hours of active
  working/checking time (`TAHOMA_GOAL_TIME_LIMIT`, paused while waiting on the owner), and 10
  failed check attempts (`TAHOMA_GOAL_MAX_FAILED_ATTEMPTS`). Extra agents wait for a slot, and
  ordinary human turns take priority over queued goal turns in the run queue. Reaching the time
  or attempt limit moves the goal to `needs_person` with a report.

## Approvals vs messages

When the lead needs an owner decision (`goal_ask_owner`) or submits finished work for review,
Tahoma creates an approval tied strictly to the **goal's owner** with fixed button labels:

- **Question (`goal_question`):** **Approve** and **Decline** (optional short note on Decline)
- **Result review (`goal_review`):** **Accept** and **Send back** (optional short note on Send back)

Rules enforced in code:

- **Owner-only:** Only the goal's owner can approve, decline, accept, or send back (checked
  before spending the approval). Other signed-in users can view the goal (subject to
  `TAHOMA_SCOPE_CONVERSATIONS`) and see who it waits on, but cannot decide it.
- **Messages never spend approvals:** Sending a message on the goal page or through
  `message_goal` wakes the lead to redirect the work — even while a question or result is open —
  and **never** answers an approval.
- **Atomic and staleness-checked:** An answer applies inside the transaction that spends it.
  Answering a review for a submission that the lead has since replaced (or that an owner message
  invalidated) is rejected with `409`.
- **7-day window:** Both owner questions and ready results stay open for **7 days** (not the
  30-minute window used by manager confirmations). The goal's active time limit pauses while
  waiting on the owner. After 7 days without a decision, Tahoma stops the goal
  (`timed_out_waiting`), cleans up any ad hoc sandbox, and leaves the pull request in place.

## CI checks and missing CI

When the lead calls `goal_submit`, Tahoma records the exact commit SHA (and branch, PR URL,
summary, and latest owner message sequence seen) and moves the goal to `checking`:

- **Checked by commit SHA:** Tahoma queries GitHub Actions runs for `head_sha`, grouping by
  workflow and evaluating the latest run per workflow after a short appearance grace window so
  newly pushed workflows have time to register.
- **Failure loops back:** If any workflow fails, Tahoma increments `failed_attempts` and wakes
  the lead with the failure summary (or moves to `needs_person` at the attempt cap).
- **Missing CI is never a pass:** If no GitHub Actions workflow runs for the commit (or every run
  is skipped or neutral), Tahoma marks the check state **`Not checked`** — never `passed` — and
  moves the goal to `ready` so you know CI did not verify it.
- **Owner messages invalidate in-flight checks:** If you message the lead while CI is running,
  the goal returns to `working` and a late pass for the superseded submission will not mark the
  goal `ready`.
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
2. **Use a non-merging, non-deploying `GITHUB_TOKEN`:** Both permanent coworkers running goals
   and `TAHOMA_GOAL_ADHOC_GITHUB_TOKEN` must use tokens that can clone, push feature branches,
   open pull requests, and read Actions workflows (`actions: read`), and **cannot** merge
   protected branches, bypass branch protection, approve pull requests, trigger production
   deployments, or administer repositories.
3. **Scope coworker connections and grants:** Goals on a permanent coworker inherit that
   coworker's sandbox, connections, and non-alert grants (goal turns never receive manager
   authority, `remember`, Slack posting tools, or alert `aws_role`). Review a coworker's
   connections, AWS grants, and `goal_coworkers` list before running goals on it.
4. **Isolate ad hoc sandboxes:** Configure `TAHOMA_GOAL_ADHOC_SANDBOX` to an isolated provider
   (`nitro`, `e2b`, `daytona`, or `docker`) and enable `TAHOMA_PROXY_KEYS` so real model keys
   stay out of sandboxes.
5. **Keep dashboard sign-in verified:** Use OIDC or ALB sign-in in shared deployments (never
   `TAHOMA_DEV_USER` beyond loopback) and revoke unused `tat_` tokens in **Settings → Access
   tokens**.

## Rollout and rollback

Goals are gated behind [`TAHOMA_GOALS_ENABLED`](configuration.md) (default `false`):

- **`false` (default):** Goals are completely off. `/mcp/goals`, `/goals`, `/goals/{id}`,
  `/api/goals*`, and `/api/tokens*` return `404`, the dashboard hides the **Goals** nav link and
  **Settings → Access tokens**, goal MCP tools are not registered, and the goal sweep does not
  start.
- **`true`:** Full goals and swarms enabled.
- **`drain` (safe rollback):** Refuses new goal starts (`start_goal`, `POST /api/goals`) and new
  access tokens (`POST /api/tokens`), while keeping existing goals readable, approvable, and
  stoppable and keeping sweeps and ad hoc sandbox cleanups running so open goals finish cleanly.
  Ordinary conversations, schedules, webhooks, and `ask_coworker` are unaffected.

## Current release vs planned

- **Current release (Steps 1–3):**
  - Goal commands and crash-safe Postgres loop (works under both `postgres` and `temporal`
    schedulers)
  - Coding-agent MCP server (`/mcp/goals`) with `tat_` personal access tokens
  - Dashboard Goals list, Goal detail page, 7-day owner approvals, **Needs a person**
    integration, waiting badge, and **Settings → Access tokens**
  - Ad hoc goals with strict credential isolation, isolated sandboxes, and crash-safe unpushed
    work rescue + sandbox removal
  - Multi-agent swarms on ad hoc goals with mixed harnesses/models, task list, append-only
    shared board, pairwise + zero-progress anti-loop enforcement, automatic verifier, and stall
    detection
- **Planned:**
  - **Per-goal coworker sandboxes (Step 4):** dedicated sandbox and read-only memory snapshot
    per goal on permanent coworkers so one coworker can run multiple swarms concurrently
  - **Slack integration (Step 5):** start, follow (in-place updated status message), approve, and
    accept goals in Slack, 24h waiting reminders, and verified Slack-to-dashboard owner pairing
  - **Plan-first mode (Step 6):** optional `planning` state to review and approve a proposed plan
    before execution begins
  - **Very large goals (Step 7):** fresh lead handover between milestones, multi-sandbox goals,
    sandbox out-of-memory detection, and pushed terminal events
