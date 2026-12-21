# Run Tahoma with Temporal

PostgreSQL polling is the default. A default install needs no Temporal Service, credentials or Task Queue. Choose Temporal to keep timers and delivery retries running through a Tahoma restart. Tahoma keeps its runs, grants and worker pool.

```mermaid
flowchart TD
    E["Change or cancel a schedule or reminder"] --> DB["PostgreSQL transaction"]
    DB --> O{"Active provider"}
    O -->|postgres| P["Poll due rows"]
    O -->|temporal| B["Publish committed changes"]
    B --> T["Temporal Schedule, Workflow timer or delayed Activity"]
    T --> D["Lock and validate the current request"]
    P --> D
    D -->|Eligible| Q["Existing run or lab queue"]
    D -->|Busy or paused| S["Record the skip"]
    D -->|Stale| X["Exit"]
```

## Run the local OSS stack

Start from a working `just setup` installation. Upgrade every Tahoma process and apply migrations before switching. An old process may still poll. Stop old binaries before you activate Temporal.

Keep `TAHOMA_SCHEDULER=postgres` during provisioning. Add these settings to the existing private `.env` file. Generate a separate random database password with `openssl rand -hex 32`. Replace both example values.

```dotenv
COMPOSE_FILE=compose.yaml:compose.temporal.yaml
TAHOMA_SCHEDULER=postgres
TAHOMA_TEMPORAL_DEPLOYMENT=local-01
TEMPORAL_POSTGRES_PASSWORD=replace-with-a-new-random-value
```

Use a unique deployment ID for each Tahoma database in a namespace. All replicas that share a database must use the same ID. Keep the Compose file list in `.env` across restarts. A base-only `up --remove-orphans` can remove the OSS containers. Include the overlay in any explicit `-f` list.

```bash
just temporal-up
docker compose ps
docker compose run --rm --no-deps --entrypoint temporal temporal-namespace operator cluster health
docker compose run --rm --no-deps --entrypoint temporal temporal-namespace operator namespace describe
```

Check the `tahoma` namespace and seven-day retention. The initialization jobs exit after success. They install both PostgreSQL schemas before Server startup. The overlay runs Temporal Server and admin-tools 1.33.0, PostgreSQL 17.8 and UI 2.56.1. It sets 512 history shards on first boot. Keep this value fixed for this cluster.

