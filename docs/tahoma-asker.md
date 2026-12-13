# Who asked: the Tahoma-Asker header

On a deployment with `TAHOMA_ASKER_KEY` set, a connection with `"asker": true`
(`{"id":"door","kind":"mcp","url":"https://door.example/mcp","asker":true}`) sends the
service a `Tahoma-Asker` header on every call: a compact JWS (EdDSA) Tahoma signs per
request, naming whose turn the call was made in. Without `asker`, the service gets none, so
a third-party server never sees Slack ids or channels it did not ask for. Without
`TAHOMA_ASKER_KEY`, no connection gets one and there is no key list. The sandbox cannot
set it: the proxy drops every `Tahoma-` header (or trailer) a call from the sandbox
carries, on every connection, and Tahoma adds the stamp after the request leaves the
sandbox. Other headers from the sandbox still go on, as before, so a service that checks
stamps must take who is asking from the stamp alone.

## No local sandboxes

A deployment with `TAHOMA_ASKER_KEY` runs no `local` sandboxes. A local sandbox runs as
Tahoma's own OS user, with its whole environment and data directory, so nothing Tahoma
holds can be kept from it; code there could read the key and sign for anyone. So Tahoma
refuses to start while `TAHOMA_DEFAULT_SANDBOX` or any coworker's current config is
`local` (except the root coworker's, which it sets to the default on start), and refuses
to create or change a coworker to one. Deleting a coworker still removes a local sandbox
it had from before. No sandbox gets `TAHOMA_ASKER_KEY`, even if `TAHOMA_SANDBOX_ENV`
lists it, and no connection's config may set a `Tahoma-` header.

Turn signing on only on a host where no local turn ever ran, or once every process an old local turn left behind is gone: such a process runs as Tahoma's OS user too, and a config change does not stop it.

## No stamps on a machine or Rex server

Every coworker on a `machine` sandbox or a Rex server runs as one OS user, so another
coworker there could read a turn's run token and get stamps naming that turn's person. A
coworker with an `asker` connection can't be put on `machine` or `rex`, and a turn that runs
in such a sandbox anyway, as while a move from `rex` to another provider waits on the old
sandbox, gets no stamp: its calls through an `asker` connection are refused.

## Claims

| Claim | |
|---|---|
| `iss` | Tahoma's `TAHOMA_PUBLIC_URL` |
| `aud` | the connection's URL, exactly: two connections to one URL share an audience, so a stamp for one is accepted by the other |
| `iat`, `exp` | signed at, and 5 minutes later |
| `jti` | a random id, for matching logs |
| `kind` | `human`, `cron`, `peer` (another coworker asked), `alert` (a listed alert bot woke it), `watch` (a message in a watched channel), `bot` (another app mentioned it), `webhook` (an outside service called one of its [webhooks](webhooks.md)), `choice` (a button press answering a question a turn no person started asked, or pressed by a different person than the one who started the asking turn; only the same person pressing their own question keeps `human`), or `shared` (an AG-UI turn: every AG-UI client signs in as one user) |
| `sub` | whose turn it was, only for `human`: a Slack user id, or `web:<email>` from the dashboard |
| `email` | the email of the Slack person whose turn it was (`sub`, with the same caveat), when this coworker's own Slack app was granted `users:read.email` and read it |
| `name` | that Slack person's real name, else their display name, as Tahoma last read it; only for a Slack `sub` |
| `from` | the coworker that asked, only for `peer` |
| `coworker`, `sandbox` | the coworker, and its sandbox provider: `e2b`, `docker`, `nitro` or `daytona` (a signing deployment runs no `local`, and signs nothing for a turn on `machine` or `rex`) |
| `run`, `conversation`, `channel` | the turn, its conversation, and its Slack channel (if any) |
| `thread` | the Slack thread's root timestamp, when the turn is in a Slack thread, a DM's included (a coworker answers each DM message in a thread): never for a DM conversation from before that, a dashboard, scheduled or AG-UI conversation |
| `message_ts` | the timestamp of the Slack message the turn's own sender wrote to start it. Left out when the turn started otherwise: a button press (its message is the coworker's question), a tailnet grant, the dashboard |
| `conversation_type` | always set: `im`, `mpim` (group DM), `private`, `public`, `ext_shared` (shared with another organization), `pending_ext_shared` (a share invitation not yet accepted), `web` (no Slack channel, or a dashboard or AG-UI person: see below), or `unknown` |

