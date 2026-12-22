# Run Tahoma with Temporal

PostgreSQL polling remains the default. With `TAHOMA_SCHEDULER=temporal`, one
Temporal Workflow owns each recurring schedule or conversation reminder slot.
The Workflow decides when to wake and which delivery is pending. Tahoma still
checks permission and commits jobs in its application database.
The same Worker runs `PollSystemWorkflow` for [background status checks](#background-status-checks).
These are enabled by default in Temporal mode so a coworker can keep answering
questions while a GitHub Actions run is in progress.

## Start a new installation

Run `./setup.sh --temporal` or `just up --temporal`. Later starts use `just up`.
Setup saves the Compose overlay, a unique deployment label and a separate
Temporal persistence password in the private `.env`. Use `--no-start` to
configure now and start later. The [local UI](http://127.0.0.1:8233) binds to
loopback. Keep `compose.temporal.yaml` in `COMPOSE_FILE` across restarts.

Startup installs Temporal's schemas, registers the namespace, starts a
dedicated Workflow Worker and verifies an Update, a Query, a timer and both
Activity queues. Each queue writes a uniquely keyed probe receipt. The
dashboard can respond before scheduling is ready.
`just temporal-smoke` repeats the check without creating any user work.

## Ownership and delivery

```mermaid
flowchart LR
    API[Dashboard and tools] -->|Private input and grants| DB[(Tahoma application database)]
    API -->|Apply or query by ID| T[Temporal Service]
    T <-->|Workflow tasks and timers| W[Isolated Workflow Worker]
    T -->|Delivery or control Activity| A[Workers in tahoma serve]
    A -->|Check authority and commit one receipt plus any job| DB
    A -->|Return committed result| T
    DB --> R[Existing turn and lab workers]
    T --> P[(Temporal persistence)]
```

* **Clock.** `ScheduleOwnerV2` and `PollSystemWorkflow` share the Worker on
  `tahoma-v2-<deployment>-clock`. The Compose Worker has only a Temporal
  network, an identity volume and Temporal
  settings. Its container has no application database credentials, Tahoma data
  directory or Docker socket. The local Temporal Service uses a separate
  PostgreSQL instance for history and timers.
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
  jobs and receipts. The normal v2 path never polls SQL schedule definitions,
  advances a SQL cursor, checks the old scheduler epoch or publishes through
  the v1 outbox. A recurring delivery key combines deployment, schedule ID and
  UTC instant. A reminder key combines deployment, conversation and a unique
  reminder ID. Under that key, the application transaction returns an existing
  matching receipt first. Otherwise it checks authority, pause, expiry and
  overlap, then commits the decision and any job together. Lab work always
  requires a live lab grant. This protects queue admission. A job's outbound
  side effects need their own duplicate protection.
* **Replacement and Stop.** A replacement withdraws any unresolved previous
  offer on the control queue. Whichever transaction committed first determines
  the outcome. Replacement alone leaves already queued work intact. Stop also
  revokes the request's existing reminder grants and cancels queued follow-ups.

Each `tahoma serve` replica has a five-connection delivery pool, four admission
slots on `-delivery` and one reserved slot on `-control` for permission changes,
withdrawals and expiry. Each replica starts up to 10 admission attempts per
second to protect dashboard traffic during recovery. Control work has its
own poller and does not share that rate limit. An attempt gets 30 seconds.
Retry delays grow from one second to one minute. The delivery budget includes
time waiting for a poller and ends at 210 seconds or the offer deadline.
Control gets 90 seconds.
An unresolved owner waits and retries with the original key and deadline.
Admission expires at the earlier of the next occurrence and seven days from
the offer. After expiry only settlement is possible. A digest mismatch or a
missing receipt seven days after the deadline requires investigation.
Receipts are retained for at least 14 days.

## Move an existing installation

Use a maintenance window. The preview used `TAHOMA_SCHEDULER=temporal` for
the database-coordinated scheduler. **On this version that value selects v2.**
Use `temporal-v1` to run the old implementation until cutover. A database
already bound to a writer rejects a different writer on startup.

1. Back up Tahoma and Temporal. Freeze edits, drain requests and stop all
   Tahoma replicas and old scheduler Workers. Retain the original settings.
   Keep the application database running. For a local polling install,
   `./setup.sh --temporal --no-start` prepares the overlay. For an existing
   preview keep its namespace, password and deployment label.
2. Build the new code. Keep the Workflow Worker available throughout the
   transfer. Run the following from the Compose project directory.

```bash
docker compose stop tahoma
docker compose build tahoma
just temporal-up
transfer() {
  docker compose run --rm --no-deps tahoma scheduler "$@"
}
transfer import stage
```

3. Stage fences legacy writes first, preserves IDs, disabled rules, last-fire
   times and pending reminders, and creates held owners. It compares each
   owner with the source snapshot. Verify the reported target and owner count
   against the backup and save the manifest hash. On an interrupted stage,
   repeat the command. Keep writers stopped if any owner cannot be verified.
4. Confirm using `transfer import "$MANIFEST"` with `MANIFEST` set to the
   reported hash. This releases owners, verifies the transfer and opens
   admission in the transaction that retires the old definitions. A crash
   after partial release leaves admission fenced. Repeat with the same hash.
   Before that transaction commits, `transfer import abort` returns authority
   to the old installation and permanently retires the staged deployment
   label. Restore the previous provider setting before restarting it.
5. Set `TAHOMA_SCHEDULER=temporal`, run `just up` and check `just temporal-smoke`.
   Verify representative enabled, disabled and pending owners before reopening
   edits. Never restart a legacy binary against an activated installation.

When retiring v1, keep its original Temporal target available. Run
`docker compose run --rm --no-deps -e TAHOMA_SCHEDULER=temporal-v1 tahoma scheduler cleanup`
against that target and repeat after five minutes. Verify that obsolete
registrations have closed. Keep v1 replay support through the history
retention and reset windows.

### Return to polling

Prefer a compatible Worker rollback for an application regression. To return
to polling after activation, freeze edits and run `transfer export stage` with
the receivers still online. Allow outstanding decisions to settle and repeat
until the command verifies all holds. Compare the target, count and hash.
Stop all Tahoma replicas, leave the Workflow Worker running, and run
`transfer export "$MANIFEST"` using the export hash. The transaction restores
current clocks and reminders, retires this deployment label and returns
admission to PostgreSQL. Set `TAHOMA_SCHEDULER=postgres` and run `just up`.
A subsequent import needs a fresh deployment label.

If the original Temporal cluster or a required owner is unavailable, keep
the installation paused until it can be verified. A backup of the application
database alone cannot reconstruct the clocks. Preserve both persistence
volumes and the identity pin. `just temporal-down` stops the optional services
without deleting data.

## Operate the Workers

For an external service, configure the [Temporal settings](configuration.md)
on both processes. Give each installation an exclusive namespace or unique
deployment label, including restored copies. Obtain the cluster ID and
namespace ID from the trusted service operator and configure their joined
value as `TAHOMA_TEMPORAL_TARGET`. Use mutual TLS outside a trusted private
network. Treat permission to run or update Workflows in the namespace as
privileged access. Start `tahoma scheduler worker` without database credentials
and `tahoma serve` with its normal application settings. Run at least two
replicas of each for redundancy.

For local operations, use the CLI in the running Tahoma container.

```bash
scheduler() {
  docker compose exec -T tahoma /usr/local/bin/tahoma-entrypoint.sh scheduler "$@"
}
scheduler status
scheduler smoke
scheduler inspect schedule 42
scheduler inspect check_back 27
```

`status` verifies service identity. `smoke` verifies end-to-end Worker routing.
`inspect` returns the exact owner's revision, cursor, next wake, pending key,
recent command outcomes and safe error class. Times are Unix seconds.
Run `scheduler smoke` every minute from your monitoring service and alert
when either probe has no successful receipt for two minutes. Monitor pending
delivery age, clock lag and application queue depth separately. Check `docker compose logs workflow-worker tahoma temporal`
for disconnects. An unavailable Temporal Service never triggers automatic
polling. Existing Tahoma jobs can continue. Restoring the original target and
compatible Workers lets timers and outstanding offers recover.

| Failure | What remains available | Recovery |
| --- | --- | --- |
| Admission poller stopped | Tahoma can still receive edits. The control poller can close an old key and apply a replacement. | Check the delivery queue age and let the poller restart. A retry uses the same key. |
| All Tahoma replicas stopped | The Workflow Worker still handles timers and direct authorized Temporal Queries. The dashboard, turn workers and delivery pollers are offline. | Restore Tahoma and verify the outstanding receipts before retrying any command. |
| All Workflow Workers stopped | Temporal retains timer events. An Activity already sent may still commit. | Restore a compatible Worker and inspect the original delivery key. |

## Sandbox removals

Deleting a coworker records a removal for each of its sandboxes. With `TAHOMA_SCHEDULER=temporal` (or `temporal-v1`), each one runs as a Workflow, so a Tahoma restart or a slow provider cannot lose it. The Worker runs inside `tahoma serve`, beside the database the removal step writes to.

| Name | Value |
| --- | --- |
| Task Queue | `tahoma-sandbox-<deployment>`, separate from the scheduler's |
| Workflow | `TahomaSandboxRemove`, ID `sandbox-remove/<deployment>/<intent key>` |
| Activity | `SandboxRemoveStep` |
| Input | `SandboxRemoveRef` with `key` |

Treat these names and the `key` field as persisted contracts, like the scheduler's. The Workflow retries Remove with backoff. After success it sleeps through the hold period, removes again if the sandbox reappeared, then ends.

To see one, search the UI for the Workflow type `TahomaSandboxRemove`. Each attempt is an Activity; failures show a fixed message. The cause is in Tahoma's log and the removal's `error` field.

If Temporal is down, nothing is lost. The intent stays in PostgreSQL and the reaper retries it, then hands it back to Temporal when the Worker reconnects.

## Background status checks

With `TAHOMA_SCHEDULER=temporal`, coworkers get `poll_system` and `cancel_poll` by default. Use `schedule` for recurring work such as finding new pull requests. Use `poll_system` for one GitHub Actions run attempt. Set `TAHOMA_POLL_SYSTEM=false` to disable watches while keeping schedules and reminders available.

For a rolling upgrade, update all clock Workers first so every Worker on the shared queue recognizes both Workflows. Deploy serving replicas with `TAHOMA_POLL_SYSTEM=drain`. Confirm that all replicas understand `poll_callback` and that the `tahoma-v2-<deployment>-poll` queue has pollers before removing the override. The scheduler smoke check covers the clock and delivery services only.

Give the coworker a `GITHUB_TOKEN` with read access to the target repository's Actions runs. Tahoma resolves its current secret, a global secret or a permitted host environment variable in that order. See [tool arguments](tools.md#watching-a-github-actions-run).

```mermaid
sequenceDiagram
    participant A as Original turn
    participant W as PollSystemWorkflow
    participant G as GitHub
    participant Q as Tahoma queue
    A->>W: poll_system with pinned attempt
    W-->>A: accepted and watch ID
    Note over A: Free to finish or take other work
    loop While pending and before timeout
        W->>G: CheckStatusActivity reads one attempt
        G-->>W: Normalized status
        Note over W: Durable timer only on pending or cooldown
    end
    W->>Q: CallbackActivity invokes resume_agent
    Q-->>W: Committed delivery receipt
    Note over Q: One follow-up turn if still authorized
```

The clock Worker runs the Workflow. Both Activities run on `tahoma-v2-<deployment>-poll` in `tahoma serve`, which holds the GitHub credentials and database connection. This queue also finishes watches started there before the upgrade. An outage never starts a fallback reminder.

Temporal owns the wait. Tahoma uses its application database for authorization, Stop, the delivery receipt and the terminal run. No scheduler table stores a pending watch or its timer. The original turn token expires normally. Tahoma seals a narrow grant with its existing secret key. Keep that key stable and use the same credential sources on all replicas. Rotation or loss of GitHub access suppresses the watch. The checker rejects redirects and cannot send requests to agent-selected URLs.

Each Worker allows four concurrent reads across eight Activity slots. Each service limits registration to one start per second on average with a burst of four. Set [the read budget](configuration.md) for shared provider quotas. A transport failure or server error can retry once. Provider cooldown uses a Workflow timer. Delivery retries independently for up to an hour. Only a committed receipt and its run can acknowledge admission. The run may still fail to send its reply.

### Inspect and drain watches

- Filter by `WorkflowType = "PollSystemWorkflow"` in the configured Temporal namespace. The Workflow ID ends in `/poll/<watch_id>`. Keep history longer than the 48-hour start retry window. A running watch can have a timer or an outstanding Activity.
- Distinguish the check outcome from `Delivery`. On `unconfirmed`, look up the application receipt before taking any action. For example, bind the watch ID to `$1` in `SELECT result, resume FROM delivery_receipts WHERE request_key = 'poll/' || $1`. For `queued`, `resume` is the original callback run ID. Inspect that run for the user-facing reply. Receipts expire after 14 days.
- Monitor poller availability, pending Activity age, throttles and callback latency. Size runner capacity for simultaneous completions. A caller can use `cancel_poll` even during an outage. The local Stop decision blocks a subsequent callback.
- Before a provider switch or rollback, set `TAHOMA_POLL_SYSTEM=drain` on all replicas. Let live watches finish or cancel them. Check queued callback turns and unresolved receipts before disabling the Worker. Running `check_back` reminders remain independent.

The live tests below use PostgreSQL, Temporal and a stub GitHub endpoint.

- `TestV2PollOSS` starts a schedule and a watch on one clock Worker, then stops the clock and Activity Workers during a durable timer. The single runner answers an unrelated question in the same conversation. The test restarts the Workers, checks the single callback and replays the history.
- `TestV2PollLostReplyOSS` withholds the Activity reply after the callback commits. A replacement Worker retries delivery after the timeout. The test verifies one provider read, one receipt and one follow-up run.

## Verify changes

Run `go test -race -count=1 -timeout 20m ./...` without a Temporal Service.
With a disposable OSS server and namespace `tahoma`, run the live tests below.
The default address is `127.0.0.1:7233`. Use `TAHOMA_TEST_TEMPORAL_ADDRESS` to
override it. The normal Compose overlay keeps gRPC private.

```bash
TAHOMA_TEST_TEMPORAL=1 go test -race -count=1 -timeout 5m -v ./internal/tahoma \
  -run '^(TestTemporalOSS|TestV2.*OSS)$'
TAHOMA_TEST_TEMPORAL=1 TAHOMA_TEST_TEMPORAL_BURST=1 go test -count=1 -timeout 6m -v \
  ./internal/tahoma -run '^TestV2BurstOSS$'
```

The integration tests lock the legacy scheduling tables during v2 activity,
replay live histories, interrupt an import and export back to polling. The
separate load test measures 1,000 aligned owners on one replica, with
dashboard revision reads at 40 requests per second. It times a concurrent
withdrawal and checks for one admission per scheduled owner, a drain under
five minutes and at most 10% growth in dashboard p95 latency. Run it without
other load tests on the same host. The test builds and starts the actual
clock Worker in a separate process with only Temporal settings.
Repeat it on representative hardware before rollout. Keep the bundled
`zoneinfo_v1.zip` and its parser semantics for existing histories. Version
calendar changes and replay representative histories before upgrading.

The `owner-delivery-recovery` version marker preserves the original delivery
loop for older histories. Version 1 adds interruptible recovery and version 2
keeps an empty owner alive through the last command's retry window. Stop
older clock pollers before starting a build that writes a newer marker.
Keep earlier branches until all older runs have closed or continued as new
and their retained histories are outside the replay and reset window.
The `owner-probe-receipt` marker keeps both Activity names available for
existing readiness probes. New probes verify a receipt on each queue.