Open the [local UI](http://127.0.0.1:8233). The private backend carries gRPC on port 7233. The persistence service has its own internal network and volume. The Tahoma service can start while Temporal is offline.

## Stage and activate

A process setting starts the selected scheduler code. The owner in PostgreSQL determines who can commit a decision. A staged Temporal Worker can run probes while PostgreSQL owns dispatch.

1. Set `TAHOMA_SCHEDULER=temporal` on the staged replica. Keep a PostgreSQL replica running during staging if uninterrupted dispatch is needed. On a single host, change `.env` and run `just up`. In this case scheduling pauses until cutover. Pending work stays in PostgreSQL.
2. Run the commands below. Confirm the cluster, namespace and queue name. Use the epoch printed by `status` in place of `1`.
3. Check `status` again. The new owner must be `temporal`. Each enabled schedule and pending reminder should become synced. Retire the PostgreSQL replicas after verification.

```bash
scheduler() {
  docker compose exec -T tahoma /usr/local/bin/tahoma-entrypoint.sh scheduler "$@"
}
scheduler status
just temporal-smoke
scheduler switch --from postgres --to temporal --expect-epoch 1
scheduler status
```

The switch repeats the three probes on the deployment queue. Each requires a result in 10 to 60 seconds. A blocked delayed Activity, missing Worker, invalid calendar, incomplete binding set or stale epoch stops activation. The owner change, epoch increment and initial publication requests commit together. No Temporal call runs under the owner lock.

### Connect to an existing service

Omit the Compose overlay for an external service. Set the [Temporal settings](configuration.md) on every Temporal process. Use mutual TLS for shared access. Mount the CA, certificate and key as read-only files. Run the same `tahoma scheduler` commands from a host that can access the Tahoma database and Temporal namespace.

For local host development, use a private working directory and a CLI with delayed Standalone Activity support. Check CLI 1.9.1+ and Server 1.32.0+ with the probes. Keep the same database file on restart.

```bash
temporal server start-dev --ip 127.0.0.1 --port 7233 \
  --namespace tahoma-dev --db-filename ./tahoma-temporal.db
```

In another terminal with the usual Tahoma settings, set the following before starting `tahoma serve`.

```bash
export TAHOMA_SCHEDULER=temporal
export TAHOMA_TEMPORAL_ADDRESS=127.0.0.1:7233
export TAHOMA_TEMPORAL_NAMESPACE=tahoma-dev
export TAHOMA_TEMPORAL_DEPLOYMENT=local-01
```

## How wake-ups work

| Request | Temporal object | Example |
| --- | --- | --- |
| Numeric UTC minute, numeric or wildcard hour, three trailing wildcards | Schedule with a structured calendar | `15 9 * * *` fires at 09:15 UTC. |
| Elapsed interval | Schedule with an offset from `last_fire` | `@every 15m` from 09:07 fires at 09:22. |
| Other valid calendars | Workflow with a durable timer | New York 02:30 moves to 03:00 in the spring gap. A repeated 01:30 fires once. |
| One-time `check_back` | Delayed Standalone Activity | Replacing a reminder assigns a new generation even at the same due time. |

The payload carries identifiers. Prompts, notes, grant data and Slack credentials stay in Tahoma. A callback locks the provider, coworker, source and binding. It reads PostgreSQL time, rechecks authority and calls the existing enqueue logic. Replacement or cancellation wins if it commits first. The original workers process queued work. Lease recovery, status reminders and cleanup stay active in both modes.

Native Schedules use BufferOne and a one-minute catch-up window. A five-minute reconciliation pass also requests a repair when a recurring job is overdue. All requests compete for the same database decision. After three missed hours only the latest occurrence is eligible. Dispatch retries do not repeat a committed occurrence. External actions inside a run still need their own duplicate protection.

## Recover and roll back

* During an outage, keep accepting edits. Check `scheduler status` and service logs. Alert on an offline scheduler, target mismatch or pending changes older than two minutes. Check the Temporal queue backlog separately from the run queue. Each scheduling Worker has eight Activity slots and shares four additional database connections with its publisher.
* On reconnect, check `due_unix`, `synced` and the safe error field. Tahoma retries transient submissions using the original ID. For an invalid or paused registration, restore the expected configuration and run `scheduler retry`. A mismatched cluster cannot take ownership by changing its address.
* To roll back, stage PostgreSQL replicas. Run `scheduler switch --from temporal --to postgres --expect-epoch 2` using the current epoch. This operation needs only PostgreSQL. For a single replica, change `TAHOMA_SCHEDULER` to `postgres` and run `just up` immediately after the switch. Verify the owner and the next scheduled run.
* Keep the old Temporal target configured for cleanup. The old Worker retires obsolete objects while online. With no Worker, run `scheduler cleanup` against the original target after recovery. The first pass pauses obsolete Schedules and requests cancellation. Repeat after five minutes. If the old Worker is offline, this second pass terminates any remaining verified runs for the retired generation and checks for closure before removing the record. Check for pending retirements before `just temporal-down`. This command stops only the OSS services and retains storage. Remove the overlay setting after rollback if the services should stay down on the next `just up`.

A single Server pauses scheduling during downtime. Back up both Temporal databases together with Tahoma's state. Suspend dispatch during restore. Verify the cluster ID and namespace before resuming. Upgrade schemas first and advance one supported minor version at a time. Repeat the smoke checks after an upgrade. For higher availability use a replicated service and highly available persistence.

## Verify a release

Run `just test` with Docker available. To include the live test, start a disposable local Temporal server on `127.0.0.1:7233` with namespace `tahoma` and run the following.

```bash
TAHOMA_TEST_TEMPORAL=1 go test -race -count=1 -v ./internal/tahoma -run '^TestTemporal'
```

The [OSS workflow](../.github/workflows/temporal.yml) stops the Temporal Server, runs the default Go suite, restarts the Server with the same volume and checks the live path. The test creates its own queue, stops the Worker, saves overdue schedules and a reminder, then restarts the Worker and counts committed decisions.

Before a production rollout, use an isolated deployment and the script harness for these drills.

| Drill | Expected result |
| --- | --- |
| Stop only `temporal`. Replace a reminder, disable one schedule and keep another hourly job enabled. Restart after several due times. | The owner stays fixed. Only the new reminder and latest eligible occurrence run. |
| Stop all scheduling Workers for twelve five-minute starts. Resume and race a repair. | One native dispatch is open with one buffered start. Only the latest decision commits. An unfinished run causes a busy skip. |
| Interrupt a create response, let the lease expire, replace the source and delay cleanup. | A retry reuses the original ID. Only the obsolete generation is retired. |
| Align 1,000 five-minute schedules under the same interactive traffic as a baseline. | Require zero duplicate or unauthorized runs, p95 latency growth at most 10% and a backlog that drains within five minutes. |
