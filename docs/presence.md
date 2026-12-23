# Presence feed

`GET /api/presence` tells another internal service which coworkers are working, so it can
show them (say, as working, queued, idle or paused, with who asked) without a dashboard
sign-in. It is off until `TAHOMA_PRESENCE_TOKENS` is set ([Configuration](configuration.md)):
until then the path is a 404. With it set, a request needs `Authorization: Bearer <token>` for
a token whose sha256 is in the list (401 otherwise; GET only; `Cache-Control: no-store`).

```json
{"coworkers":[{"id":"gtm","name":"GTM","picture":"https://...","state":"running","waiting":false,
  "run":{"kind":"human","asker_name":"Ana","queued_at":1796169990,"started_at":1796170000}}]}
```

- `state` is the dashboard's: `paused`, `running`, `queued` or `idle`.
- `run` is the coworker's newest running turn. Otherwise the feed shows the oldest due
  turn with no earlier unfinished turn in its conversation, then falls back to the oldest
  queued turn. It omits `run` when there is no work. `kind` is the turn's trigger (`human`,
  `schedule`, `peer`, `alert`, `bot`, `watch`, `choice`, `check_back`, `poll_callback` or `webhook`).
  `queued_at` and `started_at` are Unix seconds (`started_at` is 0 until the turn starts).
- `asker_name` is the name Tahoma keeps for the Slack person who asked: their **full
  real name** when Slack has one, else their display name. For `peer` it is the asking
  coworker's name. It is `""` for unknown names, dashboard users and automated turns
  such as `schedule`.
- `waiting` is true while the coworker has an `ask_choice` question nobody has pressed. It
  is per coworker, not tied to a turn, person or time, and does not expire.
- `name` can change: a renamed coworker keeps its `id`.

Entries of `TAHOMA_PRESENCE_TOKENS` that are not 64 hex characters are ignored, with one
warning at startup that counts them. Tahoma logs the number of answered and refused
reads at most once a minute, never a token. Each Tahoma process computes the answer
(one query over the coworkers) at most once at a time and keeps it for 5 seconds: reads
in that time, however many, get that answer, so the feed can be up to 5 seconds old and
reading it more often costs the database nothing more. Every read still needs a valid
token.

It never returns a prompt, a result, error text, a conversation title, channel or thread
ids, Slack user ids, emails, costs or token counts.

To make a token, give the service a random one and put its hash in the setting
(comma-separate several, to rotate):

```bash
token=$(openssl rand -hex 32)                       # for the calling service
printf %s "$token" | shasum -a 256 | cut -d' ' -f1  # for TAHOMA_PRESENCE_TOKENS
```

Behind a load balancer that signs people in, the path also needs a rule that forwards
exactly `GET /api/presence` without sign-in (not a wildcard), as `/.well-known/tahoma-keys`
has ([The dashboard's sign-in](deploy.md#the-dashboards-sign-in)).
