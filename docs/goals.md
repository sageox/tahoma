# Goals and swarms

Give Tahoma a multi-step goal from your own coding agent, the dashboard, or Slack. A lead agent plans
the work, adds other agents on any harness or model as it needs them, and coordinates them
through a shared board. The swarm keeps iterating until the checks pass, and asks you only
when a decision is yours to make.

Tahoma's own code — not another agent — decides who wakes, when commits are checked, when
limits are reached, and when the swarm pauses or stops.

```mermaid
flowchart LR
    agent["Your coding agent (Claude Code, Codex)"]
    dash["Dashboard"]
    slack["Slack (optional)"]
    goal["Goal in Postgres (objective, checks, tasks, board, limits, Stop)"]
    lead["Lead agent"]
    agents["Swarm agents (mixed harnesses and models)"]
    check["Tahoma checks commits"]
    agent <--> goal
    dash <--> goal
    slack <--> goal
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

Sleeping agents run no processes and consume no tokens. The root `tahoma` coworker never runs
goals directly because it holds permission to edit or delete every coworker.

## Starting and following a goal

Tahoma exposes one set of goal commands (`start`, `status`, `list`, `message`, `stop`, `accept`,
and `send back`). Your coding agent, the dashboard, and Slack all call the same commands, so
you can start a goal in one place and follow or decide on it in another.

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
- Read status, checks, tasks, swarm members, board count, and any open question (`goal_status`, `list_goals`)
- Follow live progress without polling loops by subscribing to MCP resources
  (`tahoma://goals/{id}` or `tahoma://goals`, receiving `notifications/resources/updated` over
  `/mcp/goals` Streamable HTTP SSE), calling `goal_events` (long-poll up to 25 seconds for
  clients without SSE push support), or streaming `GET /api/goals/events` (SSE with optional
  `?goal_id=<id>&since=<seq>`, `Last-Event-ID`, and `Bearer tat_…` or dashboard auth)
- Send the lead a message to redirect the work (`message_goal`, owner-only via `/mcp/goals`)
- Hand over a `working` goal to a fresh lead session between milestones (`handover_goal`, owner-only via `/mcp/goals`)
- Stop the goal immediately (`stop_goal`, owner-only via `/mcp/goals`)
- List permanent coworkers eligible for goals (`list_coworkers`, excluding `tahoma` and
  temporary ad hoc coworkers)

It **cannot**:

- Answer a question the swarm puts to you or accept a finished result
- Create, change, or delete coworkers, secrets, or schedules
- Join the swarm or add agents to it

