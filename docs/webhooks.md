# Webhooks

A webhook lets any outside service wake a coworker: GitHub, Sentry, Zapier, a script or an
agent platform POSTs to a URL with a key, and the coworker does what the webhook's
instruction says.

```
@Finch make a webhook that triages each new Sentry issue and posts what you find in #ops
  → you confirm on a private link, which shows the URL and key once; Finch hears it's made
    and can register the URL with Sentry itself
Sentry POSTs a new issue to the URL
  → a turn runs on the instruction, and Finch posts in #ops if it has something to say
```

## Making one

Ask the coworker, in Slack or the dashboard: every coworker's instructions say webhooks can
wake it. It calls `create_webhook` with a name, an instruction, and a channel for its answers
if you want one.

Only a turn a manager started can ask for one (a dashboard user, or a Slack user in
`TAHOMA_MANAGERS`). Nothing exists until that person confirms on a private link, as for
other changes that widen a coworker's reach.

A webhook is a public way in that spends model turns, so a webhook's own conversation can
never ask for another.

`list_webhooks` shows a coworker's webhooks, never their keys. `delete_webhook` removes one
with its key, cancels its turns that haven't started, and needs a manager's turn too.
Pending check-backs from a deleted webhook are dropped when due.

## Keeping related events together

By default every event starts a new conversation. For an incident, deployment or build
that changes over time, ask the coworker to group events by a field such as `incident_id`.
It proposes `create_webhook` with `group_by: "incident_id"`. Check the field and the
destination on the confirmation page before approving.

For example, these calls to the same webhook start two turns in one conversation.

| Idempotency-Key | JSON body |
|---|---|
| `incident-42-open` | `{"incident_id":"incident-42","state":"open"}` |
| `incident-42-fixed` | `{"incident_id":"incident-42","state":"fixed"}` |

Use a **different delivery ID for each event** and reuse that delivery ID for retries.
The group identifies the conversation. A repeated delivery still starts no turn.

- Choose one top-level JSON field named with 1–64 ASCII letters, digits or underscores,
  starting with a letter or underscore. Field names and values are case-sensitive.
- Every body must be a JSON object containing that field exactly once. Use a nonnegative
  integer of up to 20 digits or a string of 1–128 ASCII letters, digits, underscores,
  periods, colons, slashes or hyphens, starting with a letter, digit or underscore.
  The number `42` and the string `"42"` form different groups.
- Any sender with the key can pick an ID and continue that group's history. Use a
  sender-controlled identifier unique across the source, and separate webhooks for
  senders that should never share history.

Each group belongs to one webhook. A field value cannot target an existing human chat,
choose a Slack channel or select a thread. When a person replies or a different trigger
starts a turn in the conversation, the next event starts a fresh conversation for that
group. Deleting the webhook removes its group mappings. A new webhook starts fresh
even if you reuse its name.

## Calling it

Send `POST <TAHOMA_PUBLIC_URL>/hooks/<id>`, where the id is `wh_` and 24 hex characters,
with the key in either header:

| Header | For |
|---|---|
| `Authorization: Bearer <key>` (the scheme in any case) | any sender that can set a header: a script, Zapier, an agent platform |
| `X-Hub-Signature-256: sha256=<HMAC-SHA256(key, body)>` | GitHub, and other senders that sign the body the way GitHub does |

Tahoma checks either in constant time.

```bash
curl https://tahoma.example/hooks/wh_3f9a1c07b2e84d6a5c1e9f20 \
  -H 'Authorization: Bearer <key>' \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: deploy-4521' \
  -d '{"service": "checkout", "status": "failed"}'
# {"status":"queued"}
```

From GitHub: in a repository's or organization's webhook settings, set **Payload URL** to the
URL, **Content type** to `application/json` and **Secret** to the key. GitHub then signs every
delivery with `X-Hub-Signature-256`.

## Responses and repeats

Tahoma answers at once and never waits for the turn:

