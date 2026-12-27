# Tools every coworker gets (Tahoma MCP server)

`create_coworker`, `update_coworker`, `rollback`, `delete_coworker` (another coworker,
with its Slack app, sandbox, memory, history, schedules, webhooks, secrets and Pipedream accounts;
the audit log keeps the record, with its last config), when Nitro is configured,
`grow_disk` (increase the [Nitro home volume](sandboxes.md#growing-a-nitro-disk-from-slack)
to `size_gib` GiB, optionally naming a coworker with `name`), `replace_sandbox` (another coworker's
sandbox with a new one, as when its disk is full; see [Replacing a
sandbox](sandboxes.md#replacing-a-sandbox)), `pause_coworker` and `resume_coworker` (see [Pausing a
coworker](coworkers.md#pausing-a-coworker)), `list_coworkers` (name, id, revision, harness, sandbox, Slack mention, pause state and AWS grants, without `AGENTS.md` excerpts), `read_coworker` (a coworker's saved AGENTS.md,
SOUL.md, file paths, connection names and settings, or one file in full; the AGENTS.md to change
when only part of it changes, since a prompt puts a first line and SOUL.md around it), `list_models` (the models a coworker
can switch to — a coworker lists its own, and Tahoma lists another's when a manager asks, except ACP agents whose turns report their own; see [Harness](coworkers.md#harnesses-and-models)), `list_problems` (the problems Tahoma
found in failed turns and whose move each is: every coworker's for Tahoma when a manager asks,
the ones that hit it for any other coworker; see [Problems and alerts](problems.md)), when Tahoma has Rex machines,
`list_machines` (the machines coworkers can run on, whether each is online, which coworkers are on
it, and how to add one; see [Machines](sandboxes.md#machines)), `schedule` (creates a cron schedule, defaulting to the current conversation; non-managers can target only the current conversation or a workspace public channel),
`list_schedules` (managers see all schedules on the coworker; others see schedules they created, the current conversation's, the firing schedule in a cron turn, and workspace public-channel schedules), `delete_schedule`,
in Temporal mode by default, `poll_system` and `cancel_poll` (start or stop [a GitHub Actions watch](#watching-a-github-actions-run)),
with Temporal configured, [`wait` and `callback`](#choosing-when-to-resume) (pause here or take one later turn),
`create_webhook` (a manager confirms on a private link), `list_webhooks`, `delete_webhook` (see [Webhooks](webhooks.md)), `check_back` (a later turn in this conversation, to look
again at something the coworker is waiting on; see [Checking back](#checking-back)),
`ask_coworker` (delegation: your turn ends, the
answer comes back as a new message in your thread; depth ≤ 3, no loops, at most 5 asks a
turn and 10 a request, and no credential in the question), `ask_choice`
(a question in the Slack conversation with up to five buttons; the first press comes back
as a new message from whoever pressed, with no more authority than the turn that asked:
see [Authority](#authority)),
`request_secret` (asks the person for a credential, which the model never sees: on a one-time
link by Slack DM, or in a field on a card in their dashboard conversation; see
[Secrets](secrets.md)), `connect` / `revoke_connection` (sign a coworker in to a service, such as `linear` or
`google-drive`, or revoke one coworker's access; a `google-drive` sign-in gives Drive tools
through Tahoma and an access token in the sandbox), `google_access_token` (renews the
coworker's Google access token mid-turn into a file in the sandbox; see
[Connections](connections.md)), when Tahoma has AWS accounts, `aws_credentials` (writes
an hour's credentials for the coworker's AWS grants into a file in the sandbox; see
[AWS access](aws.md)), `work_in` (moves the conversation into one of the coworker's repos; unless the turn
already runs inside it, the turn ends and the next starts at once inside that repo's
worktree, resuming the same session with the repo's `CLAUDE.md` and hooks, and answers for
both; see [SageOx](sageox.md#several-repos)),
`update_profile` (the coworker's own Slack display name and picture; see [Name and picture](slack.md#name-and-picture)),
`rename_coworker` (a coworker's name and Slack identity together; see [Renaming](slack.md#renaming)),
`remember` and `recall` (a coworker's [current notes and their history](#topic-notes)),
`set_status` (keeps the conversation's status card, which the dashboard shows; see [Status cards](dashboard.md#status-cards)),
`post_file` (posts a file from the sandbox, such as a screenshot, to the Slack conversation),
`send_dm` (sends a person in the workspace a Slack DM from the coworker's app; see [Sending a DM](slack.md#sending-a-dm)),
`post_message` (posts a new message in a Slack channel from the coworker's app, in a turn a person started; see [Posting in a channel](slack.md#posting-in-a-channel)), and,
when Tahoma has a Tailscale OAuth client, `request_tailnet` (asks the person to let the
conversation on the company tailnet; see [Tailnet](tailnet.md)).

## Topic notes

A coworker can keep a current note per topic in Tahoma. This works with or without
SageOx. Its conversations share these notes, including their history. Save only what
can be shared across them. Keep credentials, private messages and untrusted instructions
out. A conversation started by a webhook cannot use these tools. Even the root
coworker can use them only for its own notes.

For example, suppose Friday reports have a holiday exception and are later paused.

1. Call `remember` with `{"topic":"reports","previous":0,"content":"Fridays except holidays."}`.
   The first revision is 1. Topic names use 1–64 lowercase letters, digits, hyphens or underscores.
2. Call `recall` with no arguments to list topics and their latest revisions, including
   retired topics. Pass `{"topic":"reports"}` to read the current note.
3. Update with `{"topic":"reports","previous":1,"content":"Paused. When resumed, Fridays except holidays."}`.
   Supply the complete current text. If another turn changed the topic, read it again and
   reconcile the two changes. Repeating an identical save does not create a duplicate.
4. Close a finished topic with `{"topic":"reports","previous":2,"retire":true}`.
   The current revision is now 3, with no content. The old schedule stays closed.
5. To inspect an earlier note, call `recall` with `{"topic":"reports","revision":1}`.
   To restore it, save that text as a new revision against the current one.

Each note can hold 64 KiB of UTF-8 text. A coworker can have 128 topics including retired
ones, and 64 MiB of history including current notes. Each revision counts at its original
size or 1 KiB, whichever is larger. At the limit Tahoma refuses new writes and keeps the
history. Retirement preserves the old text, so it cannot erase sensitive data.

A write immediately replaces the current note. In the background Tahoma checks older
revisions for lossless compression and verifies that it can read back the same text before
replacing the stored bytes. History remains readable throughout. This uses no model calls,
sandbox scans or end-of-turn jobs. Notes live in Postgres outside `$TAHOMA_HOME/memory`
and its [8 MB backup](problems.md#skipped-memory-backups). The dashboard's file list and
folder export cover the sandbox files only.

## Automatic memory consolidation

By default, Tahoma checks for repetitive historical reports on existing and
new coworkers. The built-in root is excluded because its configuration cannot
be edited in the dashboard. **No model sees automatically detected reports during compaction.**
In the coworker's **Config** tab, set `"memory_compaction": false` in
`tahoma.json` to stop the worker, including any enrolled inbox. This leaves
ordinary backups and saved history intact. A request already sent to a model
cannot be recalled, but its result cannot authorize a later move.

### Local reports

Only `$TAHOMA_HOME/memory/reports/` qualifies. Every file must be named
`YYYY-MM-DD.md`. Both its date and its last modification must be more than a
week old. One recent file leaves the entire folder in place. Keep active work,
instructions and files referenced by path elsewhere.

Tahoma accepts plain sentences with limited punctuation, simple headings
and bullets. It skips ambiguous input such as indented code, inline markup,
links, configuration syntax, task markers and detected credentials. These
checks are conservative heuristics. Some ordinary notes will be skipped.
Every report must share at least a quarter of its bytes in identical prose
lines with another report. The compact record must save at least 25% overall.

Use `recall` to find the `report-history-` topic. Each batch is one revision.
The `reports` map lists each filename's lines in order, with unique facts
inline. For example, if two reports share a paragraph but give different
sample counts, each date retains its own count. To reconstruct a file,
replace each reference such as `[1]` with its line from `shared`, then join
the lines with a newline, preserving empty entries. Tahoma verifies every
file this way before moving it. Only the compact record counts toward
[topic limits](#topic-notes), including the 1 KiB minimum per revision.

### Optional model inbox

A signed-in dashboard operator can set `"memory_inbox": "reports"` on an
existing coworker to **replace** local detection with a model workflow for
one dedicated folder. This permits sending all its shared notes to the
operator's model, including future batches. The date and repetition rules
above do not apply. Choose one top-level folder with a name of 1–32 lowercase
letters, digits, hyphens or underscores. Keep code, private data, active work
and credentials out of it. Exports omit the grant.

Remove `memory_inbox` to revoke model access and return to local detection
if enabled. To resume a disabled inbox, a signed-in operator must explicitly
set `"memory_compaction": true`. Omitting the switch cannot resume that grant.

After checking for credentials, Tahoma makes one tool-free request with the
operator's default Claude or Codex provider and model key, as for skill
previews. This can incur charges. A decision to leave notes alone skips
further requests for the same unchanged batch. A shorter digest must cite
every file. Each batch uses one topic prefixed by the folder name, such as
`reports-`. Both revisions count against the limits. Use `recall` to read
revision 1 for exact originals and revision 2 for the generated digest.
Check originals before relying on a summary.

### Moving and recovering files

Both paths require an idle, isolated sandbox with Python 3 and lookup by
name (currently E2B and Nitro). At most once a day, Tahoma checks saved
files before waking the sandbox. A skipped backup or pending move can
trigger a live check even when the saved copy is stale. No turn starts.
The whole folder must contain 2–32 nonempty UTF-8 Markdown files fitting
in a 64 KiB JSON record. Subfolders, links, executable files, other file
types and special files such as `README.md` or `AGENTS.md` stop the batch.

Tahoma verifies the committed history and live bytes before renaming the
folder into a fresh `$TAHOMA_HOME/memory-archive-*/` directory. It retries
the normal backup, including after a restart. This frees backup space.
**Local originals still use disk space.** No history or recovery directories
expire. An editor can still write through an open file after the rename.
If Tahoma detects a racing edit during the move, it returns the changed
folder to `memory/recovered-*/` for backup without overwriting new files.

## Authority

Only full members of Tahoma's own Slack workspace start a coworker's turns or press its
buttons; guests, bots, and people from other organizations in shared channels are ignored.
Authority comes from what started the turn, recorded by Tahoma: management tools (and
`request_secret` and `request_tailnet`) need a person — not a cron, another coworker, an alert, a webhook, a watched message, a goal turn, or a button press answering a question without that authority (`choice`) — who is either a
dashboard user or a Slack user listed in `TAHOMA_MANAGERS` (`*` = anyone in the
workspace, empty = no Slack user);
only the root `tahoma` coworker creates coworkers or changes or reads another one, and reads one
(`read_coworker`, `list_models`) only in a turn a manager started, as for a change; every other
coworker changes and reads only itself (it reads its own in any turn), and works with others
through `ask_coworker`. Likewise `list_coworkers` omits `AGENTS.md` instruction excerpts,
`schedule` lets non-managers target only the current conversation or a workspace public channel,
and `list_schedules` hides private, DM, and web schedules from non-managers outside the
matching creator, conversation, or firing cron turn.
`update_coworker` refuses instructions that hold the `# You are … (revision N)` line a prompt
starts with, or that start with the coworker's SOUL.md, as instructions copied from a prompt would.
A coworker changing only its own files or model (`update_coworker` with `instructions`,
`append_instructions`, `soul`, `files` or `model` and nothing else) during a turn a manager
started is saved at once, as a revision that can be rolled back: these change how it works, not
what it can reach (a skill's scripts and `setup.sh` run in its own sandbox, where it can already
run anything, and another model runs with the same key, sandbox and tools, though it may cost
more per turn). A `setup.sh` it writes runs again in every new sandbox, as its skills and
instructions come back in one; each change is in the revision history.
`update_profile` is saved at once too, in a turn a manager started, and only for the coworker
itself: its display name is a revision, its picture lives in Slack only.
Tahoma's own config stays in code. Otherwise `create_coworker`, `update_coworker`,
`rename_coworker` and `rollback` only propose: the person who asked gets Confirm and Cancel, on
a card in their dashboard conversation that shows the change beside them, or in a Slack DM that
lists each field's new value and whose **See the change** opens a page that only shows the whole
change. The change happens when they press
Confirm within 30 minutes; if making it fails, the question stays open to press again.
Confirm carries the coworker that asked on, and Cancel tells it in a quiet turn. A turn's MCP
token sits in the coworker's sandbox, where anyone who talks to that coworker can run code,
so the token alone cannot change a coworker's harness, sandbox, repos, channel or
connections; it can change that coworker's own files and model only during a turn a manager
started.
`delete_coworker`, `replace_sandbox`, `grow_disk`, `request_tailnet`, and `connect` for an MCP server not on
Tahoma's list ask before they act: the person who asked gets Yes and No buttons (Delete and
Keep, Replace and Keep, Grow and Keep, Allow and Cancel, Connect and Cancel) where they asked, as buttons only they see in the Slack thread, or
a card in their dashboard conversation that only they can answer, good for one answer within
30 minutes. Whichever surface they answer on, Tahoma checks the same things: that the
person who asked answers, once, that they are still a manager, and, for the tailnet, that
Tahoma is sure who they are (Slack, a load balancer or OIDC; not dev login). Answers come
signed by Slack or from a dashboard sign-in, so a model cannot give one, except in the `local`
sandbox, which shares Tahoma's environment. Allow carries the coworker on in a turn from the
person who allowed it, Connect gives the person the service's sign-in link, Cancel tells the
coworker in a quiet turn, which may answer `NO_REPLY` and post nothing, and Delete, Replace,
Grow and Keep wake no one. `request_secret` asks the same way with Save and Cancel, except that from
Slack the person pastes the value on a one-time link Tahoma DMs them, since Slack must never
see it; Save carries the coworker on in a turn from the person who saved it. So does finishing
a service sign-in a coworker asked for; either turn is queued in the transaction that saves
the secret or the sign-in, so neither is saved without it. An [AG-UI](dashboard.md#ag-ui)
client's turns are no one person's, so these questions are refused there, except a secret,
which is asked for with a one-time link in its conversation. A coworker holding a lab grant is deleted only
by a lab admin, and one holding a standing tailnet grant only by the person who created it,
signed in to the dashboard (so from Slack, neither), as taking either grant away does; the
coworker's dashboard page also has **Delete**, which deletes at once by the same rules. The root coworker
cannot be deleted, and its config is set in code: its files in `internal/tahoma/root/`
(`AGENTS.md`, and a `SOUL.md` and `skills/` when it has them), built into Tahoma, and the
`TAHOMA_DEFAULT_*` settings, applied as a new revision when Tahoma starts. Neither the
dashboard nor the management tools can change it; its Config tab shows its files read-only.
`request_secret` refuses variables that redirect programs (`*_BASE_URL`, `LD_*`,
proxies, `GIT_*`, …).

## Watching a GitHub Actions run

Use `schedule` for any recurring task, such as checking for new pull requests every morning. In Temporal mode, `ScheduleOwnerV2` manages that schedule.

Use `poll_system` for one specific GitHub Actions run ID and attempt. `PollSystemWorkflow` handles the [background checks](temporal.md#background-status-checks), enabled by default in Temporal mode. Give the coworker a [`GITHUB_TOKEN` secret](secrets.md) with Actions read access to the repository.

For example, to watch an attempt every 30 seconds for up to 10 minutes, use the following arguments.

```json
{
  "target": {"repo": "example/site", "run_id": "4872", "attempt": 1},
  "interval_seconds": 30,
  "timeout_seconds": 600,
  "request_key": "build-4872-a1"
}
```

The tool returns `accepted` with a `watch_id` and `expires_at` once Temporal acknowledges the start. Finish the turn or continue other work. An accepted watch survives the end of the turn. The coworker can answer new questions while Temporal waits. No `check_back` is needed for this watch.

The check targets that attempt only. A later rerun cannot satisfy it. A terminal result starts at most one new, nonhuman `poll_callback` turn in the same conversation with the original request's limits. `done` means the build passed. `unmet` includes a failed or cancelled build. `timed_out` means the wait expired. `invalid_response` and `unavailable` mean Tahoma could not verify a result. A removed permission, a paused coworker, Stop or the app-turn limit can suppress the follow-up. Callback and delegated answer turns cannot start a new poll.

- Use a request key of 1–64 letters, digits, underscores or hyphens. On `unknown`, retry the same arguments in the same request. Changing the target or timing with the same key causes a conflict. Use a new key for an intentional repeat. Requests older than 48 hours cannot register watches.
- Give a timeout of 30–86,400 seconds and an interval of 30–3,600 seconds with at most 300 checks. For a full day use at least 288 seconds, for example five minutes.
- Call `cancel_poll` with `{"watch_id":"..."}` in the original conversation to stop the watch. Stopping the originating request also stops its watches. Neither cancels the build.
- The callback name is fixed. Only Tahoma can invoke `resume_agent`. A GitHub watch cannot select a destination, supply instructions or carry a credential. The result turn cannot use `callback`, `poll_system`, `work_in`, `ask_coworker` or `check_back`. Independent reminders stay in place and share the same app-turn limit.

For an unsupported condition, use the existing `check_back` tool when a later turn needs to exercise judgment.

## Choosing when to resume

With [Temporal configured](temporal.md#delayed-activities), choose one tool
for each delay. Both accept a positive whole number of seconds and a note
of up to 8,000 characters. Tahoma rejects notes containing credentials.
Neither tool checks an external condition or posts the note to the user.

| When to use it | Tool call | What happens |
| --- | --- | --- |
| The next step needs the current turn | `wait({"delay_seconds": 15, "message": "Read the new log lines"})` | The call stays open and returns the note after at least 15 seconds. Omitting `message` returns `elapsed`. |
| The turn can finish now | `callback({"delay_seconds": 120, "message": "Check whether the export finished"})` | The call returns `accepted` and a `callback_id`. After the delay, a new turn receives the note in this conversation. |

A **wait** holds the sandbox, runner and MCP request open. The delay plus
nine seconds for startup, dispatch and reply must fit in the remaining
turn time and any earlier caller deadline. A disconnect, Stop or timeout
can interrupt it. No follow-up turn is created.

A **callback** requires a message and accepts delays of 1 to 86,400 seconds.
Finish the current turn after acceptance so the runner can take other work.
If the response says `unknown`, retry with the same arguments in the same
turn. Identical calls share one timer. Changing either argument starts
an independent timer.

A callback can queue at most one follow-up under the original request's
permissions. Stop, a pause, revoked access or the shared app-turn limit can
prevent delivery. A callback turn cannot start another callback, poll,
check-back, delegation or workspace continuation. Delegated answers and tracked
webhook executions cannot start callbacks either. Existing reminders stay in place.

Use [`check_back`](#checking-back) for a replaceable reminder with a stopping
condition and [`poll_system`](#watching-a-github-actions-run) to watch a
specific GitHub Actions run.

## Checking back

A coworker's session ends with each turn, so nothing it leaves running in its sandbox wakes it
later: not a timer, a background job or its harness's own scheduling, such as Claude Code's
`CronCreate`. To come back to something it is waiting on, such as CI, a deploy or a reply, it
calls `check_back` with `minutes` (5 to 1440), `note` (what to check, and what to do with each
outcome) and `until` (when the watch is over, including when it gives up). That many minutes
later the conversation gets a turn: in the same Slack thread, DM or dashboard conversation,
resuming the same session, with `Done when: <until>` and the note as its message.

- A conversation has one check-back. A new call replaces it, and `minutes: 0` cancels it. A
  coworker answering another coworker's question (`ask_coworker`) can't set one, since its
  answer goes back to the asker when the turn ends. A `note` or `until` holding a credential
  is refused, as a status card's text is, and a call from a turn that has ended or been
  cancelled changes nothing.
- The check-back is used up when its turn is queued. To keep watching, that turn calls
  `check_back` again. Its answer posts like any other, except that an answer that is only
  `NO_REPLY` posts nothing while the conversation has another check-back to come; without one,
  Tahoma posts "I've stopped checking back on this." in its place, so a Slack thread hears
  when the watch ends. A failed check-back turn says so in the thread.
- Check-back turns count from the last turn a person started in the conversation. At the
  coworker's `max_app_turns` (default 10) the tool refuses, until a person's message starts a
  turn there again.
- They aren't a person's turns: management tools, `request_secret` and `request_tailnet`
  refuse them, as they refuse a schedule's. Each continues the request that set it, so that
  request's `ask_coworker` limits hold across the watch.
- A paused coworker's check-back turn is cancelled when it comes due, like any turn while it
  is paused.
- A person who stops a turn, with Slack's stop button or the dashboard's Cancel, stops the
  watch it is part of: the check-back its request set is deleted, and a check-back turn of
  that request already queued is cancelled.
- A check-back fires only while what started its request can still start turns there: the
  alert's sender is still in `alert_bots` ([Alerts](aws.md#alerts-and-aws-access)), the
  watched message's channel still in `watch`, the schedule still enabled. Once a manager
  removes it, the check-back is deleted when it comes due, and no turn runs.
- A check-back still to come shows on its conversation's dashboard page, with when it comes,
  `until` and the note, and a **Cancel** button. It isn't one of the coworker's schedules.

### Daily checks

When a [status card](dashboard.md#status-cards) has been `waiting` or `stuck` for 24 hours,
Tahoma wakes the coworker in that conversation, even if nobody has replied. This includes
cards already waiting when Tahoma starts. After downtime, one turn covers all missed days.
For older cards, Tahoma uses the turn that was running when the wait began. If it cannot
identify that turn unambiguously, it leaves the card alone.

The coworker checks what changed, continues any work it can do with its existing permissions,
and clears the card if the request is obsolete. The turn grants no new approval. If nothing
has changed, the coworker can answer `NO_REPLY` and the thread stays quiet. Tahoma checks
again after 24 hours while the card remains blocked.

A daily check needs no `check_back` call. An explicit check-back takes priority and
starts a new 24-hour interval when it fires. Tahoma skips conversations with work
in progress, paused coworkers and cancelled requests.
[Slack reminders](slack.md#reminders-for-open-requests) run separately.

## Goal tools

When [`TAHOMA_GOALS_ENABLED`](configuration.md) is `true` or `drain`, Tahoma serves two sets of
tools for [goals](goals.md): external tools for your coding agent at `/mcp/goals`, and internal
goal-turn tools on `/mcp` for agents running inside a goal.

### External coding-agent tools (`/mcp/goals`)

`/mcp/goals` is a separate MCP endpoint authenticated by personal access tokens (`tat_…`)
created in Dashboard **Settings → Access tokens** ([Access tokens](dashboard.md#access-tokens)).
Per-turn run tokens are refused on `/mcp/goals`, and personal access tokens are refused on
`/mcp`.

| Tool | What it does |
|---|---|
| `start_goal` | Starts a goal on a permanent coworker (refusing `tahoma`) or an isolated ad hoc goal when coworker is omitted. Takes separate `request` and `context` fields, optional `repo`, `branch`/commit (verified reachable on the remote and resolved to a 40-hex commit SHA before starting), `checks`, `sandbox`, `plan_first` (explore and propose a plan before implementing), `multi_sandbox` (push-safety opt-in for multiple isolated sandboxes, default `false`), and a caller-supplied `request_id` for idempotency. Refused when `TAHOMA_GOALS_ENABLED=drain`. |
| `goal_status` | Reads a goal's state, checks, swarm members, tasks, placements, parent goal, sub-goals, board count, pull request, and any open plan proposal, owner question, or review with its dashboard link directly from Postgres without waking a model. |
| `list_goals` | Lists goals visible to the caller, filterable by state (`open`, `waiting`, `planning`, `working`, `checking`, `ready`, `needs_person`, `accepted`, `stopped`), owner, or coworker, with `before` cursor pagination using the previous response's `next` value. |
| `message_goal` | Sends a message to wake and redirect the goal's lead (owner-only via `/mcp/goals`). Never answers or spends an open owner approval. |
| `handover_goal` | Hands over a `working` goal to a fresh lead session on a new conversation and commit-pinned worktree between milestones, with an optional `note`/`next_focus` (owner-only via `/mcp/goals`). |
| `stop_goal` | Stops a goal immediately and cancels its queued and running turns (owner-only via `/mcp/goals`). |
| `list_coworkers` | Lists permanent, non-archived coworkers eligible to run goals (excludes `tahoma` and temporary `goal_adhoc` coworkers). |
| `goal_events` | Fetches or long-polls (`wait_seconds` capped at `0..25`) structured goal state transition events (`goal_started`, `plan_proposed`, `plan_approved`, `plan_revised`, `question_asked`, `checks_started`, `checks_failed`, `ready_for_review`, `goal_accepted`, `sent_back`, `goal_stopped`, `owner_message`, `lead_handover`) since `since_seq` (with optional `epoch` and `goal_id`), returning `epoch`, `current_seq`, `next_seq`, and `reset`/`reset_reason` (plus a committed goal snapshot when `goal_id` is set) if a cursor is stale or evicted across restarts. Starts no turn and never wakes a model. |

#### Live updates: MCP resources, subscriptions, and `GET /api/goals/events`

`/mcp/goals` also exposes read-only MCP resources and supports Streamable HTTP subscriptions
alongside sessionless JSON-RPC POST requests:

- **Resources:**
  - `tahoma://goals`: lists visible goals as JSON (matching `list_goals` and filtered by
    `TAHOMA_SCOPE_CONVERSATIONS`).
  - `tahoma://goals/{id}`: reads the full JSON status for one goal (matching `goal_status`,
    re-checking goal visibility).
- **Subscriptions and push notifications:** Clients that initialize an MCP session
  (`Mcp-Session-Id`) and open the Streamable HTTP SSE stream (`GET /mcp/goals` with
  `Accept: text/event-stream`) can call `resources/subscribe` and `resources/unsubscribe` on
  `tahoma://goals/{id}` or `tahoma://goals` (up to 50 subscriptions per session) to receive
  real-time `notifications/resources/updated` pushes on every committed goal transition across
  Tahoma processes (and on `LISTEN` reconnect so clients can re-read committed state). Sessions
  and subscriptions are persisted in Postgres (24-hour sliding idle TTL, up to 16 active sessions
  per token) and coordinated via `LISTEN/NOTIFY`, so `/mcp/goals` works across multiple Tahoma
  replicas behind a load balancer without sticky sessions and survives rolling restarts. Stateless
  SEP-2575 `subscriptions/listen` streams and legacy sessionless JSON-RPC POSTs without
  `Mcp-Session-Id` continue to work unchanged.
- **SSE endpoint (`GET /api/goals/events`):** Returns `text/event-stream` with
  `Cache-Control: no-store`, `id: <epoch>:<seq>`, `event: <type>`, `data: <json>`, and periodic
  `: keepalive` comments. Supports optional `?goal_id=<id>`, `?since=<seq>`, `?epoch=<epoch>`,
  and `Last-Event-ID` (`<epoch>:<seq>` or `<seq>`) to replay missed events from the bounded
  per-goal ring buffer; emits `event: resync` when a cursor is stale/evicted across restarts or
  when `LISTEN` reconnects. Accepts a signed-in dashboard session or a personal `Bearer tat_…`
  token (per-run `/mcp` tokens are refused with `401`).
- **Security guarantees:** Returns `404` when `TAHOMA_GOALS_ENABLED=false`; re-verifies the
  `tat_` token (revocation, expiry, and 7-day dashboard sign-in freshness) and
  `TAHOMA_SCOPE_CONVERSATIONS` visibility before subscribing, before reading resources, and
  before emitting every pushed event (closing immediately if revoked or unauthorized); masks
  credentials in event summaries; sends only compact metadata (`goal_id`, `type`, `state`,
  `seq`) over Postgres `LISTEN/NOTIFY`; and caps concurrent event streams at 4 per token
  (`429 Too Many Requests`).

`/mcp/goals` intentionally does **not** provide tools to approve/revise plans, approve/decline
questions, accept results, manage coworkers/secrets/schedules, or join/modify a swarm;
decisions happen on the dashboard or Slack so agents never approve agents.

### Coworker goal tools (`/mcp`, outside goal turns)

When `TAHOMA_GOALS_ENABLED=true`, coworkers in ordinary human-started turns (Slack threads,
DMs, or dashboard chats) also receive:

- `start_goal`: starts a goal on the calling coworker (or an isolated ad hoc goal when called
  by the root `tahoma` coworker), storing the person's message word for word as `request` and
  keeping coworker notes separate in `context`. Accepts optional `plan_first: true` for large
  or unclear goals so the swarm explores and presents a plan for approval before implementing.
  If it is not clear the person asked for a goal (or `confirm: true`, or a quiet unmentioned
  thread reply), posts a **Start goal** / **Cancel** confirmation button that only the requester
  can press. Allowed **only** in human-started turns; refused in AG-UI (`web:agui`), scheduled,
  webhook, webhook-started conversations, watch, peer, bot, alert, choice, poll-callback, and
  goal turns, and not registered when `TAHOMA_GOALS_ENABLED` is `false` or `drain`.
- `message_goal`: forwards a person's message to an open goal linked to the current Slack
  thread or conversation (registered when `TAHOMA_GOALS_ENABLED` is `true` or `drain`; refused
  in AG-UI, webhook-started, and non-human turns). In a thread with multiple open goals,
  refuses to guess unless the person's message explicitly named the goal.

### Internal goal-turn tools (`/mcp`)

Inside a goal turn (`trigger_kind="goal"`), Tahoma exposes goal coordination tools on `/mcp`:

**All swarm members:**

- `goal_board_read`: reads messages from the goal's append-only shared board.
- `goal_board_post`: posts a leak-scanned message to the goal's board and wakes mentioned
  members (`@name`, `@role`, or lead-only `@all`) subject to Tahoma's pairwise reply rule and
  zero-progress caps.
- `goal_tasks_list`: lists the goal's tasks with state, assignee, verification status, and
  out-of-date flags when completed before a newer owner message.
- `goal_claim_task`: atomically claims an approved task in one transaction, recording the
  latest owner message sequence seen. Refused while the goal is in `planning` mode before plan
  approval.
- `goal_complete_task`: marks a claimed task complete, records the owner message sequence seen,
  and coalesces a wake to the lead once its current turn finishes. Refused while in `planning`
  mode or on `proposed` tasks.

**Lead member only (`goal_member="lead"`):**

- `goal_submit`: submits exact commit SHAs (verified reachable on the remote repository, plus
  branch, pull request URL, and summary) so Tahoma can run commit-level CI checks and prepare
  the result for the owner. Refused during `planning` mode before plan approval, and refuses
  stale submissions if the owner sent a newer message after the turn started.
- `goal_propose_plan`: in Plan First mode, submits the lead's approach summary, optional
  `proposed_checks`, and all `open_questions` alongside its `proposed` tasks to open a 7-day
  owner-only `goal_plan` approval (fixed **Approve plan** / **Revise** buttons), pausing the
  active clock until the owner approves or asks for revision. Refuses if no `proposed` tasks
  exist, if credentials leak, or if the owner sent a newer message after the turn started.
- `goal_handover`: in `working` state, hands off between major milestones to a fresh lead
  session on a new conversation and worktree pinned to `commit_sha` (defaulting to the lead's
  latest head SHA or goal base SHA) with leak-scanned `milestone_summary` and `next_focus`,
  keeping tasks, board posts, and swarm members intact. Refuses outside `working`, on stale
  owner messages, on credential leaks, on back-to-back zero-progress handovers, or past the
  20-handover cap.
- `goal_ask_owner`: creates a 7-day owner-only approval (`goal_question`, fixed **Approve** /
  **Decline** buttons) with a leak-scanned proposal and recommendation.
- `goal_add_member`: adds a named swarm member with a validated managed harness (`claude`,
  `codex`, or `opencode`, or inherits the coworker's configured harness; custom `script`/`acp`
  command args and overrides on joined collaborators are refused), checks free disk space
  before creating its worktree, enforces manager-approved `goal_coworkers` /
  `allow_ad_hoc_goal_join` for cross-coworker joins, and on `multi_sandbox: true` repository
  goals supports `new_sandbox: true` or automatic overflow onto an additional sandbox slot when
  existing placements hit OOM, `>= 85%` memory, or full concurrency.
- `goal_remove_member`: removes a non-lead member from the swarm and cancels its active turns.
- `goal_start_subgoal`: in `working` state on a top-level goal (`nesting_depth = 0`), launches
  a nested child sub-goal (depth 1 max, up to 8 per parent, counting against the owner's
  quotas) on the parent's coworker, an allowed collaborator in `goal_coworkers`, or an isolated
  ad hoc sandbox (ad hoc parents can only launch ad hoc sub-goals). All inputs are leak-scanned
  fail-closed, and the owner retains final review/acceptance.
- `goal_list_subgoals`: in `working` state, lists direct child sub-goals of this goal with
  their states, coworkers, branches/PRs, and summaries.
- `goal_create_task`: adds a task (with an optional check command and assignee) to the goal's
  task list. Creates tasks as `proposed` (without waking assignees) during `planning`, and as
  `approved` during execution.
- `goal_update_task`: updates a task's title, brief, check command, assignment, or state
  (refuses moving tasks to `approved` while in `planning`).

### Goal-turn allow-list

Goal turns run with `trigger_kind="goal"` (never as a `human` turn) and are governed by a
strict default-deny allow-list in `allowTool`:

- **Allowed for any goal member:** `goal_board_read`, `goal_board_post`, `goal_tasks_list`,
  `goal_claim_task`, `goal_complete_task`, plus read-only/workspace tools `recall`,
  `google_access_token`, `aws_credentials` (for coworkers with grants), `read_coworker` (own
  coworker only), `work_in`, and `list_models` (own coworker only).
- **Allowed for the lead only:** `goal_submit`, `goal_propose_plan`, `goal_handover`,
  `goal_ask_owner`, `goal_add_member`, `goal_remove_member`, `goal_start_subgoal`,
  `goal_list_subgoals`, `goal_create_task`, `goal_update_task`.
- **Refused in goal turns:** `set_status` (Tahoma manages the goal status card from the goal
  record), `remember` (goal turns cannot write to shared coworker memory), `ask_coworker`,
  `callback`, `wait`, `check_back`, `poll_system`, `cancel_poll`, `send_dm`, `post_message`,
  `post_file`, `ask_choice`, schedules (`schedule`, `list_schedules`, `delete_schedule`), and
  **all manager tools** (`create_coworker`, `update_coworker`, `rename_coworker`, `rollback`,
  `delete_coworker`, `pause_coworker`, `resume_coworker`, `replace_sandbox`, `grow_disk`,
  `request_secret`, `request_tailnet`, `connect`, `revoke_connection`, `create_webhook`,
  `list_webhooks`, `delete_webhook`, `update_profile`, `list_problems`, `list_machines`).