`conversation_type` is worked out once per turn, at its first stamp, and kept on the run.
A turn started by a Slack event whose envelope says `is_ext_shared_channel` is
`ext_shared` without asking Slack. Otherwise Tahoma calls `conversations.info` once, as
the coworker's own app, with a 3-second limit and no retry of its own, and reads
`is_ext_shared`, `is_pending_ext_shared`, `is_im`, `is_mpim`, `is_private` and
`is_channel`, in that order: a sign that the channel is shared wins over private or
public, and `is_mpim` comes before `is_private` because Slack marks a group DM private
too, so a group DM is `mpim`, never `private`. A turn whose person is a dashboard or
AG-UI one (`sub` `web:…`) is `web` wherever its conversation is, without asking Slack:
the dashboard can continue a conversation that started in someone else's Slack DM, and
that is not the dashboard person's own DM. When Slack refuses (a missing scope, say), does not answer in time, or says none
of these, the turn is `unknown` for the rest of it. Only a turn that calls an asker
connection makes that call.

## Slack scopes

A coworker with an asker connection asks Slack for three more bot scopes:
`users:read.email` (the `email` claim), and `groups:read` and `mpim:read`
(`conversations.info` on private channels and group DMs). Other coworkers' manifests are
unchanged, so they are never asked to reinstall for these. A coworker that gains an
asker connection gets the scopes in its manifest at Tahoma's next start
(`SyncSlackApps`), then shows the reinstall link until a person reinstalls its app, and a
workspace admin approves where the workspace requires it; until then its stamps have no
`email`, and private channels and group DMs are `unknown`.

## What a stamp proves

It proves a call was made while that person's turn was running in that coworker's
sandbox. It does not prove the person's own code made it: anything else running in the
coworker's sandbox at the time (another turn, a process an earlier turn left behind) can
make calls through the same connection.

So `sub` means "whose turn it was", not "who made this call". Each turn's run token is
on its harness's command line in the coworker's sandbox, and other code there can read
it (`ps`) while the turn runs; with it, that code gets stamps naming that turn's person.
So a coworker with an asker connection must set `max_runs` to 1, as one with an
`aws_role` must (`validate` refuses it otherwise): two people's turns never run in its
sandbox at once. That does not cover code that is still there when a later turn runs:
a process an earlier turn left behind (a `nohup` loop, say), or a teammate's dashboard
terminal into the sandbox, can read the later turn's token and get stamps naming that
person. Allowing more than one turn at a time, and closing those, needs each turn's
token kept from the rest of the sandbox (a sandbox or OS user per turn, and ending every
process a turn started); that is an open question for the owner.

## The key list and rotation

The key list is at `/.well-known/tahoma-keys` (JWKS, `OKP`/`Ed25519`), with no sign-in;
the load balancer must let it through as it does `/slack/events`. A deployment behind an
ALB that signs users in needs a rule that forwards that path without authentication
before turning `TAHOMA_ASKER_KEY` on. The signing key is
`TAHOMA_ASKER_KEY`, an Ed25519 seed of its own, not derived from `TAHOMA_SECRET_KEY`,
so replacing it never touches the key that seals stored secrets. The `kid` (the first 16
hex characters of the public key's SHA-256) names it. To rotate it:

1. Copy the current key's `x` from `/.well-known/tahoma-keys` into
   `TAHOMA_ASKER_KEY_PREVIOUS`, and set a new `TAHOMA_ASKER_KEY`.
2. Deploy. Each restarted process signs with the new key and publishes both, the new one
   first; the previous key only appears in the list and never signs. A process not yet
   restarted still signs with the old key, and a checker holding a list from a restarted
   process checks those stamps without refetching, so it doesn't flap between keys while
   the deploy rolls.
3. Once every process runs the new key and the last old stamp has expired (5 minutes),
   unset `TAHOMA_ASKER_KEY_PREVIOUS` and deploy again.

If the old key leaked, skip `TAHOMA_ASKER_KEY_PREVIOUS`: stamps it signed must stop
checking.

## Checking a stamp

To check a stamp:

1. Pin Tahoma's key-list URL, fetch it (cache it; fetch again on an unknown `kid`), and
   take the key whose `kid` the stamp's header names. Accept `alg` `EdDSA` only.
2. Verify the signature, then require `iss` to be Tahoma's URL, `aud` to be your own
   MCP URL exactly, and `exp` not passed (allow 30 s of clock skew).
3. Require `coworker` to be one you serve, and refuse `sandbox: local` (Tahoma signs
   none, but refusing costs nothing).
4. Act for `sub` only when `kind` is `human`; treat every other kind (`cron`, `peer`,
   `alert`, `watch`, `bot`, `choice`, `webhook`, `shared`) as no person.
5. Decide where you answer from `conversation_type`, `channel`, `thread` and
   `message_ts`, and refuse what you would not answer: `unknown` above all, which is
   what a lookup that failed looks like.
6. Take who is asking from the stamp only (`sub`, `email`, `name`): other headers come
   from the sandbox.

`internal/asker` has Tahoma's `Sign` and `Verify`.
