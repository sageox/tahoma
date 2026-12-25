# Tahoma — design

Status: v2, 2026-10-28. v1 was reviewed adversarially; the changes it forced are folded
in (§10 lists them). Research behind it: `docs/research/`.

Tahoma runs AI coworkers. You create one by asking the root coworker in Slack; the new
coworker joins Slack as its own bot, keeps a persistent workspace (repos, the SageOx
Ledger, markdown memory), runs any CLI harness (Claude Code, Codex, OpenCode) inside any
sandbox (local, Docker, E2B, Daytona), survives crashes, runs crons, and records its
coding sessions to SageOx as itself. A dashboard shows every coworker, conversation,
run, tool call and dollar.

It is Omnara's shape plus three things Omnara does not do: **any harness**, **persistent
coworkers instead of an agent per thread**, and **memory that outlives the sandbox**.

## 1. What we built on

- **Omnara v3** (Go + Postgres, Apache-2.0): per-agent Slack apps via
  `apps.manifest.create`; durable steps; markdown memory; cron; chat timeline + raw event
  log + usage dashboard. It runs its own model loop, so Claude Code / Codex can't be the
  agent, and an agent is one thread.
- **Prior design rules** Tahoma keeps while replacing single-thread loops:
  authority from the triggering human, revisions with rollback, one-time setup links instead of
  pasted secrets, delegation that returns to the original thread with a depth limit,
  Slack event dedupe, credential isolation outside the sandbox (Slack tokens, connection keys,
  and the database stay in Tahoma), and the coworker's own `oxt_` token allowed in the
  sandbox with leak scanning.
- **Slack + durable session mechanics:** Events API; 👀 within a second;
  pin each run to the config it started under; persistent home; `ox session wait` before
  teardown; stagger starts.

## 2. Language: Go (against the stated Rust preference)