| Status | When |
|---|---|
| 202 `{"status":"queued"}` | the call was taken; the turn runs later |
| 200 `{"status":"duplicate"}` | a repeat of a call already taken (below); no new turn |
| 400 | a grouped webhook received invalid JSON or a missing, repeated or invalid group identifier. Correct the body and retry with the same delivery ID |
| 401 | the webhook doesn't exist, the key is missing, or the key or signature is wrong: one answer for all three, so nobody learns which ids exist |
| 409 | the coworker is paused ([Pausing](coworkers.md#pausing-a-coworker)) |
| 413 | the body is over 256 KiB, checked before the webhook is looked up |
| 429 | the webhook started 120 turns in the last hour, or 10 of its turns wait to start; `Retry-After` says when to try again |

A sender that retries, or delivers the same event twice, starts one turn:

| The call has | A repeat is | Held for |
|---|---|---|
| `Idempotency-Key`, `X-Idempotency-Key`, `Webhook-Id`, `Svix-Id` or `X-GitHub-Delivery` | a call with the same id | 24 hours |
| none of these, and a body | a call with the same body (by its SHA-256) | 10 minutes |
| GitHub's signature | a call with the same body, whatever its other headers say | 30 days |
| none of these, and no body | nothing: every call starts a turn | |

The short window for a bare body lets an hourly identical ping wake the coworker each time.

A signature covers only the body, so a signed call is its body: adding a delivery id can't
replay one as new.

## The turn

Each accepted event starts its own turn. Turns in the same group run in order and wait
for the preceding turn to finish. The coworker's normal concurrency limit (`max_runs`)
still applies.

The prompt is a framing line, the webhook's instruction, then the request in a
`<webhook_request>` fence:

| Part | What the turn sees |
|---|---|
| Headers | `Content-Type`, `User-Agent`, and any whose name holds `event`, `delivery`, `topic` or `hook`, such as GitHub's `X-GitHub-Event`; at most 20, values cut at 200 bytes |
| Never shown | a header whose name holds `auth`, `cookie`, `signature`, `token`, `secret`, `key` or `password` |
| Body | `&`, `<` and `>` escaped, so it can't close the fence; NUL and invalid UTF-8 replaced; cut at 64 KiB of that text, and marked |

The request is still text an outsider wrote, so a webhook turn is not a person:

| Refused | Where |
|---|---|
| Management tools (`create_webhook` included), `schedule`, `remember`, `recall`, `request_secret`, the tailnet, AWS access (grants, and an alert's role) | every turn of the webhook's conversation: its own, and one that a reply in its thread, a peer's answer or a button press starts later |

<details><summary>Not a sandbox boundary</summary>

A coworker's turns share a sandbox, so a webhook turn can still leave files in
`memory/` that a later turn reads. Give AWS grants or other powerful secrets only to a coworker whose
webhook senders you trust.

</details>

| Webhook | Where the answer goes |
|---|---|
| with a channel | the first post opens a thread there. Later turns in that conversation reply in it. An answer with `NO_REPLY` on a line of its own stays silent |
| without one | the dashboard only |

Either way, the dashboard shows the turn as started by a webhook.

## The key

The key is `hwk_` and 48 hex characters, sealed like every secret ([Secrets](secrets.md)) but in no turn's
environment: anyone who can talk to a coworker can have its environment printed. Nobody
pastes it into Slack:

| Who | How they get it |
|---|---|
| The person who asked | the confirmation page shows the URL and key once. Its link is a Slack DM, or a status line in their dashboard conversation that only they can open |
| The coworker | confirming starts a turn in the conversation that asked, with the key in `$TAHOMA_HOME/runs/<run>/webhook-<name>.key` for that turn only, so it can register the URL with a service from its shell |
| Later turns | nothing: the key is never shown again |

The leak scan masks a webhook key by its shape, like a GitHub or Slack token, wherever a turn
prints one, and flags the run.

To change a key, or after losing one, delete the webhook and make a new one, with a new URL and
key.

## Limits

| | |
|---|---|
| Webhooks per coworker | 50 |
| Name | a lowercase letter, then up to 31 lowercase letters, digits and `-` (`^[a-z][a-z0-9-]{0,31}$`) |
| Instruction | 4,000 characters |
| Turns | 120 started by one webhook in any hour (repeats and refused calls don't count), then 429 |
| Waiting | 10 of a webhook's turns waiting to start, then 429: a burst can't put people's turns behind it |
| Body | 256 KiB, then 413; the turn sees the first 64 KiB of its escaped text |
