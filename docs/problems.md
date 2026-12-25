# Problems and alerts

When a turn fails, Tahoma works out whose move the failure is: its cause. Failures that share
a cause are one problem, and Tahoma tells people of each problem once, as Tahoma, instead of
once per failed turn. It says so again when the problem is over. A problem can also open when a
coworker's disk is nearly full, Tahoma [skips a memory backup](#skipped-memory-backups),
or turns stop starting.

## Causes

A cause is `owner/service/kind`, such as `upstream/anthropic/billing`. Each failed turn's is in
`runs.cause`.

| Owner | Means | Kinds | Told to |
|---|---|---|---|
| `upstream` | a service Tahoma depends on: a model provider, a sandbox provider, Slack | `billing`, `auth` (Tahoma's account there); `outage`, `rate_limited` (may pass on their own) | `TAHOMA_MANAGERS` |
| `tahoma` | Tahoma, or the infrastructure it runs on | `outage` (the nitro cluster), `stalled` (a coworker's queue), `abandoned` (Tahoma stopped working on a turn several times), `orphaned` (`tahoma/sandbox/orphaned`: [a deleted coworker's sandbox](sandboxes.md#deleting-a-coworkers-sandbox) Tahoma has not been able to remove for 24 hours), `errors` (`tahoma/unrecognized/errors`: [failures Tahoma doesn't recognize](#failures-tahoma-doesnt-recognize)) | `TAHOMA_MANAGERS` |
| `coworker` | one coworker's setup, sandbox or own key | `config` (its setup.sh, its harness settings, its Slack channel), `disk_full`, `disk_low` ([its disk nearly full](#disk-warnings)), `oom` (its sandbox ran out of memory), `model` (a model the provider doesn't have), `billing`, `auth`, `rate_limited` (its own key) | the person who created it, when a Slack user did; otherwise `TAHOMA_MANAGERS` |

A failure Tahoma doesn't recognize, or one of the turn's own work (a timeout, an agent that
gave up), has no cause. Its thread is told, as before; such failures open a problem only when
they hit several coworkers at once ([below](#failures-tahoma-doesnt-recognize)).

Tahoma finds a cause where the error is made:

- **A model provider's error.** claude-agent-acp names the kind of its errors (`errorKind`:
  `billing_error`, `authentication_failed`, `rate_limit`, `overloaded`, `model_not_found`, …), and
  Tahoma's relay writes it on the turn's error. For an agent that names none, Tahoma reads the
  error's text: Claude Code's wording ("Credit balance is too low", "Invalid API key"), and the
  error types and codes Anthropic and OpenAI document (`rate_limit_error`, `overloaded_error`,
  `credit_balance_exhausted`, …). A refusal of the coworker's key is the coworker's own when it
  signs in with a secret of its own, and Tahoma's account's when it uses Tahoma's key.
- **A sandbox provider's error.** Its HTTP status: 5xx is an outage, 401 or 403 auth, 402
  billing, 429 a rate limit. A 404 is a sandbox the provider no longer has, which the next
  attempt replaces, so it has no cause. Errors of the nitro cluster are Tahoma's.
- **The sandbox's own output and cgroup OOM counters.** `No space left on device` is a full
  disk; `setup.sh failed` is the coworker's setup. An incremented cgroup `oom_kill` counter
  between turn launch and a non-zero uncancelled exit, a container terminated with `OOMKilled`,
  or explicit out-of-memory errors (`Cannot allocate memory`, `Out of memory`,
  `JavaScript heap out of memory`, `MemoryError`, `std::bad_alloc`) is `coworker/sandbox/oom`
  (bare `exit 137` without corroboration is not). Dedicated goal placements and ad hoc
  coworkers record `runs.cause = 'coworker/sandbox/oom'` without opening problems on the
  permanent coworker.
- **Slack refusing a coworker's answer.** `not_in_channel`, `channel_not_found` and `is_archived`
  are the coworker's channel; `token_revoked` and the like its app's token; `ratelimited` and
  Slack's own errors are Slack's.

## Telling people

Tahoma tells people of a problem at its first failure. An `outage` or `rate_limited` problem
may pass on its own, so Tahoma waits for its third failure with no success in between.

It posts in `TAHOMA_ALERT_CHANNEL`, as Tahoma's app, and tags the people whose move it is.
Tahoma joins a public channel itself; invite it to a private one. Without the setting, it
sends those people DMs. The message says what went wrong, how often and to which coworkers,
whose move it is, and links to the latest failed turn. Later failures update the message, or
each DM, rather than post again. Until a message reaches someone the problem isn't told, and
its next failure tries again.

A problem is over when something that would have hit it works again. A turn counts only if
it started after the problem's first failure, since an earlier one's calls may all have come
before:

- a coworker's own problem, at its next successful turn, except for disk and memory warnings;
- a model provider's problem, at a turn that succeeds on that provider, by a coworker on
  Tahoma's key; a sandbox provider's or the nitro cluster's, at a turn that succeeds there;
- Slack refusing a coworker's answers, at its next answer that reaches Slack;
- a stalled queue, once the coworker's turns start again;
- sandboxes Tahoma has not been able to remove, once each is removed or
  [forgotten](sandboxes.md#when-tahoma-cant-remove-one);
- a disk warning, at a sample that finds the disk under 85% full, or when the sandbox is
  replaced;
- a skipped memory backup, when Tahoma next saves the coworker's memory;
- failures Tahoma doesn't recognize, 30 minutes after the last one that joined it.

Tahoma then marks each message resolved and says what worked in its thread, once.

A failed turn's thread is still told, with a link to the turn in the dashboard. When its problem
is shared by the coworkers it hits, the message names it: "I couldn't finish this: Anthropic
refuses Tahoma's key: out of credit or over a spending limit. The people who run Tahoma have
been told." A scheduled turn whose problem has been told posts nothing in its thread.

## Retries

An attempt that fails because a service refuses Tahoma's account there (a `billing` or `auth`
cause) isn't retried: every attempt would be refused the same way, so the turn fails at once and
its problem is told sooner. Other failures to run a turn are retried as before, up to 3
attempts, a full disk among them: each attempt's resource sample removes idle checkouts first.

## Disk warnings

Each resource sample of an E2B or Nitro sandbox ([Disk, memory and
checkouts](sandboxes.md#disk-memory-and-checkouts)) is taken after it removes what idle
checkouts it can. One that finds the disk 90% full or more opens a `coworker/sandbox/disk_low`
problem, told to the coworker's owner before its turns fail; its message follows the percent.
It ends at a sample that finds the disk under 85% full, or when the sandbox is replaced: a turn
that works says nothing of the disk.

## Skipped memory backups

When the archive of `$TAHOMA_HOME/memory` exceeds 8 MB, Tahoma keeps the last good backup,
opens a `coworker/memory/over_limit` problem and alerts the coworker's owner once. Changes
since that backup could be lost if the sandbox is replaced. Until a backup succeeds, each
turn reminds the coworker to prune unneeded files or move logs and build artifacts out of
`memory/`. The turn itself can still succeed.

Open **Memory** to see the largest saved files and estimated backup size. It shows
the last good copy, which can predate the problem. Many small files and directory
entries can push the tar over the limit even when the contents are small.

Move generated output outside `memory/`. For an existing shared note, save the
text as a [topic note](tools.md#topic-notes) and retrieve that revision to verify it
matches the live file. Before removing the original, get approval, check for other
writers and confirm nothing needs its path. Keep scripts and unknown files intact.
Archiving a topic alone frees no space in `memory/`. A successful file backup
clears the problem.

[Automatic consolidation](tools.md#automatic-memory-consolidation) checks
repetitive historical reports locally by default. A signed-in dashboard operator
can choose a dedicated model inbox instead.
Tahoma verifies the originals in managed history, moves the folder outside
the backup and retries. The warning stays open if the backup still fails.

## Failures Tahoma doesn't recognize

A failure with no cause opens no problem of its own. When turns of 3 or more coworkers fail with
no cause within 30 minutes, as when a service Tahoma has no cause for goes down, they are one
`tahoma/unrecognized/errors` problem for Tahoma's managers. A failure joins it while that
holds, so one coworker failing on its own is told in its thread as before, and the problem ends
30 minutes after the last failure that joined it. Tahoma also looks every 15 seconds, so turns
that fail at the same moment, each finishing before the others' failures are saved, open it too. Like every alert, its message doesn't quote
the errors: it links to the latest failed turn and to the failed turns.

## Stalled queues

A queue can stop with nothing failing: a claim that fails every time, or a gate that holds a
coworker's turns. Every 15 seconds Tahoma looks for turns queued more than 10 minutes past
due, for a coworker with nothing running, while fewer turns run than a process has workers
(`TAHOMA_WORKERS`). Each such coworker has a `tahoma/queue/stalled` problem.

## Asking Tahoma

Mention Tahoma in an alert's thread, or anywhere, and ask what is broken. Its `list_problems`
tool lists the open problems and those resolved in the last day: Tahoma lists every
coworker's when a manager asks, and any other coworker lists the ones that hit it. Tahoma can
change its setup.sh or image with `update_coworker`, [grow a full Nitro disk](sandboxes.md#growing-a-nitro-disk-from-slack)
with `grow_disk`, [replace a sandbox](sandboxes.md#replacing-a-sandbox) with
`replace_sandbox` or ask for a key with `request_secret`. Tahoma's shared keys and its accounts at services are for whoever
runs tahoma.

The dashboard's overview lists the open problems for operators. A skipped backup links to
the coworker, since its turns can still succeed.

## What Tahoma can't tell you

Tahoma can't report its own outage: a stopped process, an unreachable database, or a load
balancer with no healthy target. Watch `GET /healthz`, which answers without sign-in, from a
monitor outside tahoma.