Tahoma is I/O glue — Slack HTTP, SQL, subprocesses, sandbox REST APIs. Rust's strengths
(no GC, zero-cost abstractions) buy nothing measurable here and both languages are
memory-safe for this code. Go has the mature Slack library (slack-go vs a
one-maintainer crate), official Daytona/Modal/MCP SDKs, a single static binary, fast
builds, and it is what `ox` and Omnara v3 are written in, so the team reads it daily.
Rust is not blocked — every piece exists as a crate — it costs more code to own. (Tahoma
cannot import ox's packages: they are under `internal/`. It needs one introspect call.)

## 3. Shape

```
      Slack: one app per coworker ──► POST /slack/events (one endpoint, routed by api_app_id)
      Browser ──► dashboard + chat + SSE
┌─────────────────────────────── tahoma serve (one Go binary) ───────────────────────────────┐
│ slack: verify → dedupe event_id → 200 → 👀 → enqueue run                                 │
│ mcp:   /mcp — Tahoma tools (create_coworker, schedule, ask_coworker…), per-run bearer token │
│        /mcp/c/{conn} — proxy to Pipedream/Composio/any MCP, adds the provider's key      │
│ scheduler: cron rows → runs        runner: claim run → sandbox → detached turn → tail    │
│ store: Postgres, shared by any number of Tahoma processes                                   │
└───────────────┬──────────────────────────────────────────────────────────────────────────┘
                │ Sandbox: Exec(script) → stdout, exit   (+ Keepalive)
     local · docker · e2b · daytona · nitro · machine   one persistent sandbox per coworker
                │
       /home/user: memory/ (git), repos/<name>, conv/<conversation>/<repo> worktrees, runs/<id>/
       ox daemon (SAGEOX_TOKEN = the coworker's oxt_) · harness: claude | codex | opencode | acp
```

No Redis, S3, Temporal or queue server: runs queue in Postgres, which any number of Tahoma
processes share.

## 4. Records

| Table | Purpose |
|---|---|
| `coworkers` | name, current revision, Slack app id/bot user/install state |
| `revisions` | immutable JSON config: instructions (AGENTS.md), files (SOUL.md, skills), harness, model, mode, args, sandbox, image, repos, channel, connections, turn limit, alert bots, AWS role. Rollback = new revision copying an old one. |
| `conversations` | one per Slack thread, web thread, or goal member; `kind` (`slack`, `dm`, `scheduled`, `web`, `agui`, `call`, `ask`, `goal`), harness + session id |
| `runs` | one turn: conversation, pinned revision, trigger {kind `human`/`cron`/`peer`/`alert`/`bot`/`watch`/`choice`/`check_back`/`webhook`/`poll_callback`/`goal`, user}, optional `goal_id`/`goal_member`/`goal_member_id`/`owner_msg_seq_delivered`, prompt, state, owner process id + lease_until + lease_gen, attempts (claims, never decreased: the retry cap) + launch_attempt (the attempt whose harness is in the run's directory), cost, reply_ts + reply_state/reply_error/reply_parts (delivering the answer), parent run, depth, cause (whose move a failure is: [problems.md](problems.md)) |
| `events` | normalized events per harness, keyed by the attempt that launched it (`launch_attempt`, which the launch script also writes beside the pid), unique `(run, attempt, seq)` |
| `schedules` | cron, timezone, prompt, channel, last_fire |
| `webhooks` | coworker, name, instruction and optional channel. Keys are sealed in `secrets` under `webhook/<id>` |
| `webhook_deliveries` | recent delivery ids and body hashes for deduplication |
| `schedule_fires` | one row per due turn-schedule fire `(schedule_id, fire_at)`: `state` (`due`, `claimed`, `enqueued`, `skipped`), `skip_reason` (`paused`, `busy`), `run_id` |
| `check_backs` | a conversation's check-back still to come (`check_back`), one at most: `due_at`, `note`, `done_when`, `set_by_run`; deleted in the transaction that queues its turn |
| `problems` | failures that share a cause, and the coworker for a coworker's own, from the first until something that would have hit them works again: `failures`, the coworkers hit, where Tahoma told of it (`alert_channel`, `alert_ts`), `resolved_at` ([problems.md](problems.md)) |
| `delegations` | one row per `ask_coworker` delegation: `parent_run`, `child_run`, `conversation`, `state` (`asked`..`returned`/`failed`), `return_run` |
| `secrets` | AES-GCM values under `TAHOMA_SECRET_KEY`; a connection's headers name the ones it sends (`secret:NAME`) |
| `files` | last synced copy of each coworker's `memory/`, AES-GCM sealed under `TAHOMA_SECRET_KEY` — survives sandbox loss; the dashboard reads it |
| `slack_events` | one row per Slack event: its payload and state (`received`, then `done` or `dropped`), retried until it ends ([slack.md](slack.md#no-message-is-lost)); `kv` holds the rotating Slack config token pair |
| `goals`, `goal_*` | durable [goals and swarms](goals.md): `goals` (owner, state, objective, checks, commit submission, limits, sweep/needs/cleanup state), `goal_links`, `goal_messages`, `goal_members` (harness/model override, conversation, work epoch, unread watermarks), `goal_tasks`, `goal_posts` (append-only board), `goal_pair_state` (anti-loop state); plus `access_tokens` (`tat_` hashes bound to `(auth_mode, issuer, subject)`) and `user_signins` (7-day freshness and replacement tracking) |

## 5. The seams

Optional capabilities (`Finder`, `Resizer`, `Versioned`, `Interactive`) exist because callers'
behavior differs across providers; static properties live in `sandbox.TraitsOf(name)`.

**Harness** (`internal/harness`): `Command(turn) → argv, env`, `NewParser() → func(line) []Event`,
and `LocalOnlySessions()`; which agents' sessions Tahoma copies into Postgres is
`sessionStore` (`internal/tahoma/session.go`).
`claude` (`claude-agent-acp`, as an `acp` agent; its parser also reads `claude -p`'s stream-json,
from a turn started before), `codex` (`codex-acp`, as an `acp` agent), `acp` (any Agent Client
Protocol agent, through
`tahoma acp-turn`), `opencode` (`opencode acp`, as an `acp` agent), and
`script` (fake, for tests and offline demos). Parsers decode sub-objects leniently so one changed field does not
drop a turn's result, mark a session's cumulative cost with `CumulativeCost` for a single
`rebase` function, and report undecodable lines once at EOF. Golden tests parse real captured output
plus every handled event type, unknown events, and truncated lines.

*ACP:* the `acp` harness runs any Agent Client Protocol agent. ACP is a stdio protocol whose
client must outlive the turn, so the client is `tahoma acp-turn`, run inside the sandbox and
detached like the CLI harnesses; it writes harness events to the same output file Tahoma tails.
The `claude`, `codex` and `opencode` harnesses run their agents through it.

**Sandbox** (`internal/sandbox`): `Provider.Ensure(ctx, spec) → Sandbox` (create, or reattach
by the stable name `tahoma-<deployment>-<coworker>-<created>`, the deployment being the database's
random id and the last part the coworker's creation time; start it if stopped); `Sandbox.Exec(ctx, script,
env) → Result`, `Keepalive`. Exec is buffered on purpose: every long process runs detached and is
tailed (§6), so no provider needs streaming or stdin to run turns. The one stream is a person's shell
from the dashboard (`Interactive`, §7), which `e2b` and `nitro` implement.

| Provider | `Finder` | `Resizer` | `Versioned` | `Interactive` | `SharedHome` | `Monitored` |
|---|---|---|---|---|---|---|
| `local` | — | — | — | — | yes | — |
| `docker` | — | — | — | — | — | — |
| `e2b` | yes | — | yes | yes | — | yes |
| `daytona` | — | — | — | — | — | — |
| `nitro` | yes | yes | — | yes | — | yes |
| `machine` | — | — | — | — | yes | — |

**Connections** (`internal/tahoma/connect.go`, `oauth.go`): a connection is an MCP server
Tahoma proxies at `/mcp/c/{id}`. The harness only ever sees Tahoma URLs and its per-run
token; Tahoma adds the real credential. Kinds: `oauth` (a sign-in to the service's own MCP
server, held by that coworker alone and refreshed by the proxy), `mcp` (URL + secret headers — GitHub, Linear, Notion, Sentry
remote MCP, Composio's MCP URL), `pipedream` (client-credentials token, `x-pd-*`
headers, external user = the sandbox's name, deleted with the coworker; missing accounts come back as a connect link).
GitHub repo access is the bot PAT (below), not a connection.

**Chat surface:** Slack and the dashboard chat box. Not an interface until a third exists.

## 6. Flows

**Create from Slack.** `@tahoma create Finch to triage Sentry in #ops, use codex` → the root
coworker (the only coworker that creates coworkers or changes other ones) calls MCP
`create_coworker`. Tahoma checks the run's trigger — recorded by Tahoma, never claimed by the
model — is a human in `TAHOMA_MANAGERS` (empty = no Slack user) or a dashboard user; `peer`,
`cron`, `alert`, `bot`, `watch` and `webhook` triggers are refused for every management tool. The tool only proposes: the
requester gets Confirm and Cancel (a card on the dashboard, a Slack DM in Slack), and nothing
happens until they confirm, because the turn's MCP token sits in a sandbox anyone who talks to
the coworker can run code in. On
confirmation Tahoma writes the coworker + revision 1, rotates the
config token if it is within an hour of expiry (new pair stored in one transaction),
calls `apps.manifest.create` (request URL = the one `/slack/events`), and sends the
confirmation page on to Slack's install screen. One click installs (or queues for admin
approval). The OAuth callback stores the bot token and joins the channel
(public channels only). The root app is created by hand once (`tahoma slack-manifest`).

**Talk.** `/slack/events`: answer `url_verification`; otherwise find the app by
`api_app_id`, verify its signing secret, insert `event_id` (dupe → 200), return 200, then
show it is working (Slack's thinking status, or 👀 where Slack refuses it or in a DM). A coworker reacts only to its own mention, a DM, a thread it owns, or a message in a
channel its revision lists in `watch`. A message with `bot_id` counts only when it mentions
this coworker, or is not a thread reply in a watched channel. In a watched channel, a
message that would start no run otherwise starts one with `trigger=watch` from its sender
(a person or an app's bot user, or a listed webhook's bot id), in the message's thread,
with no working status; its prompt says it may answer `NO_REPLY`, and its `NO_REPLY`, its
failure and its cancellation post nothing. A person's reply in a thread the coworker takes
part in (it has a run there that a watched message didn't start, or one that posted) is a
`human` run, as in any channel. In any thread the coworker has a conversation for, a
person's reply that mentions someone else (a person, an app, another coworker or a user
group) and not this coworker starts no run (`for-someone-else`), and a run there that
isn't the coworker's first, outside a DM, gets
what others wrote after its last run's message (`threadSoFar` with `oldest`); both reads
leave out what a user outside Tahoma's workspace wrote, and a run that gets the
`aws_role` gets no catch-up. Any other person's reply there that doesn't mention the
coworker, outside a group DM, is `quiet`: the coworker may answer `NO_REPLY`. Another coworker's app starts a run
with `trigger=peer` from that coworker; a bot on the coworker's `alert_bots` list, one
with `trigger=alert` (Alert, below); any other app whose bot user `users.info` places in
Tahoma's workspace, not deactivated, one with `trigger=bot` from that user. An app's
message without a user (an incoming webhook's) counts only as an alert. Slack may deliver
one mention as `message` and as `app_mention`; a `slack_events` row keyed by coworker,
channel and message ts, written in the transaction that queues the run, lets the first
start the run. At most 10 `peer` and `bot` runs
happen in a thread before a person's message. A coworker new to a thread gets the
thread so far (`conversations.replies`). The run is pinned to the current revision.

**A turn, crash-safe.** The runner (`internal/tahoma/runner.go`; the credential scanner
and masking of what it stores in `scanner.go`, memory sync in `memory.go`, session save and
restore in `session.go`, attachments in `attachments.go`, sandbox placement and moves in
`placement.go`, the sandbox's environment and bootstrap in `sandboxenv.go`, the repositories
a turn works in in `workin.go`, provider sign-in tokens in `providertokens.go`, the
instructions and prompt in `prompt.go`, the decisions of the output tail in `tail.go`, and
what a finished turn retries or delivers in `delivery.go`) claims the earliest queued run
whose conversation has no earlier unfinished run (and whose coworker is under its
concurrency cap), takes a 30-second lease on it (`owner`, `lease_until`; claims are
serialized by a Postgres advisory lock), renews the lease every 10 s while it works, and:
1. Ensures the sandbox, then sends a provider keepalive (each provider's interval,
   [Sandboxes](sandboxes.md#tailing-a-turn)) until it is done with the sandbox; bootstraps it when due (Workspace, below).
2. Writes the harness command to `runs/<id>/cmd.sh`, snapshots the sandbox's cgroup OOM
   counter to `runs/<id>/oom_before`, and starts the command **detached**
   (`nohup setsid … > out.jsonl; … > oom_after; echo $? > exit`), recording its pid. On a
   non-zero uncancelled exit, `verdict` reads `oom_before`, `oom_after`, and `err.log` in one
   round trip and classifies corroborated `oom_kill` increments (or explicit OOM errors, never
   bare `exit 137`) as `coworker/sandbox/oom`.
3. Long-polls: one Exec waits up to the provider's window (20 s) for `out.jsonl` to grow
   past `offset`, the `exit` file, or the harness to die, then reads from `offset`; new
   complete lines become events (`(run, attempt, seq)` unique, one insert per chunk). A
   cancel (one query a second per process), a pause or the turn limit interrupts the wait
   and kills the remote process group.
4. On exit: sync memory, deliver the answer, mark done. Delivery records its progress in
   `reply_state` before the run is marked done: `pending`, then `posted`, `skipped` (with
   the reason in `reply_error`) or `failed` (with Slack's error when it's one a person can
   act on). It posts the answer part by part and counts the parts posted in `reply_parts`,
   so a retried or taken-over finish posts only the parts after them. See
   [Every answer is delivered](slack.md#every-answer-is-delivered).

**Run lifecycle.** Every persisted `runs.state` and `runs.trigger_kind` is enforced by Postgres
`CHECK` constraints and a declared transition table (`runLifecycle` in
`internal/tahoma/run_transitions.go`). Every state change goes through a named `Store` method
that checks the transition and verifies the row's lease/precondition (`retry` is a Go-only
outcome that transitions `running -> queued` and is never stored):

| From | To | Store method | Precondition |
|---|---|---|---|
| `queued` | `running` | `Store.Claim` | due `next_at`, conversation head, under concurrency cap |
| `queued` | `cancelled` | `Store.CancelQueued` | `attempts = 0` |
| `running` | `running` | `Store.Claim` / `Store.ClaimAbandoned` | expired `lease_until` (bumps `lease_gen`) |
| `running` | `queued` | `Store.Retry` / `Store.AbandonToStop` | held lease (`owner` + `lease_gen`) / stuck past `maxTakeovers` |
| `running` | `succeeded`, `failed`, `cancelled` | `Store.Finish` | held lease (`owner` + `lease_gen`) |
| `succeeded`, `failed`, `cancelled` | *(none)* | — | terminal |

Allowed `trigger_kind` values: `human`, `cron`, `peer`, `alert`, `bot`, `watch`, `choice`, `check_back`, `webhook`, `poll_callback`, `goal`.

### Lifecycles

Each explicit lifecycle declares its states and allowed transitions with `internal/lifecycle.Table`, checked in code and verified against these diagrams by `TestDocsLifecyclesInSync`:

**Run (`runLifecycle`, `internal/tahoma/run_transitions.go`):**

```mermaid
stateDiagram-v2
    queued --> cancelled
    queued --> running
    running --> cancelled
    running --> failed
    running --> queued
    running --> running
    running --> succeeded
```

**Pending actions (`pendingActionLifecycle`, `internal/tahoma/pending_actions.go`):**

```mermaid
stateDiagram-v2
    pending --> expired
    pending --> spent
```

**Harness process (`harnessProcessTable`, `internal/tahoma/harness_lifecycle.go`):** Sandbox process state is tracked in Go without a database table; `livenessShell`'s `harness_state "$d"` helper emits one explicit token (`not_started`, `running`, `exited:<code>[:alive|:group]`, `vanished[:group]`, `unknown[:alive|:group]`), parsed by `parseHarnessProbe` and checked on every transition (`tailStep`, pre-launch probe, `launchScript`):

```mermaid
stateDiagram-v2
    not_started --> running
    not_started --> unknown
    running --> exited
    running --> running
    running --> unknown
    running --> vanished
    unknown --> exited
    unknown --> running
    unknown --> unknown
    unknown --> vanished
```

**Schedule fire (`scheduleFireLifecycle`, `internal/tahoma/schedule_lifecycle.go`):** Each due occurrence of a turn schedule is persisted in `schedule_fires` with `CHECK`-enforced `state` and `skip_reason` (`paused` or `busy` when `skipped`), updated atomically with `schedules.last_fire` in `fireSchedule`:

```mermaid
stateDiagram-v2
    claimed --> enqueued
    claimed --> skipped
    due --> claimed
```

**Delegation (`delegationLifecycle`, `internal/tahoma/delegation_lifecycle.go`):** Each `ask_coworker` delegation tracks its lifecycle explicitly in `delegations` (`asked` on `ask_coworker`, `answering` on `Store.Claim`, `delegated` on nested `ask_coworker`, `answered` -> `returned` or `failed` in `returnToParent`), keeping `child_run` linked across `work_in` repo switches and reserving `kv` `returned.<id>` only as a rolling-deploy fallback for pre-migration runs:

```mermaid
stateDiagram-v2
    answered --> failed
    answered --> returned
    answering --> answered
    answering --> delegated
    answering --> failed
    asked --> answering
    asked --> failed
    delegated --> answered
    delegated --> failed
```

**Sandbox placement (`sandboxPlacementLifecycle`, `internal/tahoma/placement.go`):** Coworker sandbox placement tracks `placed`, `moving`, `kept`, and `lost` on `coworkers.sandbox_state` with `sandbox_moving_id` fencing and automatic expiry/repair:

```mermaid
stateDiagram-v2
    kept --> moving
    kept --> placed
    lost --> moving
    lost --> placed
    moving --> lost
    moving --> placed
    placed --> kept
    placed --> moving
```

**Slack app install (`slackInstallLifecycle`, `internal/tahoma/slack_lifecycle.go`):** Coworker Slack app installation tracks `none`, `created`, `installed`, `needs_reinstall`, and `abandoned` on `coworkers.slack_state` (`SlackInstalled()` keeps both `installed` and `needs_reinstall` active in Slack while showing the reinstall prompt, and `reap` retires stale `created` installs after `24h`):

```mermaid
stateDiagram-v2
    abandoned --> created
    abandoned --> installed
    created --> abandoned
    created --> installed
    installed --> installed
    installed --> needs_reinstall
    needs_reinstall --> installed
    none --> created
    none --> installed
```

**Goal (`goalLifecycle`, `internal/tahoma/goal_types.go`):** Goals track optional `planning`, `working`, `checking`, `needs_person`, `ready`, and terminal states `accepted` and `stopped` on `goals.state` ([Goals](goals.md)):

```mermaid
stateDiagram-v2
    checking --> needs_person
    checking --> ready
    checking --> stopped
    checking --> working
    needs_person --> checking
    needs_person --> planning
    needs_person --> ready
    needs_person --> stopped
    needs_person --> working
    planning --> needs_person
    planning --> stopped
    planning --> working
    ready --> accepted
    ready --> checking
    ready --> needs_person
    ready --> stopped
    ready --> working
    working --> checking
    working --> needs_person
    working --> ready
    working --> stopped
```

**Recovery.** Any process claims a `running` run whose lease expired (its process died,
hung, or shut down and released it). A takeover fences the old holder: every claim, and
the reaper's, bumps the run's `lease_gen`, and a holder's writes to the run (renewing,
releasing, each of `finish`'s writes) match only while `owner` and `lease_gen` are still
what its claim set. So a process that stalled past its lease, or lost it to another of its
own workers, finds its lease taken and stops without finishing the run: it writes no state,
adds no cost, and posts nothing (`finish`'s first write, which also renews the lease, is
fenced and comes before the Slack post). While the database is unreachable, a process gives
up its lease once the last `lease_until` it wrote has passed. If no harness was ever launched, the new owner launches it. A run
taken over 3 times from a process that died holding it (it keeps crashing the process,
or panicking in it) is given up by the reaper. Its harness may still be running, so the
reaper doesn't end it: it queues it again with the cancel flag and an `abandoned:` error.
The next attempt stops the harness it finds, removes the turn's credential files and logs
out its tailnet device, and the run ends `failed` with that error (a harness found already
finished gives its answer). If the sandbox can't be reached, the retry cap ends it. If that
attempt also loses its process, the reaper fails the run at once; a takeover of a run its process released
on shutdown (`Release` clears `owner`) doesn't count and is never refused, so deploys
never fail a turn. The reaper runs with the scheduler and also deletes stale Slack dedupe
rows and setup links. A panic outside an HTTP request is logged rather than left to end
the process: a turn that panics lets its lease lapse, as if its process had died.
If its pid is alive, reattach and tail `out.jsonl` again from the start (events already
stored are skipped); if `exit` exists, finish
parsing and finalize; if neither (sandbox lost or restarted), retry: resume the harness
session (the id is in `out.jsonl`, Claude's is pre-assigned) with "You were interrupted;
check what was already done before redoing anything, then continue." Retries happen only
for infrastructure failure, and not when a service refuses Tahoma's account there
([problems.md](problems.md#retries)), up to 3 attempts with backoff, counted by claims: an attempt
that reattaches to a harness still running counts too. A harness that exits non-zero, or hits
the revision's time limit, fails the run without retry and says so in the thread.

**Files and pinning.** A coworker's own files are part of its revision, in the formats
other agent tools read, so it can leave Tahoma as a folder: `AGENTS.md` (the
instructions), `SOUL.md` and skills (`skills/<name>/`, Agent Skills). `SOUL.md` and
`AGENTS.md` open the instructions block, with how the coworker works and what it has (its
harness and model, repos, SageOx, the other coworkers in Slack). The block is prepended to the prompt when a session
starts, or when it differs from the block the conversation last got (a hash of it is kept
with the conversation): after a revision change, which its first line names, and after a
deploy that changes its wording. Skills cannot go in a prompt, since a harness loads
a skill's body only when it uses it, so bootstrap installs them where each harness looks
for a user's own skills (`~/.claude/skills`, `~/.agents/skills`), in sandboxes with a home
of their own. When the set changed it replaces all of Tahoma's folders; otherwise it keeps
them and installs again only a skill whose folder is missing or not Tahoma's. A folder
Tahoma did not install that is named like a skill of the revision is replaced, since the
harness would read it instead; other folders Tahoma did not install are left alone. A
sandbox holds one set of skills: when turns under two revisions overlap, both see the
skills of whichever bootstrapped last. Harness, model, mode, limits and
connections come from the pinned revision.

**Memory.** [Topic notes](tools.md#topic-notes) are saved directly in Postgres.
A coworker reads its own current notes and history on demand. A bounded maintenance
worker archives superseded revisions in either scheduling mode, independently of turns.

`$TAHOMA_HOME/memory` is a git repo in the sandbox (history for free). After each
turn Tahoma commits it and copies it into `files` (per-coworker lock). A fresh sandbox is
seeded from the last successful backup in `files`, and the dashboard never wakes
a sandbox to show a file. All of a coworker's conversations share it, and a resumed session
can go by what it read in earlier turns. So each turn records memory's files and their
checksums (`runs/<id>/memory.sum`) before its prompt is built, and when another
conversation had a turn after a conversation's previous turn began, that conversation's
next turn is told which files changed or were removed since that turn's record.

**Alert.** A revision may list Slack bot ids (`alert_bots`) and an IAM role (`aws_role`).
The dashboard sets them; no tool does, though `rollback` restores an older revision whole,
these included. A revision with a role must set `max_runs` to 1: a coworker's runs share
one sandbox, and a run beside the alert's run could read its credential. `Claim` holds
that limit against every other run that may have a harness in the sandbox (running, or
an older one waiting to retry), and takes the lowest `max_runs` among the coworker's
current revision, the run's own and those runs', so an edit or a rollback does not lift
it under a run that started with it. A message with a listed `bot_id` that mentions the coworker
starts a run with `trigger=alert` in the message's thread. Slack may deliver the mention
as `message` (subtype `bot_message`, no user, for a webhook) or as `app_mention`; either
starts the run and a `slack_events` row keyed by coworker, channel and message ts drops
the other. An alert has a peer's authority. When such a run launches and its revision
names a role, Tahoma calls STS `AssumeRole` as its own identity for one hour and adds
the credential to that launch's environment, after bootstrap, whose environment is
hashed and reused. Tahoma does not store the credential (the session transcript it
copies after the run is not scanned, so one the run printed is in that copy): a retry
assumes the role again, and a
process that takes the run over cannot scan for its value (§8). A run that is not an
alert never asks STS. A failed `AssumeRole` does not fail the run; the prompt says there
is no AWS access. This is the only path by which a sandbox gets a credential that is not
a stored secret.

**Cron.** `schedule` tool or dashboard. The scheduler ticks every 15 s; after downtime it
fires only the latest missed occurrence; it skips a fire while the coworker is paused or
the schedule's previous run is unfinished. Every process runs the scheduler. A fire is
claimed by moving `last_fire` from its old value and advancing its `schedule_fires` row
(`due` → `claimed` → `enqueued` or `skipped` with reason `paused`/`busy`) in the same
transaction, so one process handles it, skipped fires are distinguishable from lost ones,
and a failed enqueue rolls back and leaves the fire due for the next tick. The cron fields match the
schedule timezone's wall clock: a local time fires once on each day it exists, at its
first occurrence on a fall-back day and at the first instant after the gap on a
spring-forward day. A cron or timezone that doesn't parse is logged once. The `schedule`
tool refuses a cron that fires less than 5 minutes apart, a prompt over 8,000
characters, and a channel id over 64 bytes. Each fire that posts opens a new thread in the schedule's channel. Its
prompt says to answer `NO_REPLY` when there is nothing worth posting; an answer with
`NO_REPLY` on a line of its own posts nothing, whatever its other lines say, as a watch
turn's does.

**Check-backs.** `check_back` saves a conversation's one check-back, 5 minutes to 24 hours
away; a new call replaces it. It refuses a note or until holding a credential, and makes its
change under the calling run's row lock only while that run holds its MCP token, is running
and isn't cancelled. The scheduler, at the same tick, deletes each due row and queues a
`check_back` turn in its conversation in one transaction, so one process fires it, once, and
a failed enqueue leaves it due. The turn resumes the conversation's session with `Done when:
<until>` and the note as its message, on the request (`root_run`) of the run that set it; a
`dev:` trigger user of that run or of its schedule's creator passes on, so `aws_credentials`
refuses the turn as it refuses the run that set it. When what started that request can no
longer start turns (the current revision's `alert_bots` no longer lists an alert's sender,
or `watch` a watched message's channel, or its schedule is deleted or disabled), the row is
deleted and no turn queued. An answer that is only `NO_REPLY` posts nothing while the
conversation has another check-back to come (saved, or its turn queued), and "I've stopped
checking back on this." without one. A conversation's `check_back` turns since its last
`human` turn are capped at `max_app_turns`. `Server.Cancel` (Slack's stop button, the
dashboard's Cancel) deletes the check-back the cancelled run's request set, then cancels
that request's queued `check_back` turns, which a concurrent fire's queued turn is among.
See [Checking back](tools.md#checking-back).

**Webhook.** `create_webhook`, only in a turn a manager started, proposes a webhook (name,
instruction, optional channel; at most 50 per coworker): like the other changes that widen a
coworker's reach, it exists only once the person confirms on a private link, since the
turn's token sits in a sandbox others can run code in. Confirming makes it at `POST /hooks/{id}`, with a
48-hex key sealed in `secrets` as `webhook/<id>` (never in a turn's environment). The handler answers 413 for a body
over 256 KiB before it looks the id up, then the same 401 for an unknown id, a missing key
or bad auth (`Authorization: Bearer <key>`, or `X-Hub-Signature-256: sha256=<HMAC-SHA256(key, body)>`,
both compared in constant time), 409 while the coworker is paused, and 429 with
`Retry-After` once the webhook started 120 turns in the hour or 10 of its turns wait to start.
The delivery claim, the counts, the conversation and the run's insert share one transaction
that locks the webhook's row and shares its coworker's (`acceptWebhook`), with no second
connection: parallel calls can't pass a limit, and deleting, renaming or pausing the coworker
either waits for a call or is waited for. A repeat is checked before the limits, so a retry
of a call already taken hears "duplicate". A delivery id (`Idempotency-Key`, `X-Idempotency-Key`,
`Webhook-Id`, `Svix-Id` or `X-GitHub-Delivery`) is held in `webhook_deliveries` for 24 h,
else the sha256 of a non-empty body for 10 min; a signed call is always its body, for 30
days, since the signature covers nothing else. A repeat answers 200 `{"status":"duplicate"}`.
Otherwise Tahoma enqueues a run in a new
conversation (`trigger=webhook`, user = the webhook's id), queued behind `max_runs` like
any other, and answers 202 `{"status":"queued"}` without waiting for it. The prompt is a
framing line, the instruction, then `<webhook_request>` with the safe headers and the body
(`&<>` escaped, so the payload can't close the fence; NUL and invalid UTF-8 replaced; cut
at 64 KiB of that text and marked).
Headers shown are `Content-Type`, `User-Agent` and any whose name holds `event`,
`delivery`, `topic` or `hook`, never one holding `auth`, `cookie`, `signature`, `token`,
`secret`, `key` or `password`; at most 20. Outsider text drives the turn, so it has no
person's authority: no turn of its conversation (`webhookStarted`, which fails closed) gets
management tools, `request_secret`, the tailnet, AWS grants or an alert's role, since a reply,
a peer's answer or a button press there runs on the same session. The coworker's sandbox and
memory are shared by all its turns, so this is not a hard boundary. Its answer posts as a cron's does: a new top-level message in the webhook's
channel unless `NO_REPLY`; with no channel, the dashboard only. The confirmation page shows
the person the key once (a dashboard recipient's link opens only for that signed-in
person), and confirming queues a turn in the asking conversation that gets it in
`runs/<id>/webhook-<name>.key` (`deliverWebhookKeys`, removed at turn end), never again. Keys are `hwk_` and 48 hex, a shape the leak scan masks wherever a turn prints one,
on every process, including the turn that made it. `delete_webhook` cancels its turns that
haven't started. The scheduler prunes
`webhook_deliveries` rows after 24 hours, or 30 days for signed bodies.

**Delegation.** `ask_coworker(name, question)` enqueues a run for B (`trigger=peer`,
`depth+1`, refused at depth 3, when B is already in the chain, after the turn's 5th ask, or
after the request's 10th: a request is a first turn and every turn, delegation and answer
it leads to, tracked by `runs.root_run`) and records an explicit `delegations` row in state
`asked`. The question becomes B's prompt, in B's sandbox and on B's conversation page, so one
that holds a credential the leak scanner knows (a secret of A's, a credential issued to A's
run, the turn's own token, or a token by its shape) is refused, as a Slack post that holds
one is, and A's run is flagged. It is refused and not masked: A is told in the same turn and
can ask again without the value, where a masked question would have B answer something A
never asked, and A would not know. So is a question whose title would hold one: the title
joins the question's lines, which can put together a credential held in pieces. A refused ask
counts toward neither cap. B's new
conversation is titled `from A: ` and the start of the question; B gets the question as asked.
A's turn ends. When `Store.Claim` starts B, the delegation transitions `asked` →
`answering` (moving to `delegated` if B calls `ask_coworker`, and preserving `child_run`
across `work_in` repo switches). When B's run ends — succeeded, failed or cancelled —
Tahoma enqueues a run in A's conversation with the outcome, once per ask: under B's
conversation lock, `returnToParent` guards and advances the `delegations` row
(`answering`/`delegated` → `answered` → `returned` with `return_run`, or → `failed`),
falling back to `returned.<run>` in `kv` only for in-flight pre-migration runs lacking a
`delegations` row. The answer is a turn of A's request in A's place: it has A's parent, depth and chain, so when A was itself
asked, its answer goes to whoever asked A. A turn of B's that asked someone else (C) in turn
returns nothing: C's answer continues B's request, and B's answer from that turn goes to A.
So A → B → C gets C's answer to B and B's final answer to A.

**Workspace, repos and SageOx.** Bootstrap (`internal/tahoma/bootstrap.sh`, idempotent)
runs when this Tahoma process has not bootstrapped the coworker's sandbox in the last 30
minutes, or the sandbox, its image, repos, skills or environment changed: restore memory,
clone each repo into a temp dir and rename (a half-clone is never kept) or fetch it, and —
when the coworker has an `oxt_` token — `ox config set disposable_machine on` and, for
OpenCode, `ox integrate install` (both only in a sandbox with a home of its own), and
`ox daemon start` in each SageOx repo. Each conversation gets a git worktree of every repo,
`conv/<conversation>/<repo>`. Turns run with `SAGEOX_TOKEN` and
`OX_SESSION_RECORDING=auto` (`disabled`, with `OX_SESSION_PUBLISHING=manual`, while the
dashboard's Settings page has recording off), so ox hooks record the session as the
coworker (`agt_…`). `CI`
is never set: it forces ox's ephemeral mode.

**Setup links.** Secrets (the `oxt_` token, model keys, connection keys) are never pasted
into Slack. A coworker without a token asks for it, and from Slack the manager who asked
gets a "Give Finch SAGEOX_TOKEN" link by DM — single use, for one (coworker, secret name),
30 min. The page does not sign the visitor in, so the link itself is the capability. On the
dashboard there is no link: a card in the manager's conversation has a field, answered over
their sign-in. Both are one question (`approval.go`): the value is checked before anything
is spent — for `oxt_` tokens Tahoma calls `GET /api/v1/auth/introspect` and requires an
attached coworker — and saved in the transaction that spends the question, so a failed save
leaves it open. The save wakes the coworker that asked. A rotated token restarts the ox
daemon on the next bootstrap.

## 7. Dashboard

TypeScript modules (`web/src/dashboard/` and the 3D Studio in `web/src/`) built with Vite into `internal/tahoma/web/` and embedded in the Go binary.
Vite names each built JS and CSS file after its content, so browsers may keep those for a year;
other embedded files, apart from pages (`private, no-store`), they check by ETag on each load.
Files gzip shrinks are sent gzipped (`staticFiles` in `web.go`).
Each dashboard page has its own module drawing from the JSON API; `lib.ts` has the shared
helpers, `nav.ts` the routing.
- **Overview:** coworkers with state (idle / running / queued), turns, failures and cost
  over the last 24 hours, credential flags, queue depth.
- **Coworker:** revision history with diff and rollback, conversations with their cost,
  schedules, secrets, sign-ins and connections, memory files, and its audit log.
- **Run:** live timeline over SSE — messages, tool calls with input and output, errors,
  retries, tokens and cost; raw events; cancel.
- **Chat:** talk to any coworker from the browser, same path as Slack.
- **Terminal:** a shell in an e2b coworker's sandbox, for debugging. The page's WebSocket
  (`/api/coworkers/{id}/terminal`) ends at Tahoma, which relays to envd, so envd's token,
  good for the sandbox's whole life, stays in tahoma. bash runs as the user turns run as,
  with none of the coworker's secrets in its environment. Opening and closing it are
  audited; the socket closing, or Tahoma shutting down, kills it. It keeps the sandbox
  up only while someone types: typing asks E2B, at most once a minute, for 12 more minutes
  with `connect`, which never shortens a time already asked for (a turn asks for 10 minutes
  the same way), and Tahoma closes the terminal after 10 minutes without a key, so E2B
  pauses the sandbox soon after.

## 8. What reaches the sandbox (and so the model)

| In the sandbox | Not in the sandbox |
|---|---|
| the coworker's `oxt_` token and the GitLab token ox's daemon fetches with it | Slack tokens, signing secrets, the config token |
| the GitHub token, as `GITHUB_TOKEN` and `GH_TOKEN` (git's credential helper reads it) | Composio / Pipedream / MCP connection keys (proxied) |
| the model key (`ANTHROPIC_API_KEY` / `CODEX_API_KEY`) — use a dedicated key with a spend cap — unless `TAHOMA_PROXY_KEYS` lists it: then the turn's token in its place, and Tahoma adds the key | Tahoma's database and `TAHOMA_SECRET_KEY` (except in the `local` sandbox, which shares Tahoma's environment) |
| a per-run Tahoma MCP token, dead when the run ends | other coworkers' anything |
| a one-hour AWS credential for the revision's `aws_role`, only in a run an alert started | Tahoma's own AWS identity (the task role), and the `aws_role` credential in any other run |
| one-hour AWS credentials for the revision's `aws` grants, in a file in the run's directory, once the run calls `aws_credentials`; removed when the run ends | the role of an account the revision grants nothing in |
| a single-use Tailscale key, spent logging in, in a turn of a thread a person let on the tailnet | Tahoma's Tailscale OAuth client, which makes those keys |
| a webhook's key, in a file in the run's directory during the first turn after confirmation (removed when it ends) | a webhook's key in any other turn or environment, and a calling service's headers whose names hold `auth`, `cookie`, `signature`, `token`, `secret`, `key` or `password` |

Leak scan: every event and every outbound Slack message is checked against the exact
secret values Tahoma injected plus known prefixes (`oxt_`, `oxp_`, `glpat-`, `ghp_`,
`gho_`, `ghs_`, `github_pat_`, `xoxa-`/`xoxb-`/`xoxp-`/`xoxr-`/`xoxe-`, `sk-ant-`, `tskey-`, `tat_`), an AWS access key id (`AKIA…`/`ASIA…`)
and an STS session token by the prefixes STS issues. A hit masks the value, flags the run and tells
the thread a human must decide whether to revoke; nothing revokes automatically. The
per-run Tahoma MCP token is masked but flags nothing, since it dies when the run ends. Some
credentials are issued to one run and stored nowhere: an alert run's AWS credential, a
provider's access token, a tailnet key, and what `aws_credentials` and
`google_access_token` write during a turn. The process that issues one keeps it in
memory, on a record of that run, until the run ends, a value that was replaced included.
Every scan that process does for the run reads the record: of the turn's events and
answer, of the answer posted to Slack, and of what the run's tools show to people (an
`ask_choice` question, a DM, a posted file, a status card). The record is one process's
own. A process that took the run over, or that serves a tool call of a run another
process works on, knows only what it issued itself: of the rest it catches an AWS key id
and session token by shape, and the secret key, which has none, not; that key is useless
without the other two. The reaper drops the record of a run that is no longer queued or
running, so none outlives its run.
The copies Tahoma keeps of a sandbox (a session, the memory files) are outside the
scan, so a temporary key id and a session token are masked in them by the same shapes
and the copies are sealed in Postgres under `TAHOMA_SECRET_KEY`.

## 9. Not in v1

Mid-turn approvals; OpenTelemetry export; Slack streaming replies; an egress proxy
that substitutes credentials; per-run GitHub App tokens; Socket Mode; merging several
queued messages into one turn.

## 10. What the reviews changed

Second review (of the code), fixed: the dashboard API is always behind a token (sandboxes
share its listener); `request_secret` needs a manager and refuses redirecting variables;
Slack users are managers only when listed; Docker secrets no longer on the command line;
every sandbox call has a deadline; a retry that finds the harness still running keeps its
token and attempt; cancel/timeout escalate to SIGKILL and never retry; large output is
read fully before finishing; memory sync never wipes Tahoma's copy on a failed archive;
replies and delegation returns happen before a run is marked done and are idempotent;
cancelling a queued delegated run tells the asker; delegation ping-pong is bounded.

First review (of the design):

Detached turns + tail (a crashed Tahoma no longer leaves a second harness running when it
retries); boot-id ownership instead of leases (one process can't steal from itself);
retry only on infrastructure failure; pre-assigned Claude session ids; provider
keepalive; ordering by earliest unfinished run; instructions per session instead of a
shared file; memory copied out of the sandbox; cron catch-up and overlap rules;
delegation depth/cycle limits and failure return; connection keys proxied; model key
named; leak scan on exact values and outbound Slack; one Slack endpoint routed by
`api_app_id`; mention/DM/owned-thread routing; persona fallback cut.