Decisions stay with you on the dashboard because the goal writes the question your coding agent
reads; letting the same coding agent answer it would allow agents to approve agents.
`goal_status` returns the open question and a direct link to the goal page. Status reads,
resource reads/subscriptions, `goal_events`, and `GET /api/goals/events` never wake a model,
re-verify your access token and `TAHOMA_SCOPE_CONVERSATIONS` visibility before every pushed
event (closing immediately if a token is revoked or expires), mask credentials in summaries,
and propagate across multiple Tahoma processes via Postgres `LISTEN/NOTIFY`. You can close your
terminal at any time and check back in a later session. See [Goal tools](tools.md#goal-tools)
for the full tool, resource, and SSE reference.

### From the dashboard

Open **Goals** (`/goals`) to list goals, filter by state or owner, or start a new goal. Open a
goal (`/goals/<id>`) to inspect the objective, CI checks, task list, swarm members, shared
board, and lead conversation, send a redirecting message, answer approvals, or press **Stop
goal**. Goals waiting on you appear in Overview's **Needs a person** list and in the count
badge beside **Goals** in the sidebar. See [Dashboard](dashboard.md#goals).

### From Slack

Mention a coworker to start a goal on it, or mention `@tahoma` to start an isolated ad hoc
goal. Tahoma posts one live progress card edited in place (`chat.update`) with fixed buttons
(**Stop**, **Approve** / **Decline**, **Accept** / **Send back**), disambiguates multi-goal
threads strictly by card or `goal #<id>`, and sends immediate + 24-hour DM reminders when a
goal waits for you. Verified Slack ↔ dashboard pairing via `users.lookupByEmail` lets you start
a goal in Slack, follow it from your terminal, and accept it on the dashboard (or the other way
round) whenever `users:read.email` is available. See [Goals in Slack](slack.md#goals-in-slack).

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
| **Sandbox** | Dedicated isolated sandbox per goal (built from the coworker's setup, removed after Accept or Stop); `SharedHome`/`SharedUser` sandboxes (`local`, `machine`, `rex`) keep single-placement | A dedicated isolated sandbox created for the goal, removed after Accept or Stop |
| **Afterwards** | Unpushed and dirty work is rescued, the goal sandbox is removed, and the permanent coworker stays unarchived | Unpushed and dirty work is rescued, the sandbox is removed, the temporary coworker is archived, and the goal's history stays readable |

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

## The swarm and shared board

Every goal on an isolated sandbox provider (`nitro`, `e2b`, `daytona`, or `docker`) — whether
ad hoc or started on a permanent coworker — gets its own dedicated sandbox placement
(`goal_placements`), built from the coworker's config, skills, and `setup.sh`. Multiple people
can run concurrent goals on the same permanent coworker side by side without contending on one
sandbox or interfering with the coworker's permanent sandbox:

- **Dedicated sandbox per `(goal, coworker)`:** When a goal starts on a permanent coworker
  using an isolated provider (or when a permanent collaborator joins a goal via
  `goal_add_member`), Tahoma allocates a dedicated placement keyed by `(goal_id, coworker)`
  with a DNS-safe `external_name` capped at 58 bytes so Nitro's `"-home"` PVC stays within 63
  bytes. The placement pins the provider, image, and sandbox concurrency at creation time so a
  mid-goal coworker revision or rename never disrupts an active goal. Because each goal gets
  its own sandbox, two concurrent goals on one coworker get independent sandbox concurrency
  slots instead of sharing `TAHOMA_PER_COWORKER`, while per-sandbox `max_runs` and human-turn
  priority still apply.
- **Read-only memory copy:** On first boot of a permanent coworker's goal sandbox, Tahoma
  seeds `$TAHOMA_HOME/memory` from the coworker's saved memory (`files`). Goal turns skip
  memory backup, `copyOut` on goal sandboxes copies only that goal's own conversation sessions
  without syncing memory, and `remember` is disabled (while `recall` remains available
  read-only). One goal can never overwrite coworker memory or inject invented rules into other
  conversations or goals.
- **Repeatable `setup.sh`, cgroup memory telemetry, and sandbox OOM detection:** Because
  `setup.sh` runs in every new goal sandbox, it must be idempotent and safe to run repeatedly;
  Tahoma logs `ensure_ms`, `bootstrap_ms`, and `ready_ms` when a new goal sandbox becomes
  ready. Resource samples read container-accurate cgroup v2 memory limits and OOM counters
  (`/sys/fs/cgroup/memory.{max,current,events}`), with cgroup v1
  (`/sys/fs/cgroup/memory/memory.{limit_in_bytes,usage_in_bytes,oom_control}`) and
  `/proc/meminfo` fallbacks, emitting `memory_total`, `memory_free`, `oom_kills`, and
  `oom_events`. Samples for goal sandboxes are stored separately in `goal_resource_samples`
  and `goal_placements.resource_sample` so concurrent goal sandboxes never overwrite each
  other's readings, pollute the permanent coworker's dashboard resource charts, or trigger
  disk or OOM alerts on the permanent coworker. Per-turn OOM detection snapshots cgroup
  `oom_kill` counters before and after each harness run (`oom_before` / `oom_after`) and
  combines corroborated kernel kills (and explicit container `OOMKilled` / out-of-memory error
  text) to classify failures as `coworker/sandbox/oom` — while bare `exit 137` without cgroup
  delta or OOM output is never misclassified as OOM. Permanent coworker OOM turns open a
  `coworker/sandbox/oom` problem (auto-resolving on the next successful turn), whereas
  dedicated goal placements and ad hoc coworkers record `runs.cause = 'coworker/sandbox/oom'`
  and `oom_kills` without opening permanent coworker problems.
- **Crash-safe goal sandbox cleanup:** On Accept, Stop, 7-day timeout, or deleting the
  coworker, Tahoma rescues unpushed and dirty commits from every goal placement and hands
  removal to the durable sandbox removal engine with retries — without archiving permanent
  coworkers. Stopping one goal removes only that goal's sandbox while sibling goals on the
  same coworker keep running uninterrupted.
- **`SharedHome` and `SharedUser` sandboxes (`local`, `machine`, `rex`):** Permanent coworkers
  running on `local`, `machine`, or `rex` keep single-placement behavior (no per-goal
  placement row is created, concurrent goals share the coworker's single sandbox with separate
  conversation worktrees under the coworker's concurrency limit, memory backup is still
  skipped on goal turns, and goal cleanup never removes the coworker's permanent sandbox).

- **Mixed harnesses and models:** Only the lead adds or removes members (`goal_add_member`,
  `goal_remove_member`). Each member has its own conversation, git worktree (checked for free
  disk space before creation), and complete validated harness configuration (`claude`, `codex`,
  `opencode`, or `acp` with an explicit command — never inheriting model, mode, or args from
  another harness). When a member turn ends (other than for a retry), Tahoma stops processes
  left behind by that turn without removing active member worktrees.
- **Joining another coworker:** Adding a member backed by another permanent coworker requires a
  manager to allow it in config (`goal_coworkers` on the source coworker, or
  `allow_ad_hoc_goal_join` for ad hoc goals), checks lab/tailnet owner entitlements, and always
  refuses `tahoma` and temporary, archived, or paused coworkers.
- **Task list:** The lead creates and updates tasks (`goal_create_task`, `goal_update_task`).
  Members claim approved tasks atomically (`goal_claim_task`) and mark them done
  (`goal_complete_task`), recording which owner message sequence they saw so stale results are
  flagged if the owner redirected the goal mid-flight. Tasks can carry check commands; the
  dashboard shows whether a task was **Tahoma checked** or **Agent reported**. Worker
  completions coalesce into a single wake for the lead once its current turn finishes, and
  Tahoma's sweep recovers any orphaned pending member wake across restarts.
- **Shared board and anti-loop rules:** Every goal has one append-only board
  (`goal_board_read`, `goal_board_post`) scanned for credentials on every post. In member
  prompts, board posts from other agents are fenced as `<board_posts trust="untrusted_agent_data">`:
  only the owner's request, owner messages, and assigned tasks direct an agent. Unread board
  watermarks advance only after a prompt is actually delivered into a turn launch (never when
  posting or adding a member), so concurrent updates from other agents are never skipped.
  Mentioning `@name`, `@role`, or (for the lead only) `@all` wakes sleeping members with at most
  one pending wake per member. Two code rules stop ping-pong loops:
  1. **Pairwise reply rule:** Between any pair of members, a mention wakes once (`asked`) and
     the reply wakes once (`replied`); further mentions between that pair post to the board
     without waking either agent until objective work occurs (a new git commit, a task state
     change, a CI check result, or an owner message/decision).
  2. **Zero-progress turn caps:** Per-member (3 turns) and per-goal (8 turns) caps on turns
     that produce no objective progress suppress peer wakes so an unproductive swarm goes quiet
     instead of looping.
- **Automatic verifier:** On repository goals, once two or more agents write code (by `coder`
  role or distinct committing members) and no verifier exists, Tahoma automatically adds an
  advisory verifier agent (configured with `TAHOMA_GOAL_VERIFIER_HARNESS` and
  `TAHOMA_GOAL_VERIFIER_MODEL`, defaulting to the lead's harness and model). The verifier
  reviews diffs and tests and reports findings to the lead; it is advisory and never blocks
  `goal_submit` or accepts a goal.

## Plan-first mode

For large or unclear goals, start the goal with **Plan first** enabled (`plan_first: true` in
`/mcp/goals` `start_goal`, coworker `start_goal`, or the **Plan first** checkbox on the
dashboard):

- **Read-only exploration (`planning`):** The goal starts in `planning` instead of `working`.
  Every swarm member runs in read-only harness mode (`plan` / `read-only` with permission
  prompts refused), with push tokens (`GITHUB_TOKEN`, `GH_TOKEN`, `SAGEOX_TOKEN`), cloud
  grants/tools (`aws_credentials`, `google_access_token`), non-LLM coworker secrets, and
  external MCP connections stripped and blocked server-side until the owner approves the plan.
  The lead explores read-only (and may add researcher members via `goal_add_member`, defaulting
  to the `researcher` role), creates tasks as `proposed` (`goal_create_task` does not wake
  assignees yet), and gathers every open question at once. While the goal is in its planning
  phase, `goal_claim_task`, `goal_complete_task`, `goal_submit`, approving tasks via
  `goal_update_task`, and automatic verifier addition are all refused in code.
- **Plan proposal (`goal_propose_plan`):** When ready, the lead calls `goal_propose_plan` with
  an approach summary, optional proposed checks, and all open questions. Tahoma snapshots the
  proposed tasks into an owner-only 7-day approval (`goal_plan`, fixed **Approve plan** and
  **Revise** buttons), pauses the active time clock (`waiting_since`), marks the goal waiting
  for the owner (in Overview **Needs a person**, the dashboard badge, and Slack DM reminders),
  and updates the live Slack card.
- **Edit and approve, or revise:** On the dashboard, the owner can keep or drop individual
  proposed tasks, edit a task's title, brief, or check command, edit required checks (with an
  explicit diff against current checks), answer open questions, and click **Approve plan** or
  **Revise** (or approve/revise one-click from Slack). Approving atomically verifies the
  snapshot has not changed (`409 Conflict` without spending if stale), moves kept tasks to
  `approved`, drops deselected and unreviewed proposed tasks, updates `goals.checks`, transitions
  `planning → working`, and wakes the same swarm with `<approved_plan>` and the owner's answers.
  Clicking **Revise** keeps the goal in `planning` with proposed tasks intact, resumes the
  active clock, and wakes the lead with the owner's feedback.
- **Limits and stalls during planning:** Active exploration counts toward `time_limit_secs`
  while exploring and pauses while waiting for plan approval (auto-stopping after 7 days
  waiting). If the lead hits a limit, stalls, or asks an access question during planning,
  answering returns the goal to `planning` — never bypassing plan approval into `working`.

## Fresh lead handover between milestones

On long multi-milestone goals, a lead's session context can grow noisy after finishing one major
milestone. Either the lead or the goal's owner can hand over to a **fresh lead session** while
keeping the goal's tasks, shared board, swarm members, and active-time budget intact:

- **Lead-initiated (`goal_handover`):** The lead calls `goal_handover` with a leak-scanned
  `milestone_summary`, `next_focus`, and optional 40-character `commit_sha` (defaulting to the
  lead's latest commit or the goal's current base commit). Like `goal_submit` and
  `goal_propose_plan`, `goal_handover` refuses stale handovers if the owner sent a newer
  message after the turn started.
- **Owner-initiated (`POST /api/goals/{id}/handover` / `handover_goal`):** Only the goal's
  owner can trigger a handover from the dashboard (**Hand over to fresh lead**) or `/mcp/goals`
  (`handover_goal`) with an optional `note`/`next_focus`. Owner text is credential-masked, and
  any queued or running turns on the superseded lead conversation are cancelled automatically.
- **Atomic transition and worktree continuity:** Handover is allowed **only while the goal is
  `working`** (`409 Conflict` in `planning`, `checking`, `ready`, `needs_person`, or terminal
  states so open approvals and in-flight CI checks are never orphaned). In one transaction,
  Tahoma creates a new `goal` conversation with an empty `session_id`, increments
  `lead_generation`, pins `handover_sha` so the fresh lead's new worktree starts from the
  completed milestone commit, moves the status card from the old lead conversation to the new
  one (zero duplicate cards on Overview), records the handover in `goal_handovers` and
  `goal_messages`, posts a system note on the shared board for sibling swarm members, and
  enqueues the fresh lead's first turn with a fenced `<lead_handover generation="N">` block
  alongside `<owner_request>`, `<approved_plan>`, open tasks, and recent board posts.
- **Anti-loop and privacy guards:** Goals cap total handovers at 20 (`maxGoalHandovers`), and
  lead-initiated handovers refuse back-to-back handovers when the current lead generation has
  made no finished-turn, task, or commit progress since the previous handover. Under
  `TAHOMA_SCOPE_CONVERSATIONS=true`, both current and historical lead conversations inherit the
  goal's `source_conversation` visibility.

## Multi-sandbox placements (push-safety opt-in)

By default (`multi_sandbox: false`), every member of a goal running on the same coworker shares
a single sandbox placement (`p0`), so repositories that disallow pushing or trigger deploy
automation on branch pushes never get unexpected multi-branch coordination. When starting a
repository goal from the dashboard (**Multi-sandbox** checkbox), `POST /api/goals`, `/mcp/goals`
`start_goal`, or `goal_start_subgoal`, you can opt in with `multi_sandbox: true`:

- **Bounded per-goal slots (`TAHOMA_GOAL_MAX_SANDBOXES_PER_GOAL`):** Caps active isolated
  sandboxes per `(goal, coworker)` at `2` by default (clamped to `1`–`4`). Non-isolated
  providers (`SharedHome` / `SharedUser` / `HostLocal`, such as `local`, `machine`, and `rex`)
  always remain single-placement.
- **Explicit request and automatic overflow:** On a `multi_sandbox: true` repository goal, the
  lead can pass `new_sandbox: true` to `goal_add_member` to allocate a fresh slot (`p1`, `p2`,
  …). Even without `new_sandbox: true`, Tahoma automatically overflows a new member onto a fresh
  slot when every existing placement for `(goal, coworker)` has experienced a cgroup OOM kill
  (`oom_kills > 0`), reached `>= 85%` memory usage, or reached its sandbox concurrency limit —
  otherwise reusing the least-loaded healthy slot (preferring `p0`).
- **Parallel concurrency and branch coordination:** `Store.Claim` tracks sandbox concurrency per
  `(coworker, goal_id, placement_index)`, so multiple slots execute turns in parallel without
  starving one another (still bounded overall by `TAHOMA_GOAL_MAX_CONCURRENT_AGENTS`). Member
  prompts include each member's slot (`p0`, `p1`, …) and dedicated branch prefix
  `tahoma/goal-<id>/<member>-p<idx>` so sandboxes coordinate via `git push`/`fetch` instead of
  clobbering a shared branch.
- **Disjoint names, telemetry, and crash-safe cleanup:** Slot `p0` preserves the existing
  sandbox name format byte-for-byte; slots `p1+` embed `-p<idx>` within the 58-byte DNS limit.
  Resource samples (`goal_resource_samples` for slot `p0`, `goal_slot_resource_samples` for
  overflow slots `p1+`) and rescue branches (`refs/heads/tahoma/goal-<id>/p<idx>/…`) are
  isolated per slot, and both goal cleanup and coworker deletion rescue and remove every slot
  cleanly.

## Nested sub-goals

While a top-level goal (`nesting_depth = 0`) is in `working`, its `@lead` can decompose large
workstreams into independent child goals with `goal_start_subgoal` and inspect them with
`goal_list_subgoals` (both lead-only tools, refused for workers/verifiers and outside
`working`):

- **Anti-recursion and quotas:** Sub-goals are capped at depth `1` (a sub-goal cannot spawn
  grandchild sub-goals) and at `8` sub-goals per parent goal, and count toward the owner's
  `TAHOMA_GOALS_MAX_OPEN_PER_USER` and `TAHOMA_GOALS_MAX_PER_HOUR_PER_USER` quotas. All inputs
  are leak-scanned fail-closed.
- **Scoping and anti-escalation:** Sub-goals inherit the parent's owner, `auth_mode`, and
  `source_conversation` (preserving `TAHOMA_SCOPE_CONVERSATIONS`), and default `repo` and
  `base_ref` from the parent when omitted. An ad hoc parent can **only** start ad hoc sub-goals;
  a permanent coworker parent may target itself, an allowed collaborator listed in its
  `goal_coworkers` config (subject to lab/tailnet owner entitlements), or an isolated ad hoc
  sub-goal — refusing the root `tahoma` coworker and any unapproved coworker. Sub-goals
  cannot add swarm members from other coworkers (delegate cross-coworker work from the root
  goal), and collaborator permissions are revalidated on every turn and wake. Sub-goal
  prompts keep the parent's human-written `<owner_request>` separate from the parent lead's
  fenced `<parent_lead_request untrusted_agent_data="true">` delegation.
- **Lifecycle coordination and owner control:** When a child sub-goal reaches `ready`,
  `accepted`, `stopped`, or `needs_person`, Tahoma posts a sanitized summary on the parent's
  shared board and wakes the parent `@lead` only if the parent is still `working`. Parent
  `goal_submit` is refused while any child sub-goal is still actively executing (`planning`,
  `working`, `checking`, or `needs_person`); children in `ready`, `accepted`, or `stopped` do
  not block submission. Stopping a parent goal cascades stop to all still-open child sub-goals.
  The human owner retains final control — a parent lead can never self-accept a sub-goal.

## Approvals vs messages

When the lead proposes a plan (`goal_propose_plan`), needs an owner decision
(`goal_ask_owner`), or submits finished work for review, Tahoma creates an approval tied
strictly to the **goal's owner** with fixed button labels:

- **Plan proposal (`goal_plan`):** **Approve plan** and **Revise** (optional task toggles,
  task/check edits, question answers, and notes on the dashboard)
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

## Evaluation and benchmarking

Tahoma includes a self-contained 10-task swarm benchmark harness (`internal/tahoma/goal_eval_types.go`,
`internal/tahoma/goal_eval_test.go`, and `internal/tahoma/goal_eval_offline_test.go`) to measure
when swarms help, when a single agent is faster, and how often a swarm finishes cleanly without
needing extra messages from its owner.

### Benchmark matrix

- **10 real software engineering tasks** seeded into temporary local bare Git repositories (zero
  external network dependencies):
  - **5 splittable tasks** (`splittable`): multi-package HTTP endpoints + CLI flags + docs,
    three decoupled utility packages + tests, three independent `Formatter` implementations
    (JSON/CSV/Markdown), independent config/validator/redacted-display modules, and a parallel
    migration validator + SQL linter + rules reference table.
  - **5 non-splittable tasks** (`non_splittable`): single-file mutex/race bug fix, tightly coupled
    state-machine transition invariant fix, single-file recursive-descent parser edge case,
    single-function largest-remainder allocation fix, and a shared error-wrapping helper regression.
- **3 execution modes per task** (30 runs total): `single_agent` (lead alone),
  `swarm_single_model` (lead + workers on one harness/model), and `swarm_mixed_model` (lead +
  workers across mixed harnesses/models).
- **Real `/mcp/goals` handover on every run:** Every run mints a personal `tat_` access token,
  starts through `/mcp/goals` (`start_goal` with `request_id` and `goal_status`), verifies pushed
  commits by SHA with `go test`, and concludes through dashboard approvals (**Accept** / **Send back**).

### Running offline (CI / deterministic)

Run the full 30-run offline benchmark (scripted harness profiles + real Git worktrees + real
commit-SHA `go test` checks) and scorecard unit tests with zero external API keys:

```bash
# Offline 10-task × 3-mode benchmark (also runs in .github/workflows/eval.yml)
go test -tags eval -race -count=1 -v -run '^TestEvalGoalBenchmarkOffline$' ./internal/tahoma

# Optional: persist JSONL and companion Markdown scorecard
TAHOMA_GOAL_EVAL_OUT=/tmp/goal-eval-scorecard.jsonl \
  go test -tags eval -race -count=1 -v -run '^TestEvalGoalBenchmarkOffline$' ./internal/tahoma

# Catalog, rubric, scorecard unit tests + complete 18-scenario matrix
go test -race -count=1 -run 'TestGoalEval|TestGoalIssue146' ./internal/tahoma/
```

### Running live against configured harnesses

`TestGoalBenchmarkLive` runs the same 10 tasks × 3 modes against live configured harnesses
(skipped unless `TAHOMA_GOAL_EVAL_LIVE=1`):

```bash
TAHOMA_GOAL_EVAL_LIVE=1 \
TAHOMA_GOAL_EVAL_OUT=/tmp/goal-eval-live.jsonl \
TAHOMA_GOAL_EVAL_SINGLE_HARNESS=claude \
TAHOMA_GOAL_EVAL_MIXED_LEAD_HARNESS=claude \
TAHOMA_GOAL_EVAL_MIXED_WORKER_HARNESS=codex \
  go test -tags eval -count=1 -timeout 120m -v -run '^TestGoalBenchmarkLive$' ./internal/tahoma
```

- **Sandbox isolation by default:** Live runs use the real isolated `docker` sandbox provider
  (`sandbox.Docker`, built with `just sandbox-image`) and never alias host execution as `docker`.
  Live commit-SHA `go test` grading also runs inside a disposable, network-disabled, read-only
  Docker container (`--network=none --read-only`, configured via `TAHOMA_GOAL_EVAL_GRADE_IMAGE`,
  default `golang:1.26`) with strict per-grade timeouts and seeded `*_test.go` integrity checks
  so agent commits cannot weaken grading tests or execute arbitrary code on the host. If Docker
  is unavailable, live runs skip cleanly unless `TAHOMA_GOAL_EVAL_LIVE_UNSAFE_HOST=1` is
  explicitly set to opt into the `local` host provider and host grading inside a disposable VM
  or container.
- **Minimal commit-verification environment:** Offline fixture grading (and explicit
  `TAHOMA_GOAL_EVAL_LIVE_UNSAFE_HOST=1` runs) execute `go test` in an isolated temp directory
  with a bounded timeout, process-group reaping, seeded `*_test.go` integrity enforcement, and
  a minimal allow-listed environment (`PATH`, fresh `HOME`/`TMPDIR`, Go cache/toolchain paths,
  `GOPROXY=off`, `GOSUMDB=off`, `GOTOOLCHAIN=local`) so host secrets, SSH agents, and cloud
  credentials are never forwarded into agent-authored code.

Optional filters for targeted live runs: `TAHOMA_GOAL_EVAL_TASKS` (comma-separated task IDs),
`TAHOMA_GOAL_EVAL_MODES` (`single_agent,swarm_single_model,swarm_mixed_model`),
`TAHOMA_GOAL_EVAL_GRADE_IMAGE` (Docker image for live commit grading, default `golang:1.26`),
`TAHOMA_GOAL_EVAL_SINGLE_MODEL`, `TAHOMA_GOAL_EVAL_MIXED_LEAD_MODEL`,
`TAHOMA_GOAL_EVAL_MIXED_WORKER_MODEL`, and `TAHOMA_GOAL_EVAL_TIMEOUT` (default `15m` per run).

### Reading the scorecard

Each run writes one JSON object per line to `TAHOMA_GOAL_EVAL_OUT` (`GoalEvalRunResult`) and a
companion Markdown report (`<output>.md`) produced by `SummarizeGoalEval` and
`RenderGoalEvalMarkdown`:

- **Main measure (`AcceptedWithoutHumanMessageRate`):** Share of goals accepted with zero owner
  messages after start. Always read it alongside `AcceptedCount`, `RejectedCount`, and
  `ReworkedCount` (owner send-backs plus failed CI check retries) so a swarm that stays silent
  and submits broken work cannot score well.
- **Category × Mode table:** Compares `(splittable vs non_splittable)` across `single_agent`,
  `swarm_single_model`, and `swarm_mixed_model` on acceptance rate, mean active seconds (explicitly
  labeled `simulated (offline)` when produced by the virtual-clock offline benchmark), real
  `Measured Wall (ms)`, total turns, `NoProgressTurns` (turns producing no new commit or task
  progress, tracked per turn), and `RepeatedWorkEvents` (duplicate task claims or overlapping
  file edits across members; rendered as `n/a` when `RepeatedWorkMeasured` is `false` because
  member-level commit or claim telemetry was unavailable in a live run).
- **Question Review Audit:** Reviews every question put to the owner against Tahoma's four rules
  for asking a person (scope/check changes, missing access, irreversible/external actions, or
  reached limits) and flags internal technical or stylistic questions as unnecessary.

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

## Current release (Steps 1–7)

- **Shipped across Steps 1–7:**
  - Unified goal commands and crash-safe Postgres loop (works under both `postgres` and
    `temporal` schedulers across multiple Tahoma processes)
  - Commit-SHA GitHub Actions check evaluation with explicit `Not checked` handling
  - Coding-agent MCP server (`/mcp/goals`) with `tat_` personal access tokens
  - Dashboard Goals list, Goal detail page, 7-day owner approvals, **Needs a person**
    integration, waiting badge, and **Settings → Access tokens**
  - Ad hoc goals without naming a coworker in a dedicated isolated sandbox (`nitro`, `e2b`,
    `daytona`, or `docker`) with strict `TAHOMA_GOAL_ADHOC_*` credential isolation, route
    guards, and lease-fenced crash-safe unpushed-work rescue & sandbox cleanup on Accept/Stop
  - Multi-agent swarms with mixed harnesses/models, task list, append-only shared board,
    2-layer anti-loop controls, coalesced & restart-recoverable wakes, automatic advisory
    verifier, and Swarm/Board dashboard subtabs
  - Per-goal coworker sandboxes (`goal_placements`) with read-only memory snapshots,
    independent per-sandbox concurrency, isolated `goal_resource_samples` telemetry,
    permanent-sandbox non-interference, and crash-safe sandbox rescue & removal without
    archiving permanent coworkers
  - Slack integration: coworker and `@tahoma` `start_goal` (with confirmation button when
    ambiguous and verbatim objective capture), single-message live progress cards updated in
    place via `chat.update`, strict multi-goal thread Stop/reply disambiguation, immediate +
    24-hour waiting DM reminders with action buttons, and verified Slack ↔ dashboard identity
    pairing via `users.lookupByEmail` with graceful degradation when `users:read.email` is absent
  - Plan-first mode (`plan_first: true`): optional `planning` state where the swarm explores
    read-only, creates `proposed` tasks, proposes approach, checks, and open questions at once
    (`goal_propose_plan`), pauses active time while waiting for owner approval (`goal_plan`),
    supports task toggles/edits, check edits, and answers on the dashboard or one-click
    Approve/Revise in Slack, and atomically transitions `planning → working` for the same swarm
  - Sandbox OOM detection & cgroup memory telemetry (Step 7a): container-accurate cgroup v2/v1
    `memory_total`/`memory_free`/`oom_kills`/`oom_events` telemetry, per-turn cgroup
    `oom_kill` delta corroboration (`oom_before`/`oom_after`), `OOMKilled` container status
    surfacing, and `coworker/sandbox/oom` cause classification isolated from bare `exit 137`
  - Fresh lead handover between milestones (Step 7b — `goal_handover`, `handover_goal`, and
    `POST /api/goals/{id}/handover`): atomic transition to a fresh lead conversation and
    commit-pinned worktree with fenced `<lead_handover>` context, anti-loop guards, historical
    conversation scoping, and milestone handover history in the dashboard
  - Multi-sandbox placements and nested sub-goals (Step 7c): opt-in `multi_sandbox: true`
    per-goal sandboxes (`TAHOMA_GOAL_MAX_SANDBOXES_PER_GOAL`, explicit `new_sandbox: true` or
    automatic overflow on OOM / `>= 85%` memory / concurrency cap, per-placement `Store.Claim`
    parallelism, disjoint rescue & cleanup) and lead-only depth-1 nested sub-goals
    (`goal_start_subgoal`, `goal_list_subgoals`) with anti-escalation, owner quotas, child →
    parent board summaries & working-only wake, parent `goal_submit` guard, and cascade stop
  - Live terminal push updates (Step 7d): MCP resource reads and subscriptions (`tahoma://goals/{id}`
    and `tahoma://goals`) with stateful Streamable HTTP SSE push (`notifications/resources/updated`)
    alongside legacy stateless JSON-RPC POSTs, the `goal_events` long-poll tool (`0..25s`),
    `GET /api/goals/events` authenticated SSE (`Bearer tat_…` or dashboard session, cursor
    replay via `?since=` / `Last-Event-ID`), and multi-process Postgres `LISTEN/NOTIFY`
    propagation with per-event token and conversation-scope re-verification
  - Swarm benchmark evaluation & complete #146 test matrix (Step 7e): 10 self-contained
    software engineering tasks (5 splittable, 5 non-splittable) across 3 execution modes
    (`single_agent`, `swarm_single_model`, `swarm_mixed_model`) started through `/mcp/goals`,
    deterministic offline CI runner (`TestEvalGoalBenchmarkOffline`), live runner
    (`TestGoalBenchmarkLive`), JSONL + Markdown scorecard (`AcceptedWithoutHumanMessageRate`,
    reworked/rejected counts, no-progress turns, repeated work, and question review rubric),
    and explicit 18-scenario `#146` test matrix
