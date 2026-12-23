# Run Tahoma with Temporal

PostgreSQL polling remains the default. With `TAHOMA_SCHEDULER=temporal`, one
Temporal Workflow owns each recurring schedule or conversation reminder slot.
The Workflow decides when to wake and which delivery is pending. Tahoma still
checks permission and commits jobs in its application database.
The same Worker runs `PollSystemWorkflow` for [background status checks](#background-status-checks).
These are enabled by default in Temporal mode so a coworker can keep answering
questions while a GitHub Actions run is in progress.

[Coworker dreaming](dreaming.md) runs on a separate task queue in the same
deployment. Start `tahoma dream-worker` only when you want to process enrolled
sources with a batch provider. Enabling Temporal alone never starts inference.

## Start a new installation

Run `just up --temporal` on the first start and every restart. Plain `just up`
is for PostgreSQL installations. The two commands use the scheduler selected
at setup and reject a mismatch before starting services.
Setup saves the Compose overlay, a unique deployment label and a separate
Temporal persistence password in the private `.env`. To configure now and
start later, use `./setup.sh --temporal --no-start`. Keep
`compose.temporal.yaml` in `COMPOSE_FILE` across restarts.

Startup installs Temporal's schemas, registers the namespace and starts
`tahoma serve` and `tahoma temporal-worker` as separate services. The startup
probe verifies an Update, a Query, a timer and an Activity that writes a
uniquely keyed receipt. The dashboard can respond before scheduling is ready.
After `just restart`, run `just temporal-smoke` to repeat the check without creating user work.

## Temporal UI

The local stack starts the [Temporal UI](http://127.0.0.1:8233) automatically
in read-only mode. Use it to inspect Workflow history, timers, retries and
failures. Compose sets `TEMPORAL_DISABLE_WRITE_ACTIONS=true` on the UI
container, so you cannot start, signal, cancel or terminate Workflows from
the console.

Start and manage work through Tahoma. For example, ask a coworker to check for
new pull requests every morning. The coworker calls `schedule` on your behalf.
Tahoma checks your permissions and uses the Temporal SDK to start or update
the Workflow. Coworkers can also set a [reminder](tools.md#checking-back) with
`check_back` or watch a [GitHub Actions run](tools.md#watching-a-github-actions-run)
with `poll_system`. To stop a schedule or watch, ask the coworker to use
`delete_schedule` or `cancel_poll`.

Use this setup only on a trusted development machine. The UI listens on
`127.0.0.1` without sign-in. Other users and processes on the same host can
read Workflow history, including any sensitive data it contains. Tahoma's
dashboard sign-in does not protect this port.

### Shared deployments

Keep the Temporal Service and UI on a private network. Do not forward the
local Compose UI port to other users.

* Give operators a dedicated HTTPS address for the UI. Require sign-in through
  [Temporal UI's OIDC integration](https://docs.temporal.io/references/web-ui-environment-variables#authentication-variables)
  or an authenticating reverse proxy. You can use the same identity provider as
  Tahoma with a separate client for the UI. If you use a proxy, make it the
  only route to the UI and its API. Keep UI writes disabled.
* Enforce permissions separately at the Temporal Service. Use mutual TLS and
  namespace authorization. Give Tahoma's control plane permission to start
  and update Workflows and to start, read and cancel standalone Activities.
  Allow the Worker to poll its Task Queue. Limit UI viewers to read access
  in that namespace. Reserve direct changes for authorized administrators.

Before giving the team access, check that a signed-out browser cannot read
Workflow history. Then use a viewer account to inspect a schedule created
through Tahoma and verify that the viewer cannot change it.

## Ownership and delivery

```mermaid
flowchart LR
    API[Dashboard and tools] -->|Private input and grants| DB[(Tahoma application database)]
    API -->|Apply or query by ID| T[Temporal Service]
    T <-->|Workflow and Activity tasks| W[tahoma temporal-worker]
    W -->|Activities check authority and commit receipts| DB
    DB --> R[Existing turn and lab workers]
    T --> P[(Temporal persistence)]
```

* **Worker.** `tahoma serve` submits and queries Workflows and starts standalone
  Activities. With Temporal scheduling, only
  `tahoma temporal-worker` polls the Task Queue, `tahoma-v2-<deployment>-clock`.
  One Go SDK Worker registers all Workflows and Activities for schedules,
  reminders, GitHub Actions watches, sandbox removals, waits, callbacks and
  probes, even when watches or delay tools are disabled.
  Workflow code handles decisions and timers.
  Activities perform external I/O and check the relevant permissions.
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
* **Replacement and Stop.** A replacement withdraws any unresolved previous
  offer through a withdrawal Activity. Whichever transaction committed first determines
  the outcome. Replacement alone leaves already queued work intact. Stop also
  revokes the request's existing reminder grants and cancels queued follow-ups.

The Worker uses the Go SDK defaults for concurrency and polling. A separate
five-connection database pool serves scheduling Activities. At most four
admissions run concurrently and start at up to ten per second per Worker.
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

## Delayed Activities

[`wait` and `callback`](tools.md#choosing-when-to-resume) both start a
[standalone Activity](https://docs.temporal.io/standalone-activity) with
`StartDelay`. Temporal holds the timer without occupying an Activity slot.
Both tools require a separate [`tahoma temporal-worker` process](#operate-the-worker).
`tahoma serve` can submit a delay while the Worker is restarting.

* With Temporal scheduling, the shared Worker runs both Activities on
  `tahoma-v2-<deployment>-clock`.
* To keep PostgreSQL scheduling, leave `TAHOMA_SCHEDULER=postgres`, configure
  the same Temporal connection and target on both processes and enable
  `TAHOMA_TURN_WAIT` on both. The Worker polls only
  `tahoma-v2-<deployment>-turn` for `TurnDelay` and `Wakeup`. PostgreSQL
  continues to handle schedules and reminders.

### Waiting in the current turn

`wait` starts `TurnDelay` with a fresh ID and no arguments. The MCP handler
keeps the optional message locally, awaits the Activity and verifies that
the same launch attempt and token are still active before returning the
message or `elapsed`. The runner stays occupied. Allow two seconds for
startup, five for dispatch and execution, and two for cleanup or reply.
Each attempt gets two seconds with one retry after a second. A disconnect
or Stop requests cancellation. A late completion has no side effects.

Check the harness and proxy timeouts before using a long wait. A replacement
Worker can finish the Activity while the original connection remains open.

### Taking one later turn

`callback` starts `Wakeup` and returns once Temporal acknowledges the start.
The Activity ID binds retries to the originating turn, delay and message.
The encrypted input includes the note and original authority. Keep the
store key and deployment stable across replicas. The Activity result
contains only the delivery decision.

When the delay expires, `Wakeup` calls the same internal `resume_agent`
handler as a GitHub watch. It requires no GitHub token and performs no
provider read. The handler checks the current queue writer, request,
coworker, Stop and follow-up limit. It commits a receipt and at most one
`poll_callback` turn together. The runner checks the receipt and permissions
again before execution and posting. A retried Activity recovers the recorded
decision after a lost response.

Delivery retries for up to one hour after the due time. To inspect delivery,
bind the returned callback ID to `$1` in
`SELECT result, resume FROM delivery_receipts WHERE request_key = 'wakeup/' || $1`.
For `queued`, inspect the run identified by `resume`. A pending timer has no
receipt yet. Stop blocks delivery even while the Worker is offline.

### Rollout and shutdown

Set `TAHOMA_TURN_WAIT=false` until every runner understands delayed notes
and every Worker on the shared queue registers both Activities. Enable
the setting on both the control plane and the Worker. Confirm that the service
supports standalone Activities with Start Delay.

Before shutdown, let pending callbacks finish or stop their originating
requests. Disabling the tools hides both and prevents queued callbacks
from running. A shared Worker suppresses a wakeup it receives while
disabled. With PostgreSQL scheduling, stop the Activity-only Worker when
disabling the tools. Pending wakeups can still arrive if you restart it
before their deadlines.

## Operate the Worker

Outside Compose, run `tahoma serve` and `tahoma temporal-worker` as separate
processes. Use the same build, application database, `TAHOMA_SECRET_KEY`,
[Temporal settings](configuration.md), watch and delay settings, and credential
sources for both. With Temporal scheduling, the Worker needs access to the
same sandbox providers and storage for cleanup. Setup supplies the shared
key locally. If you previously used
`TAHOMA_DATA/secret.key`, configure its existing value in both processes.

Give each installation an exclusive namespace or unique
deployment label, including restored copies. Obtain the cluster ID and
namespace ID from the trusted service operator and configure their joined
value as `TAHOMA_TEMPORAL_TARGET`. Use mutual TLS outside a trusted private
network. Treat permission to run or update Workflows in the namespace as
privileged access. With Temporal scheduling, run `tahoma scheduler smoke`
after starting the Worker. For a PostgreSQL installation with delay tools,
try a short [`wait`](tools.md#choosing-when-to-resume) to verify Activity delivery.

On first start, Tahoma binds the database to the selected scheduler and, in
Temporal mode, the deployment label and cluster identity. Keep those settings
consistent across restarts. Use a fresh database to start with a different
scheduler. Back up both the application and Temporal persistence volumes
and preserve the identity pin. The application database alone cannot restore
timers. `just temporal-down` stops the optional services and preserves data.

For local operations with Temporal scheduling, use the CLI in the running Tahoma container.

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
when the probe has no successful receipt for two minutes. Monitor pending
delivery age, clock lag and application queue depth separately. Check `docker compose logs tahoma temporal-worker temporal`
for disconnects. An unavailable Temporal Service never triggers automatic
polling. Existing Tahoma jobs can continue. Restoring the original target and
compatible Workers lets timers and outstanding offers recover.

| Failure | What remains available | Recovery |
| --- | --- | --- |
| Admission blocked | The Worker can still handle Queries, edits and withdrawals. | Check database locks and pending Activity age. A retry uses the same key. |
| Worker stopped | Temporal retains timers and queues tasks. Queries and Updates can time out. Tahoma still runs admitted jobs. | Restart `tahoma temporal-worker` and run `tahoma scheduler smoke`. |
| Control plane stopped | The Worker can still commit jobs to PostgreSQL. | Restart `tahoma serve` to resume turns. |

## Sandbox removals

Deleting a coworker records a removal for each of its sandboxes. With `TAHOMA_SCHEDULER=temporal`, each one runs as a Workflow, so a Tahoma restart or a slow provider cannot lose it. The control plane starts the Workflow and the Worker calls the sandbox provider.

| Name | Value |
| --- | --- |
| Task Queue | The scheduler's shared queue |
| Workflow | `TahomaSandboxRemove`, ID `sandbox-remove/tahoma-v2-<label>.<database deployment ID>/<intent key>` |
| Activity | `SandboxRemoveStep` |
| Input | `SandboxRemoveRef` with `key` |

Treat these names and the `key` field as persisted contracts, like the scheduler's. The Worker allows four concurrent removal calls per process. The Workflow retries Remove with backoff. After success it sleeps through the hold period, removes again if the sandbox reappeared, then ends.

To see one, search the UI for the Workflow type `TahomaSandboxRemove`. Each attempt is an Activity. Failures show a fixed message. The cause is in the Worker log and the removal's `error` field.

If Temporal is down, nothing is lost. The intent stays in PostgreSQL and the reaper retries it, then hands it back to Temporal when the control plane reconnects.

## Background status checks

With `TAHOMA_SCHEDULER=temporal`, coworkers get `poll_system` and `cancel_poll` by default. Use `schedule` for recurring work such as finding new pull requests. Use `poll_system` for one GitHub Actions run attempt. Set `TAHOMA_POLL_SYSTEM=false` to disable watches while keeping schedules and reminders available.

The scheduler smoke check verifies the shared queue and database without making a GitHub request.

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

Both polling Activities run on the same Worker as `PollSystemWorkflow`. Only the check Activity calls GitHub. An outage never starts a fallback reminder.

Temporal owns the wait. Tahoma uses its application database for authorization, Stop, the delivery receipt and the terminal run. No scheduler table stores a pending watch or its timer. The original turn token expires normally. Tahoma seals a narrow grant with its existing secret key. Keep that key stable and use the same credential sources on all replicas. Rotation or loss of GitHub access suppresses the watch. The checker rejects redirects and cannot send requests to agent-selected URLs.

The Worker allows four concurrent GitHub reads. Each control plane replica limits registration to one start per second on average with a burst of four. Set [the read budget](configuration.md) for shared provider quotas. A transport failure or server error can retry once. Provider cooldown uses a Workflow timer. Delivery retries independently for up to an hour. Only a committed receipt and its run can acknowledge admission. The run may still fail to send its reply.

### Inspect and drain watches

- Filter by `WorkflowType = "PollSystemWorkflow"` in the configured Temporal namespace. The Workflow ID ends in `/poll/<watch_id>`. Keep history longer than the 48-hour start retry window. A running watch can have a timer or an outstanding Activity.
- Distinguish the check outcome from `Delivery`. On `unconfirmed`, look up the application receipt before taking any action. For example, bind the watch ID to `$1` in `SELECT result, resume FROM delivery_receipts WHERE request_key = 'poll/' || $1`. For `queued`, `resume` is the original callback run ID. Inspect that run for the user-facing reply. Receipts expire after 14 days.
- Monitor poller availability, pending Activity age, throttles and callback latency. Size runner capacity for simultaneous completions. A caller can use `cancel_poll` even during an outage. The local Stop decision blocks a subsequent callback.
- To stop accepting new watches, set `TAHOMA_POLL_SYSTEM=drain` on all replicas. Let live watches finish or cancel them. Check queued callback turns and unresolved receipts before disabling watches. Running `check_back` reminders remain independent.

The live tests below use PostgreSQL, Temporal and a stub GitHub endpoint.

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
