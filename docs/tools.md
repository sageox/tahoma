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
it, and how to add one; see [Machines](sandboxes.md#machines)), [`schedule`](#recurring-updates-in-a-conversation) (creates recurring work in the current channel by default),
`list_schedules` (managers see all schedules on the coworker; others see schedules they created, the current conversation's, the firing schedule in a cron turn, and workspace public-channel schedules), `pause_schedule`, `resume_schedule`, `delete_schedule`,
in Temporal mode by default, `poll_system`, `poll_status` and `cancel_poll` (start, inspect or stop [a GitHub watch](#watching-a-github-actions-run)),
with Temporal configured, `wait` ([pause the current turn](#waiting-in-the-current-turn)),
`create_webhook` (a manager confirms on a private link), `list_webhooks`, `delete_webhook` (see [Webhooks](webhooks.md)), `check_back` (a later turn in this conversation, to look
again at something the coworker is waiting on; see [Checking back](#checking-back)),
[`ask_coworker`](#asking-several-coworkers) (the answers come back as a new message in your thread), `ask_choice`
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
`tahoma.json` to stop compaction, including any enrolled inbox and conversation dreaming. This leaves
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

The [Temporal dream worker](dreaming.md) checks for credentials and sends
one tool-free batch request per eligible inbox. This can incur charges.
An enrolled folder waits if that service is off. A decision to leave notes alone skips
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

### Conversation dreaming

With a [dashboard grant](dreaming.md#choose-what-to-share), the same service
can summarize selected conversations into the `conversation-dreams` topic.
Use `recall` to inspect the summary and check its run citations before acting.
These notes do not grant permission. Editing or retiring this topic prevents
automatic replacement. Conversation dreaming can run alongside local reports.

## Authority

Only full members of Tahoma's own Slack workspace start a coworker's turns or press its
buttons; guests, bots, and people from other organizations in shared channels are ignored.
Authority comes from what started the turn, recorded by Tahoma: management tools (and
`request_secret` and `request_tailnet`) need a person — not a cron, another coworker, an alert, a webhook, a watched message, or a button press answering a question without that authority (`choice`) — who is either a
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

## Asking several coworkers

Use `ask_coworker` with a name and a question for one helper. To get one
combined reply from several helpers, include the other questions in `also`.
For example, a release review can ask two coworkers to check different risks.

```json
{
  "name": "Reviewer",
  "question": "Which changes in this release need a migration?",
  "also": [
    {"name": "Tester", "question": "Which release checks are still failing?"}
  ]
}
```

Each helper works in a separate conversation. Tahoma checks the whole group
before sending any question. The asking turn can end while the helpers work.
The last response wakes the original conversation once, with answers,
failures and cancellations in question order. The combined message carries
no individual helper's identity or authority.

Use distinct helpers. A turn can ask up to five questions and a request can
ask up to ten across three levels of delegation. Loops and credentials in
questions are refused. Retrying an identical group in the same turn reuses it.

## Recurring updates in a conversation

In Temporal mode, `schedule` keeps recurring updates in the current dashboard chat or Slack thread, including a threaded DM. For example, “Every weekday morning, post a brief here” needs only a rule and a prompt.

```json
{
  "cron": "0 9 * * 1-5",
  "timezone": "UTC",
  "prompt": "Summarize changes since the previous brief. Link to the sources."
}
```

New messages and scheduled turns share history and run one at a time. Tahoma rechecks the destination before every delivery and suppresses the update if it changed or disappeared. To require a supported conversation, set `in_thread=true` and omit `channel`. An unthreaded DM cannot be pinned.

Use `in_thread=false` for separate delivery. On Slack this starts a fresh thread each time. Supplying `channel` also selects top-level Slack posts. On the dashboard, Tahoma reuses the schedule's latest dedicated chat while the coworker revision stays the same and the chat contains only that schedule's runs. A human reply, a pending reminder or a special access grant can cause the next run to start fresh. This also applies to existing dashboard schedules. The PostgreSQL scheduler keeps its original fresh conversation per occurrence.

In Temporal mode, calling `schedule` again in the same turn with the same rule, prompt and destination reuses the schedule ID. This also works after a worker restart or a lost response. A retry cannot resume a paused schedule or recreate a deleted one. A new turn can intentionally create a second schedule.

Scheduled turns cannot act as the person who created the schedule or inherit temporary tailnet access. Schedules pinned to a conversation are also ineligible for standing tailnet grants.

The creator or a manager can use **Config → Schedules** or ask the coworker to pause, resume or delete a schedule. Pass the `id` from `list_schedules` to `pause_schedule`, `resume_schedule` or `delete_schedule`. Special grants still require their authorized editor. Pausing stops future occurrences. Queued and running turns can finish. Resuming skips missed occurrences. Repeating the same tool call leaves the next occurrence unchanged.

## Checking scheduled work

Use `list_schedules` or open **Config → Schedules** to check the latest run for each visible schedule. The time is the scheduled occurrence that actually queued work. Creating, resuming or skipping a schedule does not count as a run. If a turn moved to another repository with `work_in`, the status follows its latest continuation.

Check both fields before reporting success. A run can succeed while its Slack reply fails or is skipped, for example when a scheduled check found nothing worth posting. A schedule with no retained run has no status yet. The list omits run output and error text.

## Watching a GitHub Actions run

Use `schedule` for any recurring task, such as checking for new pull requests every morning. In Temporal mode, `ScheduleOwnerV2` manages that schedule.

Use `poll_system` for one specific GitHub Actions run ID and attempt, [pull request or issue](#watching-a-pull-request-or-issue). `PollSystemWorkflow` handles the [background checks](temporal.md#background-status-checks), enabled by default in Temporal mode. Give the coworker a [`GITHUB_TOKEN` secret](secrets.md) with read access to the resource.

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

Use `poll_status` with `{"watch_id":"..."}` in the same conversation to check
progress without sending another GitHub request. While the watch is running,
`watching` or `delivering` includes the number of checks started, the target
count and the deadline. After admission, `queued` means Tahoma accepted the
callback. Look at `run_state`, `reply_state` and any `cancel_requested` flag
to see what happened next. A recorded stop or delivery remains visible when
Temporal is offline. If the status is `unknown`, keep the original watch ID
and check again later. The tool omits targets and provider responses.

The check targets that attempt only. A later rerun cannot satisfy it. A terminal result starts at most one new, nonhuman `poll_callback` turn in the same conversation with the original request's limits. `done` means the build passed. `unmet` includes a failed or cancelled build. `timed_out` means the wait expired. `invalid_response` and `unavailable` mean Tahoma could not verify a result. A removed permission, a paused coworker, Stop or the app-turn limit can suppress the follow-up. Callback and delegated answer turns cannot start a new poll.

- Use a request key of 1–64 letters, digits, underscores or hyphens. On `unknown`, retry the same arguments in the same request. Changing the target or timing with the same key causes a conflict. Use a new key for an intentional repeat. Requests older than 48 hours cannot register watches.
- Give a timeout of 30–86,400 seconds and an interval of 30–3,600 seconds with at most 300 checks. For a full day use at least 288 seconds, for example five minutes.
- Call `cancel_poll` with `{"watch_id":"..."}` in the original conversation to stop the watch. Stopping the originating request also stops its watches. Neither cancels the build.
- The callback name is fixed. Only Tahoma can invoke `resume_agent`. A callback cannot select a destination, supply instructions or carry a credential. The result turn cannot use `poll_system`, `work_in`, `ask_coworker` or `check_back`. Independent reminders stay in place and share the same app-turn limit.

For an unsupported condition, use the existing `check_back` tool when a later turn needs to exercise judgment.

## Watching a pull request or issue

To resume this conversation when pull request 23 merges, call `poll_system` with a token that can read pull requests. This example checks every five minutes for up to a day.

```json
{
  "target": {"repo": "example/site", "pull_request": 23},
  "interval_seconds": 300,
  "timeout_seconds": 86400,
  "request_key": "merge-23"
}
```

A merge returns `done`. Closing the pull request without merging returns `unmet`. For an issue, use `{"repo":"example/site","issue":15}` as the target with a fresh request key and Issues read access. Any issue closure returns `done`. A pull request number supplied as an issue fails validation when checked.

Use one condition per target. Tahoma infers the condition and returns only normalized status to the conversation. Titles, descriptions and comments stay out of the callback. Timing, cancellation and delivery rules are the same as for [Actions watches](#watching-a-github-actions-run). Stopping a watch leaves the GitHub resource unchanged.

## Waiting on several GitHub changes

Ask for one follow-up when a build passes and a pull request merges. Give
`poll_system` two to four distinct `targets` and set `match` to `all` or
`any`. Omit the single-target fields `target`, `check` and `until`.

```json
{
  "targets": [
    {"repo": "example/site", "run_id": "4872", "attempt": 1},
    {"repo": "example/site", "pull_request": 23}
  ],
  "match": "all",
  "interval_seconds": 120,
  "timeout_seconds": 14400,
  "request_key": "release-23-checks"
}
```

- `all` succeeds when every condition has been met. A failed condition or
  an unverifiable result ends the watch early.
- `any` succeeds on the first matching result. When one check fails,
  the remaining targets can still satisfy the watch.
- Tahoma remembers terminal results. For example, once an issue has been
  observed closed it counts even if someone later reopens it. For a fresh
  observation start a new watch with a different request key.

One watch shares a deadline and a budget of 300 checks across its targets.
With four targets, allow at most 75 intervals. Use one watch ID to cancel
the whole group. The single follow-up includes the overall outcome and a
result for each target in input order. A target can still be pending or
unchecked when another target decides the outcome.

## Waiting in the current turn

To pause for 40 seconds, call `wait({"delay_seconds": 40})`. Supply a
positive whole number of seconds. The tool returns `elapsed` to the same
session after at least that long. The coworker can then check the result or
wait again. The tool itself checks no condition and sends no message.

The sandbox, runner slot and MCP request stay open. Each wait counts toward
the original turn limit. Tahoma sets no fixed per-call maximum. The delay
plus nine seconds for startup, dispatch and reply must fit within the time
left in the turn and any earlier request deadline. The harness or proxy
may close the connection sooner. A disconnect, Stop or a Temporal failure
can interrupt the call. A wait never creates a follow-up turn.

Use [`check_back`](#checking-back) to finish now and return to the conversation
later. For a GitHub Actions run, pull request or issue, use [`poll_system`](#watching-a-github-actions-run)
when available. See [Temporal setup and limits](temporal.md#in-turn-waits).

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
