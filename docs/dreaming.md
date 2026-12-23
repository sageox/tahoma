# Coworker dreaming

Dreaming turns selected idle conversations and memory folders into short,
versioned notes. It runs in the background without opening a chat, occupying
a turn runner or giving the model any tools. A single Temporal Workflow
gathers work across coworkers. Each source gets its own request and reply
inside a shared provider batch.

The design follows the asynchronous memory work in
[The durable execution behind always-on agents](https://temporal.io/blog/the-durable-execution-behind-always-on-agents)
and its [example memory workflow](https://github.com/temporal-sa/always-on-agents/blob/main/src/always_on_agents/workflows/memory.py).
Tahoma adds a deployment-wide request budget and keeps material for memory
updates in the application database.

## Choose what to share

| Source | Data available to the model | Where to read the result |
| --- | --- | --- |
| Automatic [local reports](tools.md#local-reports) | None. Repeated text is stored losslessly on the local path. | `recall` on a `report-history-` topic |
| [Model inbox](tools.md#optional-model-inbox) | Markdown filenames and contents from one enrolled folder | `recall` on the folder topic, revision 1 for originals and 2 for the digest |
| `dashboard` | Eligible signed-in users' questions and the coworker's answers across dashboard chats | `recall` on `conversation-dreams` |
| A public Slack channel ID | Eligible single-part answers posted by the coworker in that channel. Slack prompts and thread history are excluded. | The same `conversation-dreams` topic |

A **signed-in dashboard operator** can edit an existing coworker's
`tahoma.json` in the **Config** tab. Add only the fields you intend to
enable. For example, the following fields enroll dashboard chats and one
inbox folder.

```json
{
  "dream_sources": ["dashboard"],
  "memory_inbox": "reports"
}
```

For Slack, use channel IDs such as `"C123ABC"` in `dream_sources`. There
can be up to 16 unique entries. Tahoma verifies public visibility with Slack.
A conversation note can combine all enrolled sources for **one coworker**
and be recalled in its other conversations. The previous generated note can
also be sent to the provider to update it. Only enroll information suitable
for that audience and provider. Automated checks for credentials and private
details can miss sensitive information.

- Conversation grants begin at the saved revision. Edits to the source list
  or resuming after a pause start a fresh grant. Earlier conversations and
  the older grant's note are excluded from that new input.
- Tahoma selects up to 32 successful human turns from conversations quiet
  for 30 minutes. It waits for eight eligible turns or an oldest eligible
  turn at least 12 hours old. It excludes flagged, scheduled, attached-file
  and follow-up runs, private Slack channels and DMs.
- Idle coworkers with an enrolled folder use the
  [inbox file and sandbox rules](tools.md#moving-and-recovering-files).
  Enrolling an inbox replaces local report detection for that coworker.
  Conversation dreaming works alongside either path.
- Remove a grant to stop sharing that source. To pause all three paths
  set `"memory_compaction": false`. To resume enrolled sources explicitly
  set it to `true` as a signed-in operator. Exports omit the grants.
  Revocation cannot recall a request already sent or erase saved history.

Generated notes are advisory. Check the cited run numbers or original files
before relying on them. A person who edits or retires `conversation-dreams`
takes control of that topic. The worker will leave the manual revision alone.

## Enable the service

**Upgrading an existing inbox installation** changes how paid work runs.
Review existing inbox enrollments before switching providers. Finish or
stop old Tahoma processes that could still submit inbox requests before
starting the dream worker. Existing grants carry over. With the worker off
or only PostgreSQL scheduling enabled, enrolled inboxes wait. Local report
compaction needs no worker or model credentials.

1. Configure [Temporal scheduling](temporal.md) and a shared
   `TAHOMA_SECRET_KEY`. For an installation with separate migration
   credentials, run `tahoma migrate` with the new build first.
2. Choose [OpenAI Batch](https://developers.openai.com/api/docs/guides/batch)
   or [Anthropic Message Batches](https://platform.claude.com/docs/en/build-with-claude/batch-processing).
   Give the dedicated worker a batch-enabled `TAHOMA_DREAM_API_KEY`.
   Check provider pricing, model availability and data retention before
   enrolling sources. The service never falls back to synchronous inference.
3. In Compose, set the key privately in the installation's protected `.env`.
   Include the following settings, adding `dreams` to any existing profiles.
   Run `just up --temporal` from the configured checkout.

```dotenv
COMPOSE_PROFILES=dreams
TAHOMA_DREAM_PROVIDER=openai
TAHOMA_DREAM_DAILY_LIMIT=32
```

For a managed deployment, run `tahoma dream-worker` alongside `tahoma serve`
and `tahoma temporal-worker`. It needs the same database, sealing key,
deployment ID, Temporal namespace and cluster pin. Provide access to Slack
and sandbox services for the sources you enroll. Only the dream worker
needs the batch key. It exposes no HTTP port. Keep the provider, model
and [request limit](configuration.md) consistent across replicas.
Drain outstanding jobs before switching provider or provider account.

## Inspect cost and progress

Find `DreamServiceV1` in the [Temporal UI](temporal.md#temporal-ui) using
Workflow ID `tahoma-v2-<deployment>-dreams`. Each replica joins the same
Workflow on a dedicated queue. The Workflow wakes about every five minutes,
rotates through up to 32 idle coworkers, and batches staged work on the
following round. It continues as new to bound history. Activities receive
opaque identifiers. Prompts, results and provider job handles stay outside
Workflow history.

Each batch can include up to 32 separate requests. A coworker can stage
one request per source kind per 24 hours. Each request allows up to 2,048
output tokens. The default limit of 32 reservations per UTC day counts an
inbox and a conversation summary separately, even in one batch. This is
a request limit. Actual cost depends on model pricing and token usage.
Use provider spending controls for a monetary cap.

```sh
docker compose exec -T tahoma /usr/local/bin/tahoma-entrypoint.sh dreams status
```

The command lists up to 200 items, prioritizing unfinished work. It shows
batch and item IDs, source kind, status and available token counts without
showing conversation text. A `published` receipt can also mean the provider
returned `NO_CHANGE`. That records coverage without creating a new note.
If one answer is missing or invalid, successful siblings still publish.
Duplicate or unknown identifiers stop collection of that response.

## Recover interrupted work

Run these commands with the same database and Temporal settings as the
control plane. Replace the uppercase IDs with those from status or the
provider. The worker acts on changes in its next round.

| State | Operator action |
| --- | --- |
| `blocked` item | Resolve the storage or sandbox failure, then use `tahoma dreams retry ITEM`. It reuses the sealed proposal without another model request. |
| `uncertain` batch | The worker lost confirmation of a submission. Check the provider. For an accepted job, run `tahoma dreams attach BATCH JOB`. Supply the OpenAI input file ID as a final argument if missing. |
| `rejected` or confirmed unsent | Resolve the provider issue. Only after confirming no job was accepted, use `tahoma dreams confirm-unsent BATCH` to permit a new submission. |
| `unavailable` batch | After six rounds of failed collection or two days still processing, verify the job at the provider. Run `tahoma dreams fetch BATCH` to retry the read. If recovery is impossible, `tahoma dreams reprocess BATCH` authorizes new, potentially billable requests for the unresolved items. |
| `stale` item | The source or grant changed. The worker discarded this item. Check the current configuration and let a later scan find eligible work. |
| `failed` item | The provider returned an unusable or missing answer. Coverage did not advance. Check the provider and model before the next eligible scan. |

The worker requests provider cleanup after collection. OpenAI uploads
and output files also request expiry after 48 hours. Provider retention
policies still apply. Tahoma clears sealed inputs and proposals on terminal
items. [Database receipts](database.md) remain available for recovery and
accounting. Stopping the worker preserves queued work and does not cancel
jobs already accepted by the provider.
