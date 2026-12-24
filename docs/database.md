# Database

Tahoma keeps everything in one Postgres database and changes its schema with
[pgroll](https://github.com/xataio/pgroll) migrations. Each Tahoma process brings the database
up to date when it starts.

```mermaid
flowchart LR
  start["Tahoma starts"] --> lock["take advisory lock 1"]
  lock --> init["set up pgroll's schema<br/>(first start only)"]
  init --> check{"empty or matching history?"}
  check -- no --> stop["stop without applying migrations"]
  check -- yes --> pending["apply missing migrations in order"]
  pending --> unlock["release the lock, serve"]
```

## Preparing a database offline

Run `tahoma migrate` with `TAHOMA_MIGRATION_DATABASE_URL` explicitly set to the target.
The command applies the embedded migrations and exits without creating the root coworker,
connecting to Slack, or starting workers. It never falls back to the serving database URL.
For a data transfer, import and verify the data before running `tahoma serve`.

## Starting up

- **Several processes at once:** the first applies what's missing. The others wait on the lock,
  then find nothing to do.
- **First startup** creates the schema from `0001_tahoma.json`. Use an empty database.
  Startup rejects tables without migration history and incompatible histories.
- **Interrupted startup** verifies the active migration against the embedded file.
  Tahoma completes an interrupted initial migration and rolls back and retries later ones.
- **A rollback to an older build:** the older build starts without migrating, as long as the
  files it has match the database's history so far.

<details>
<summary>Why Tahoma runs pgroll itself, and how it differs from the pgroll CLI</summary>

Tahoma embeds pgroll's Go library rather than running the CLI as a deploy step: migrating when
it starts needs no extra step, and no network path from CI to the database. It runs each
migration as `pgroll migrate --complete` would, with version schemas off, since Tahoma reads
`public` and completes every migration at once.

Tahoma compares the file history separately from DDL inferred by pgroll.
</details>

## Adding a migration

1. Add `internal/tahoma/migrations/NNNN_what_it_does.json`, numbered one past the newest file.
   Its format is [pgroll's](https://pgroll.com/docs/latest/operations).
2. Run `go test -run 'TestMigration|TestBaseline' ./internal/tahoma/`. It checks the files'
   names and format, then applies every file to Postgres 18, the version production runs.
3. Change the code that reads or writes the new schema in the same pull request.

## Rules

| Rule | Why |
|---|---|
| A `sql` operation is the only operation in its file | pgroll refuses to start a file that mixes them |
| New indexes and constraints on existing tables go in their own file, as `create_index` | pgroll builds those without blocking writes; inside `sql` they block |
| Every migration works while the previous release still runs | The old and new builds share the database during a deploy |
| Rename or drop in two releases: add the new thing first, remove the old one a release later | Same reason: each release has to work with the other's schema |
| After the initial schema, a `sql` operation can run twice safely (`IF NOT EXISTS`, guarded updates) | A start interrupted mid-migration applies it again |
| Never edit a file once it has merged; add a new one | Databases that ran it keep the old version |
| Two pull requests took the same number: renumber yours | Never edit `pgroll.migrations` by hand |
| Name each column in queries; no `SELECT *` | A query keeps working when a column is added |

## Schema conventions

- **Tracked webhooks** store the hook ID, execution ID, input digest and first run in
  `webhook_executions`. Repository switches link to that run through `runs.continues`.
  Key rotation preserves the mapping. Deleting the first run removes the answer but keeps
  the ID reserved. Deleting the webhook removes its mappings.

- **Skill reviews** use `skill_proposals` to store each shared snapshot, its base
  version, reported origin and review decisions. Approval inserts the release
  into `skill_versions` and records its version on the proposal in one
  transaction. Existing releases retain their original publisher. Coworker
  revisions still select by skill name and version.

- **Imported coworkers** can retain their exact provider identity in `coworkers.external_name`.
  Populate this field only during an offline import, before changing IDs. Use the original
  sandbox and Pipedream user name, including its deployment ID and creation timestamp.
  Preserve the deployment record in `kv`. New coworkers derive their identity automatically.
  Never copy a production identity into an environment that can contact production providers.
  Before importing, run `tahoma sandbox-removals list`. If a removal names the same sandbox,
  wait for it to finish: otherwise it removes the imported coworker's live sandbox.


- **Time units:** Every `BIGINT` timestamp column (`at`, `*_at`) stores unix seconds, except
  `events.at`, which stores unix milliseconds (annotated via `COMMENT ON COLUMN events.at IS 'unix milliseconds'`
  and kept named `at` for rolling-deploy compatibility; enforced by `TestTimeColumnsAreSeconds`).
- **Conversation kinds:** `conversations.kind` distinguishes conversation types explicitly
  (`slack`, `dm`, `scheduled`, `web`, `agui`, `call`, `ask`) rather than encoding them in
  `thread_ts` prefixes. A `scheduled` conversation promotes to `slack` when its first Slack
  post lands and sets `thread_ts`.
- **Retention and pruning:** The reaper prunes `events` of turns that ended more than
  `TAHOMA_EVENT_RETENTION` (default `30d`) ago in bounded batches of 5,000 rows while keeping
  `runs` (prompt, answer, cost, timestamps) forever. Optional `TAHOMA_AUDIT_RETENTION` prunes
  aged `audit` rows in bounded batches while keeping `create` and `delete` rows. Legacy
  `returned.<run>` (for pre-`delegations` runs) and `posted.<conv>` `kv` markers are pruned 7 days after their run/conversation.
- **Audit columns and search:** Connection proxy calls populate structured `audit.run` and
  `audit.status` columns (indexed by `audit_run`) so analytics do not parse `detail` text.
  Dashboard audit search uses `audit_text_short` over `left(detail, 300)` so full coworker
  configs in `create`/`delete` rows do not bloat the trigram index.
- **Coworker foreign keys:** Every coworker-owned table references `coworkers(id)` with
  `ON UPDATE CASCADE ON DELETE CASCADE` (enforced by `TestEveryCoworkerTableHasAForeignKey`),
  and secondary parent/child links (`runs.conversation`, `events.run`, `sessions.conversation`,
  `schedule_fires.schedule_id`, `check_backs.conversation`, `delegations.conversation`,
  `delegations.parent_run`, `run_secrets.run_id`) cascade on
  delete. Global secrets live in `global_secrets` rather than sentinel rows in `secrets`. The
  exceptions are `audit` (no FK so the audit trail outlives deleted coworkers), `lab_jobs`
  (`ON DELETE SET NULL`), `tailnet_devices` (`ON UPDATE CASCADE ON DELETE SET NULL`), and
  `slack_events` (unmatched workspace events store `coworker = ''`).
- **Tailnet state:** Per-run device enrollment and cleanup live in `tailnet_devices`
  (`reserved` → `up` → `logged_out`/`unverified` → `deleted`, with `coworker` nullable
  `ON DELETE SET NULL` so deleted coworkers leave orphan evidence behind without blocking a
  replacement; reaching `deleted` clears raw `tailnet_devices.node` to `''`). Per-conversation
  thread Allow grants live in `tailnet_grants` (`ON DELETE CASCADE` on `conversations`), one-shot
  held-schedule notices in `tailnet_held` (`ON DELETE CASCADE` on `runs`), and per-coworker
  standing-cleanup gate state in `coworkers.tailnet_gate_run` and
  `coworkers.tailnet_withdrawn_node`.
- **Sealed session and memory copies:** `sessions.content` and `files.content` are AES-GCM
  sealed under `TAHOMA_SECRET_KEY` (tracked by `sealed BOOLEAN NOT NULL DEFAULT FALSE`).
  Pre-upgrade rows with `sealed = false` stay readable (and remain unencrypted until a later
  session save or memory sync replaces them), while new writes seal with `sealed = true`,
  binding `"session/<conversation>/<session_id>"` for full snapshots and `"file/<coworker>/<path>"`
  for `files` as associated data. Because `files` rows bind the coworker ID, `Store.RenameCoworker`
  opens and re-seals `sealed` rows under the new coworker ID inside its transaction. Reading a
  `sealed = true` row fails closed if the store key is missing or decryption fails.
- **Topic notes.** `managed_memory` stores one sealed row per revision, bound to the
  coworker's stable instance, topic, revision and storage flags. The current revision has
  a null `archive_at`. Updating or retiring it makes the old row eligible for background
  archival in the same transaction. Workers lock pending rows with `SKIP LOCKED` and
  verify the sealed replacement before committing. A failed attempt leaves the prior
  contents readable if they were intact. Deleting a coworker removes its history.
- **Memory inbox.** The current revision's `memory_compaction` defaults to true.
  A null `coworkers.memory_check_at` is due for enabled coworkers, including
  those created before the setting existed.
  A scheduler claims an eligible coworker by advancing the deadline under a row
  lock. `memory_inbox_hash` identifies the last batch. A `pending:` prefix means
  the reversible report record or the enrolled inbox's original and digest
  committed. The worker can resume the move or retry the backup after a restart.
  Changing the enrolled folder clears the marker. Re-enrolling the same files
  can reuse their verified revisions.
- **Incremental session backups.** A `+chunks` suffix on `sessions.store` means
  `sessions.content` holds a sealed index. For Claude Code and Codex the index records
  the source length and digest and the latest model. For Antigravity and OpenCode
  it lists block digests. Each `session_chunks` row holds a gzip member from the
  [checked backup](sandboxes.md#session-backups). The index adds the store to the
  snapshot's associated data. Each member also binds its generation, position and,
  for a replaceable block, its digest. One transaction updates the index and chunks.
  Deleting the session cascades to its chunks. Existing full snapshots remain readable.
  During a rolling upgrade, an older server with no local file treats the new store as
  unknown and falls back to prompt and reply history, which omits tool calls.
- **Sealed per-run secrets (`run_secrets`):** `run_secrets` stores the starting secrets a
  run's sandbox launched with and the per-run credentials issued while the run is live (`run_id`
  `REFERENCES runs(id) ON DELETE CASCADE`, primary key `(run_id, digest)`). `digest` is a
  hex-encoded keyed HMAC-SHA256 (`HMAC(key, "<run_id>\x00<value>")`) so digests cannot be
  brute-forced offline, and `value` is AES-GCM sealed under `TAHOMA_SECRET_KEY` with
  associated data `"run_secret/<run_id>/<name>"` (failing closed when the key is missing or
  decryption fails). Keeping per-run secrets in Postgres lets every Tahoma process scanning a
  tool call, streamed output, or reply catch both pre-rotation starting secrets and
  credentials issued by another process. Rows are deleted when the run ends (`forgetIssued`),
  kept across retries, shutdown releases, and lease handovers (`leaseLost`), and swept for
  non-live runs (`Store.SweepRunSecrets` in `sweepIssued`).
- **Goal sandbox placements (`goal_placements` and `goal_resource_samples`):** Each goal
  running on a permanent coworker with an isolated sandbox provider (or joined by a permanent
  collaborator coworker) stores a pinned `(goal_id, coworker)` row in `goal_placements`
  (`provider`, `image`, immutable RFC 1123 `external_name` `<= 58` bytes, `sandbox_id`,
  `sandbox_concurrency`, latest `resource_sample`, cleanup fields, and `removed_at`). Both
  `goal_placements` and `goal_resource_samples` carry validated `ON UPDATE CASCADE ON DELETE CASCADE`
  foreign keys to `coworkers(id)` and `ON DELETE CASCADE` foreign keys to `goals(id)`. Keeping
  goal resource history in `goal_resource_samples` (pruned after 24 hours by the reaper) keeps
  `resource_samples (coworker, at)` and `coworkers.resource_sample` dedicated to permanent
  coworker sandboxes with full rolling-deploy compatibility. Deleting a coworker reads its
  unremoved `goal_placements` before `ON DELETE CASCADE` and records durable removal intents so
  live goal sandboxes are never orphaned.

## Requirements

- **Postgres 14 or newer.** Tahoma's tests and production run 18.
- **A user that can create event triggers.** pgroll installs them the first time it starts.
  Postgres allows this only for a superuser; on Amazon RDS, the master user can.
- **No one else's `pgroll` schema.** Tahoma refuses to migrate when a schema named `pgroll`
  exists and its own user doesn't own it.

### Separating migration and serving credentials

By default, when `TAHOMA_MIGRATION_DATABASE_URL` is unset, Tahoma runs startup migrations
and opens its long-lived serving pool using `TAHOMA_DATABASE_URL`. Because pgroll creates event
triggers on first run, that single credential keeps superuser/DDL privileges on the serving
connection pool for the lifetime of the process.

Setting `TAHOMA_MIGRATION_DATABASE_URL` separates the two roles:

1. **Migration (`TAHOMA_MIGRATION_DATABASE_URL`):** Startup opens a temporary connection with
   this URL solely to acquire advisory lock `1` and run pgroll migrations (preserving pgroll's TLS
   and `pgroll` schema-ownership checks), then closes that connection immediately before opening
   the serving pool. This role owns the `pgroll` schema and application tables and holds DDL and
   event-trigger privileges.
2. **Serving (`TAHOMA_DATABASE_URL`):** The serving pool (and `LISTEN`/`NOTIFY`) connects solely
   with this URL. It needs only `CONNECT` on the database, `USAGE` on the target schema (`public`
   by default), `SELECT`/`INSERT`/`UPDATE`/`DELETE` on tables, and `USAGE`/`SELECT` on sequences.
   Configure `ALTER DEFAULT PRIVILEGES FOR ROLE <migration_role> IN SCHEMA public` so new tables
   and sequences added by future migrations grant those privileges to the serving role automatically.
   On Postgres 14 (and clusters upgraded from it), also run
   `REVOKE CREATE ON SCHEMA public FROM PUBLIC` and ensure only trusted roles can create objects
   in schemas searched by migrations.

**Trade-off:** Keeping one credential (`TAHOMA_DATABASE_URL` only) avoids managing a second
database role, default-privilege grants, and secret rotation. Setting
`TAHOMA_MIGRATION_DATABASE_URL` removes DDL and superuser privileges from steady-state serving
connections, at the cost of maintaining both roles and secrets in your deployment. For remote
databases, use `sslmode=verify-full` on both URLs, and pair separated credentials with isolated
sandboxes (`docker`, `e2b`, `daytona`, `nitro`, or `machine`) rather than `local` development
sandboxes (which share Tahoma's OS user).
