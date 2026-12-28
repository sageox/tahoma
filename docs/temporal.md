# Run Tahoma with Temporal

With `TAHOMA_SCHEDULER=temporal`, each conversation has a Workflow that
runs one turn at a time. Messages, scheduled jobs, reminders, helper replies
and background checks can all wake a conversation. The harness still chooses
tools and works in the coworker's sandbox. PostgreSQL stores private inputs,
grants, session data, delivery receipts and the results people see.
Installations using the default PostgreSQL scheduler keep their existing runners.

[Coworker dreaming](dreaming.md) uses a dedicated Worker and task queue.
Run `tahoma dream-worker` alongside `tahoma serve` to process enrolled
sources. Enabling Temporal alone never starts batch inference.

## Start a new installation

Run `./setup.sh --temporal` or `just up --temporal`. Later starts use `just up`.
Setup saves the Compose overlay, a unique deployment label and a separate
Temporal persistence password in the private `.env`. Use `--no-start` to
configure now and start later. The [local UI](http://127.0.0.1:8233) binds to
loopback. Keep `compose.temporal.yaml` in `COMPOSE_FILE` across restarts.

Startup installs Temporal's schemas and registers the namespace. Tahoma
starts two Go SDK Workers per replica. The clock probe verifies an Update, a Query, a timer and an
Activity that writes a uniquely keyed receipt. The dashboard can respond before scheduling is ready.
`just temporal-smoke` repeats the check without creating any user work.

## Ownership and delivery

```mermaid
flowchart LR
    API[Dashboard and tools] -->|Private input and grants| DB[(Tahoma application database)]
    API -->|Apply or query by ID| T[Temporal Service]
    T <-->|Timers and short calls| W[Clock Worker]
    W -->|Check permissions and commit jobs| DB
    DB -->|Committed conversation and turn IDs| L[Turn relay]
    L -->|SignalWithStart| T
    T <-->|Conversation Workflow and turn Activity| R[Conversation Worker]
    R <-->|Lease, session and outcome| DB
    R <-->|Run or reattach| H[Sandbox and harness]
    T --> P[(Temporal persistence)]
```

* **Workers.** Schedules, reminders, watches, sandbox removals, in-turn
  waits and the probe use `tahoma-v2-<deployment>-clock`. Conversations
  and backup repairs use `tahoma-v2-<deployment>-conversation`. This leaves
  capacity for short calls even when every turn slot is busy. All replicas
  use the same pair of queues.
* **State.** The Workflow keeps the rule, pinned calendar version, revision,
  cursor, next UTC time, opaque action reference and unresolved delivery.
  After downtime it first settles any outstanding offer, then considers only
  the latest missed instant. Elapsed intervals follow scheduled time. Resume
  resets the anchor. Recurring intervals have a five-minute minimum. Reminders
  accept 5–1,440 minutes, with zero to cancel.
* **Edits.** Each command carries a unique ID, input digest, expected revision
  and expiry. The owner allows one outstanding change and retains up to 128
  decisions for ten minutes after settlement across Continue-As-New. An
  accepted Update can still be pending. On timeout the caller sees whether
  acceptance was confirmed. In either case inspect the command ID before
  submitting a new one. Schedules and reminders are read by exact Workflow
  ID. Schedule lists page through application references in groups of 100
  with up to eight concurrent Queries.
* **Admission.** Tahoma stores private inputs, grants, queue writer authority,
  jobs and receipts. A recurring delivery key combines deployment, schedule ID and
  UTC instant. A reminder key combines deployment, conversation and a unique
  reminder ID. Under that key, the application transaction returns an existing
  matching receipt first. Otherwise it checks authority, pause, expiry and
  overlap, then commits the decision and any job together. Lab work always
  requires a live lab grant. This protects queue admission. A job's outbound
  side effects need their own duplicate protection.
* **Schedule creation.** The `schedule` tool sends a `StartSchedule` Update to
  the conversation running the turn. It starts one `ScheduleOwnerV2` child
  on the clock queue and waits for the start event. The tool confirms the
  child's permit before reporting success. The child keeps its ID and runs
  independently across conversation cancellation or Continue-As-New.
  Existing clocks keep their IDs and need no migration.
* **Conversation delivery.** By default a [thread schedule](tools.md#recurring-updates-in-a-conversation)
  pins the conversation, coworker, channel and thread in the application database.
  The receiver locks the conversation and validates that destination before
  queuing a normal scheduled turn. A changed destination records `revoked`
  for the occurrence. Separate dashboard schedules can reuse their latest
  dedicated conversation. Separate Slack posts still start new threads.
  The [status view](tools.md#checking-scheduled-work) reads the latest admitted
  run and reply, independent of the clock's cursor and skipped occurrences.
* **Replacement and Stop.** A replacement withdraws any unresolved previous
  offer through a withdrawal Activity. Whichever transaction committed first determines
  the outcome. Replacement alone leaves already queued work intact. Stop also
  revokes the request's existing reminder grants and cancels queued follow-ups.

The clock Worker uses the Go SDK defaults for concurrency and polling. A separate
five-connection database pool serves scheduling Activities. At most four
admissions run concurrently and start at up to ten per second per replica.
Excess attempts retry with staggered delays. Permission changes, withdrawals
and expiry bypass the admission limit and have higher priority.
An attempt gets 30 seconds.
Retry delays grow from one second to one minute. The delivery budget includes
time waiting on the queue and ends at 210 seconds or the offer deadline.
Control gets 90 seconds.
An unresolved owner waits and retries with the original key and deadline.
Admission expires at the earlier of the next occurrence and seven days from
the offer. After expiry only settlement is possible. A digest mismatch or a
missing receipt seven days after the deadline requires investigation.
Receipts are retained for at least 14 days.

## Always-on conversations

One `ConversationWorkflow` owns each conversation, including human replies
to a helper. Its ID is `tahoma-v2-<deployment>/conversation/<id>`. It can
wait for days or weeks without scheduling a timer, holding a Worker slot
or checking PostgreSQL for another message. A configured time limit on a
single harness turn still applies.

1. The transaction that creates a run publishes its conversation and run
   IDs through PostgreSQL `NOTIFY`. A relay sends the IDs in a
   `TurnRequested` Signal with `SignalWithStart`. The Workflow queues the
   IDs and filters duplicates. A normal message needs one
   `RunConversationTurn` Activity.
2. The Activity claims that exact run under the coworker's concurrency and
   access limits. If an earlier run or a `work_in` continuation must go
   first, it returns that ID to the Workflow. A busy sandbox or a retryable
   failure uses Temporal Activity retry backoff. The Activity heartbeats
   as it renews its lease. The lease generation fences a displaced attempt
   from writing a reply.
3. A replacement Worker can reattach to a surviving harness. Closing tool
   access and saving an encrypted delivery checkpoint happen in one write.
   A replacement can finish the reply, usage accounting and backup requests
   even if the sandbox disappears. The final commit clears the checkpoint.
   A retry after that reads the recorded result. Before the checkpoint,
   losing both the harness and its sandbox can require repeating model calls.
   External tool effects still need their own duplicate protection.
4. `ask_coworker` creates a conversation per helper. For a
   [group of questions](tools.md#asking-several-coworkers), the last
   result and the single return run commit together. That run wakes the
   parent through the same signal path.
5. Between turns, the Workflow drains incoming signals and uses
   Continue-As-New only when Temporal recommends it. It carries pending IDs,
   recent completions and any outstanding refill across that boundary.
   The pending window holds 512 IDs. When a burst exceeds the window,
   `RefillTurns` recovers the remaining committed work in pages.

One PostgreSQL session holds an advisory lock and subscribes before scanning
unfinished runs. At startup or after connection loss it sends one batch per
conversation. A failed handoff retries only the affected conversation.
PostgreSQL holds the private prompt, files, harness output and credentials.
Conversation history contains IDs, safe outcome codes and control state.

Use Tahoma's Stop control for a single turn. It revokes work through the run
and grant checks. Deleting a coworker submits batches of conversation IDs to
Temporal. The deletion rolls back if Temporal cannot accept the cleanup.
Each cleanup checks that the deletion committed before cancelling the owners.

**Upgrading from the polling preview.** This build changes the signal and
Workflow history formats and removes `runs.turn_wake_at`. Use a fresh
application database and Temporal deployment for the preview, or drain
work and retire the previous owners before deploying. Keep a backup of both
stores. Mixing old and new Workers on these queues is unsupported.

### Recovering workspace backups

The runner saves memory, supported sessions and any configured
[`workspace_files`](sandboxes.md#workspace-backups) before finishing a turn. A replacement
sandbox restores eligible files before setup. When a successful turn misses
a recoverable save on a provider
supporting lookup by name, a `WorkspaceSnapshotWorkflow` child waits 30
seconds and retries the missing transfer. It checks the current sandbox
ID, revision, session and other work before lookup and again when saving.
A provider can resume an existing workspace during lookup. Tahoma skips
replaced or busy workspaces and never calls Remove during this repair.
A failed Activity has up to five attempts within ten minutes. Inspect
`<conversation-workflow-id>/snapshot/<run-id>` for the outcome.

## In-turn waits

With [Temporal configured](configuration.md), any coworker can
[wait inside a turn](tools.md#waiting-in-the-current-turn). The MCP handler
starts one [standalone Activity](https://docs.temporal.io/standalone-activity)
per call. Temporal holds the delay before dispatch, so the Activity uses a
Worker slot only long enough to return `elapsed`. The requesting Tahoma
runner remains occupied throughout. Each call uses a fresh opaque Activity ID
and sends no prompt, credential or run data to Temporal.

* With Temporal scheduling the shared Worker always registers `TurnDelay`,
  even on replicas that hide the tool. With PostgreSQL scheduling, enabling
  waits starts only an Activity Worker on `tahoma-v2-<deployment>-turn`.
  PostgreSQL keeps ownership of schedules and reminders.
* Tahoma checks the remaining turn time and any earlier request deadline.
  It reserves two seconds for startup, five for dispatch and
  execution, and two for cleanup or the reply. Each attempt gets two seconds
  with one retry after a second. The total Activity timeout includes the delay.
* A replacement Worker can finish a pending wait while the MCP connection
  stays open. A disconnect or Stop requests cancellation. Late completions
  have no side effects. Look up the Activity ID from the `Temporal wait started`
  log entry to inspect the result in Temporal.

During a rolling upgrade, set `TAHOMA_TURN_WAIT=false` until every replica
on the shared queue registers `TurnDelay`. Confirm the service supports
standalone Activities with Start Delay and monitor occupied runner slots.
To roll back, disable new waits and let open requests finish or cancel them
before removing the handler.

Check the tool timeout in the harness and any proxy before relying on long
waits. For example, [Codex](https://developers.openai.com/codex/config-reference/)
defaults to 60 seconds per MCP tool call and [Claude Code](https://code.claude.com/docs/en/env-vars)
defaults to 60 seconds per HTTP MCP request. A client can disconnect before
the Activity finishes even when the turn has plenty of time left.

## Operate the Worker

For an external service, configure the [Temporal settings](configuration.md)
on each serving replica. Give each installation an exclusive namespace or unique
deployment label, including restored copies. Obtain the cluster ID and
namespace ID from the trusted service operator and configure their joined
value as `TAHOMA_TEMPORAL_TARGET`. Use mutual TLS outside a trusted private
network. Treat permission to run or update Workflows in the namespace as
privileged access. Start `tahoma serve` on each replica. Each process polls
the same queues, so any replica can replay a Workflow and execute its next
Activity. Run multiple replicas for redundancy.

On first start, Tahoma binds the database to the selected scheduler and, in
Temporal mode, the deployment label and cluster identity. Keep those settings
consistent across restarts. Use a fresh database to start with a different
scheduler. Back up both the application and Temporal persistence volumes
and preserve the identity pin. The application database alone cannot restore
timers. `just temporal-down` stops the optional services and preserves data.

For local operations, use the CLI in the running Tahoma container.

```bash
scheduler() {
  docker compose exec -T tahoma /usr/local/bin/tahoma-entrypoint.sh scheduler "$@"
}
scheduler status
scheduler smoke
scheduler inspect schedule 42
scheduler inspect check_back 27
scheduler inspect conversation 81
```

`status` verifies service identity. `smoke` runs a short Workflow on the conversation
queue before checking the clock Worker and receipt path. It needs no free turn
slot and creates no user run. If the conversation check fails, check that
`tahoma serve` is polling the deployment's `-conversation` queue.
`inspect` returns the exact owner's revision, cursor, next wake, pending key,
recent command outcomes and safe error class. For a conversation it shows the
phase, current and last run IDs, last result, pending count and overflow flag.
Times are Unix seconds.

If an operator terminated a conversation or its owner failed after accepting
a signal, run `scheduler redrive conversation 81` with the affected ID.
This requests a refill from unfinished runs and can restart a failed owner.
It never creates a new user message. Check `scheduler inspect conversation 81`
and the run outcomes to verify progress. A successful command confirms the
request reached Temporal.

Run `scheduler smoke` every minute from your monitoring service and alert
when the probe has no successful receipt for two minutes. The probe checks
both Workers. Monitor relay warnings, pending delivery age, clock lag and
queue depth separately. Check `docker compose logs tahoma temporal` for
disconnects. During a Temporal outage, PostgreSQL can still accept incoming
messages. New turns wait for the original Temporal target and compatible
Workers to recover.

| Failure | What remains available | Recovery |
| --- | --- | --- |
| Admission blocked | The Worker can still handle Queries, edits and withdrawals. | Check database locks and pending Activity age. A retry uses the same key. |
| All Tahoma replicas stopped | Temporal retains timers and queued work. Queries and Updates need a running Worker. | Restore a compatible Tahoma build and inspect receipts before retrying a command. |

## Sandbox removals

Deleting a coworker records a removal for each of its sandboxes. With `TAHOMA_SCHEDULER=temporal`, each one runs as a Workflow, so a Tahoma restart or a slow provider cannot lose it. The Worker runs inside `tahoma serve`, beside the database the removal step writes to.

| Name | Value |
| --- | --- |
| Task Queue | The scheduler's shared queue |
| Workflow | `TahomaSandboxRemove`, ID `sandbox-remove/tahoma-v2-<label>.<database deployment ID>/<intent key>` |
| Activity | `SandboxRemoveStep` |
| Input | `SandboxRemoveRef` with `key` |

Treat these names and the `key` field as persisted contracts, like the scheduler's. The Worker allows four concurrent removal calls per process. The Workflow retries Remove with backoff. After success it sleeps through the hold period, removes again if the sandbox reappeared, then ends.

To see one, search the UI for the Workflow type `TahomaSandboxRemove`. Each attempt is an Activity; failures show a fixed message. The cause is in Tahoma's log and the removal's `error` field.

If Temporal is down, nothing is lost. The intent stays in PostgreSQL and the reaper retries it, then hands it back to Temporal when the Worker reconnects.

## Background status checks

With `TAHOMA_SCHEDULER=temporal`, coworkers get `poll_system` and `cancel_poll` by default. Use `schedule` for recurring work such as finding new pull requests. Use `poll_system` for a GitHub Actions run attempt, [pull request merge or issue closure](tools.md#watching-a-pull-request-or-issue), or [several conditions with one follow-up](tools.md#waiting-on-several-github-changes). Set `TAHOMA_POLL_SYSTEM=false` to disable watches while keeping schedules and reminders available.

The scheduler smoke check verifies both Workflow queues and the database without making a GitHub request.

Give the coworker a `GITHUB_TOKEN` with the corresponding Actions, Pull requests or Issues read permission on the target repository. Tahoma resolves its current secret, a global secret or a permitted host environment variable in that order. See [tool arguments](tools.md#watching-a-github-actions-run).

```mermaid
sequenceDiagram
    participant A as Original turn
    participant W as PollSystemWorkflow
    participant G as GitHub
    participant Q as Tahoma queue
    A->>W: poll_system with one fixed target
    W-->>A: accepted and watch ID
    Note over A: Free to finish or take other work
    loop While pending and before timeout
        W->>G: CheckStatusActivity reads target status
        G-->>W: Normalized status
        Note over W: Durable timer only on pending or cooldown
    end
    W->>Q: CallbackActivity invokes resume_agent
    Q-->>W: Committed delivery receipt
    Note over Q: One follow-up turn if still authorized
```

The clock Worker runs `PollSystemWorkflow` and its Activities. Only the check Activity calls GitHub. An outage never starts a fallback reminder.

`PollCompoundWorkflow` checks two to four targets sequentially, remembers
completed observations and honors provider cooldowns across the group.
History includes the match rule, target count, positions and normalized
results. The grant keeps the targets encrypted. Upgrade every clock Worker
before starting compound watches. Existing single watches keep their
Workflow and Activity names.

Temporal owns the wait. Tahoma uses its application database for authorization, Stop, the delivery receipt and the terminal run. No scheduler table stores a pending watch or its timer. The original turn token expires normally. Tahoma seals a narrow grant with its existing secret key. Keep that key stable and use the same credential sources on all replicas. Rotation or loss of GitHub access suppresses the watch. The checker rejects redirects and cannot send requests to agent-selected URLs.

Each replica allows four concurrent GitHub reads. Each service limits registration to one start per second on average with a burst of four. Set [the read budget](configuration.md) for shared provider quotas. A transport failure or server error can retry once. Provider cooldown uses a Workflow timer. Delivery retries independently for up to an hour. Only a committed receipt and its run can acknowledge admission. The run may still fail to send its reply.

### Inspect and drain watches

- Filter by `WorkflowType IN ("PollSystemWorkflow", "PollCompoundWorkflow")` in the configured Temporal namespace. The Workflow ID ends in `/poll/<watch_id>`. Keep history longer than the 48-hour start retry window. A running watch can have a timer or an outstanding Activity.
- Distinguish the check outcome from `Delivery`. On `unconfirmed`, look up the application receipt before taking any action. For example, bind the watch ID to `$1` in `SELECT result, resume FROM delivery_receipts WHERE request_key = 'poll/' || $1`. For `queued`, `resume` is the original callback run ID. Inspect that run for the user-facing reply. Receipts expire after 14 days.
- The `poll_status` tool reads the committed receipt first. For a watch without a receipt it uses the `PollProgress` Workflow query. A failed query returns `unknown`. Neither path starts a provider check.
- Monitor poller availability, pending Activity age, throttles and callback latency. Size runner capacity for simultaneous completions. A caller can use `cancel_poll` even during an outage. The local Stop decision blocks a subsequent callback.
- To stop accepting new watches, set `TAHOMA_POLL_SYSTEM=drain` on all replicas. Let live watches finish or cancel them. Check queued callback turns and unresolved receipts before disabling watches. Running `check_back` reminders remain independent.

The live tests below use PostgreSQL, Temporal and a stub GitHub endpoint.

- `TestV2ThreadScheduleOSS` exercises the schedule tool, missed intervals, a turn in the original chat and the resulting status.
- `TestV2PollGitHubOSS` starts independent pull request and issue watches in a single conversation and checks both callbacks.
- `TestV2PollCompoundOSS` combines two conditions, retries the same request and verifies one follow-up. It checks history privacy and replays the Workflow.
- `TestV2PollOSS` starts a schedule and a watch on one Worker, then stops the Worker during a durable timer. The single runner answers an unrelated question in the same conversation. The test restarts the Worker, checks the single callback and replays the history.
- `TestV2PollLostReplyOSS` withholds the Activity reply after the callback commits. A replacement Worker retries delivery after the timeout. The test verifies one provider read, one receipt and one follow-up run.

## Verify changes

Run `go test -race -count=1 -timeout 20m ./...` without a Temporal Service.
With a disposable OSS server and namespace `tahoma`, run the live tests below.
The default address is `127.0.0.1:7233`. Use `TAHOMA_TEST_TEMPORAL_ADDRESS` to
override it. The normal Compose overlay keeps gRPC private.

```bash
TAHOMA_TEST_TEMPORAL=1 go test -race -count=1 -timeout 5m -v ./internal/tahoma \
  -run '^TestV2.*OSS$'
TAHOMA_TEST_TEMPORAL=1 TAHOMA_TEST_TEMPORAL_BURST=1 go test -count=1 -timeout 6m -v \
  ./internal/tahoma -run '^TestV2BurstOSS$'
```

The integration tests lock PostgreSQL scheduling tables during Temporal
delivery, replay live histories and exercise recovery after lost replies.
The separate load test measures 1,000 aligned owners on one replica, with
dashboard revision reads at 40 requests per second. It times a concurrent
withdrawal and checks for one admission per scheduled owner, a drain under
five minutes and at most 10% growth in dashboard p95 latency. Run it without
other load tests on the same host. The test starts the production
Worker in the same process as the dashboard after the backlog forms.
Repeat it on representative hardware before rollout. Keep the bundled
`zoneinfo_v1.zip` and its parser semantics for existing histories. Version
calendar changes and replay representative histories before upgrading.

## Design references

* [Temporal's always-on agent walkthrough](https://temporal.io/blog/the-durable-execution-behind-always-on-agents) and [briefing agent sample](https://github.com/temporal-sa/always-on-agents) informed the separation of recurring work, conversation turns and workspace recovery. Tahoma passes committed run IDs between these parts.
* [Temporal Agent Kit](https://github.com/temporalio-labs/temporal-agent-kit) and [Temporal's chat agent example](https://github.com/temporal-sa/temporal-demo-advanced-ai-agent) informed the single conversation owner, wake signals and bounded Workflow history. Tahoma's existing harness still chooses and runs tools.
* The [incident agent example](https://github.com/temporal-sa/temporal-langchain-incident-demo) illustrates longer-running agent work. In Tahoma a delegated turn runs in its own conversation. The parent can pick up the answer even after a restart.
