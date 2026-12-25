# Slack

Set `TAHOMA_ROOT_NAME` before creating the main app. Examples use the default, Tahoma. The app is managed manually, so update its Slack profile separately if you rename the bot later.

## Setting up

1. With `TAHOMA_PUBLIC_URL` set, `./tahoma slack-manifest > manifest.json`, create the
   root app from it at api.slack.com/apps while Tahoma runs (Slack checks the events URL),
   install it, then set `SLACK_APP_ID`, `SLACK_BOT_TOKEN`, `SLACK_SIGNING_SECRET`.
2. To let Tahoma create a Slack app per coworker, generate an app configuration token pair
   (api.slack.com/apps → *Your App Configuration Tokens*) and set `SLACK_CONFIG_TOKEN` and
   `SLACK_CONFIG_REFRESH_TOKEN`. Without it Tahoma still creates coworkers, reachable only
   from the dashboard.
3. A new coworker's app is created with `apps.manifest.create` when the requester
   confirms the coworker, and the confirmation page goes on to Slack's install screen
   (Slack requires one click; workspaces with admin approval queue it). After install the
   bot joins its channel. People mention a coworker named Paul Bunyan as `@paul-bunyan`,
   or as `@bunyan` if its `handle` is Bunyan. Tahoma asks for an optional handle when a
   new coworker's name is more than one word.

The configuration token pair is one person's: Slack gives a person one per workspace, and the
apps Tahoma makes with it are listed under that person's apps at api.slack.com/apps.
Tahoma rotates the pair at its first use and then before it expires (every 12 hours), and
keeps the current pair in Postgres; the pair in the environment is read only into a database
that has none. So give each Tahoma database its own pair: two deployments given one pair spend
the same refresh token, and one of them can no longer make or update apps. To replace a pair
Tahoma holds, delete the `slack.config_token`, `slack.config_refresh` and `slack.config_exp`
rows of its `kv` table, then restart it with the new one.

Slack reaches Tahoma only at `TAHOMA_PUBLIC_URL`, and Tahoma has no Socket Mode, so a
Tahoma on a computer without a public address needs a tunnel or reverse proxy in front of it
(Cloudflare Tunnel, Tailscale Funnel, ngrok). Set `TAHOMA_PUBLIC_URL` to that public
`https://` address (do not forward these paths over public HTTP), and forward only the paths
your setup needs:

- **Slack delivery and install:** `/slack/events` and `/slack/interactions` for Slack webhook
  delivery, plus `/slack/install/{coworker}` and `/slack/oauth` for app installation (with an
  authenticating load balancer in front, `/slack/install/{coworker}` and `/slack/oauth` can
  require sign-in; if public, rate-limit `/slack/install/{coworker}`).
- **Private one-time links people open:** `/confirm/`, `/setup/`, `/connect/`, and
  `/oauth/callback`. These are single-use bearer links that expire after 30 minutes (Slack
  `ask_choice` buttons expire after 7 days), and Tahoma stores only token hashes in the
  pending-action lookup tables (dashboard status events still carry the link text shown to the
  requester). `/connect/{state}` shows a confirmation page naming the coworker, service and
  requester before redirecting. Without an authenticating load balancer in front, a link's page
  is guarded only by the token in the link — keep token-bearing paths and OAuth query strings out
  of reverse-proxy access logs (or redact them).
- **Remote sandboxes (`e2b`, `nitro`, `daytona`, `machine`) only:** `/mcp` and `/mcp/c/`.
  Docker and `local` sandboxes reach Tahoma directly without the tunnel.
- **`tahoma machine` or lab workers only:** `/machine/`.
- **Optional endpoints:** `/.well-known/tahoma-keys` when signing `Tahoma-Asker` stamps
  (`TAHOMA_ASKER_KEY`, [Who asked](tahoma-asker.md)), and any others listed in
  [The dashboard's sign-in](deploy.md#the-dashboards-sign-in).

The dashboard requires OIDC sign-in (`TAHOMA_OIDC_*` and `TAHOMA_ALLOWED_EMAIL_DOMAINS`), an
authenticating load balancer (`TAHOMA_ALB_ARN` and `TAHOMA_ALLOWED_EMAIL_DOMAINS`), or
local-only dev login (`TAHOMA_DEV_USER` on a loopback `TAHOMA_PUBLIC_URL`; [Deploy](deploy.md#the-dashboards-sign-in)).
Without one of those settings, the dashboard answers `401` even over loopback, while Slack still
works. `TAHOMA_DEV_USER` refuses to start when `TAHOMA_ADDR` or `TAHOMA_PUBLIC_URL` is not a loopback host,
because a tunnel connects to Tahoma over loopback and would otherwise expose an unauthenticated
dashboard to anyone on the internet; use OIDC sign-in once a public address is exposed.

The address is in every app's manifest: when it changes, Tahoma sends the apps it made the
new manifest at its next start, and Tahoma's own app, made by hand, needs the new
`tahoma slack-manifest` pasted into its settings at api.slack.com/apps.

## How a coworker answers

All apps post events to the one `/slack/events` endpoint, and button presses to
`/slack/interactions`; Tahoma routes by `api_app_id` and verifies that app's signing
secret. A coworker answers its mentions, DMs, and follow-ups in threads it is already in,
except a follow-up that mentions someone else and not it ([Who answers in a
thread](#who-answers-in-a-thread)), and reads the channels it watches (below).

Every coworker's app is a Slack agent (`agent_view` in its manifest): Slack lists it under
Agents & tools and labels it an agent. While a turn runs in a thread, the thread's status
names what the coworker is doing ("Reading slack.go", "Running a command"; a file's name is
all it shows of a tool call's input), and Slack shows a stop button that cancels the turn
(`agent_session_stopped`; only a full member of Tahoma's workspace, not a guest, can
stop it, and the audit names who did).
Each new thread gets the conversation's title in the Agent sessions of the people in it.
An app needs the `assistant:write` scope for Slack to label it an agent, so an app installed
before that scope was added shows "Reinstall in Slack" on its coworker's page until a
person reinstalls it. Slack's Tasks tab is off. Tahoma's own app, made by hand, gets the
same from `./tahoma slack-manifest`, pasted into its settings, then a reinstall.
Each of its turns is told which conversation it is in: the channel's name and id, or a DM.

### No message is lost

Tahoma stores each event before it answers Slack, then handles it. Every event ends in
one of two ways: its turn is queued (`done` in the `slack_events` table) or Tahoma
decides not to answer it (`dropped`). A drop is logged as `slack event dropped` with its
reason, and the reason is kept in the row's `error` column alongside its channel, thread
and event timestamps for 24 hours, so it also appears on the coworker's **Slack events**
tab in the dashboard (`GET /api/coworkers/{id}/slack-events`). A routing drop's reason starts
with its code:

| Code | The message |
|---|---|
| `not-for-coworker` | isn't for the coworker: no mention, not a DM, not a thread it is in, not a watched channel; or it is the `message` copy of a mention, whose `app_mention` event starts the turn |
| `for-someone-else` | is a person's reply in a thread the coworker is in that mentions someone else (a person, an app, another coworker or a user group) and not it; the coworker's next turn in the thread shows it |
| `not-person-message` | is a person's edit or deletion, has no sender, or is the coworker's bot user's |
| `not-app-message` | is an app's edit, deletion or other event, not a new message |
| `own-message` | is the coworker's own; the coworkers it mentions are brought in |
| `app-not-mentioning` | is an app's that doesn't mention the coworker, or a reply in a thread in a channel it watches |
| `app-no-bot-user` | is an app's with no bot user to check, and `alert_bots` doesn't list it |
| `other-event` | has its turn from its other event (Slack can send a mention as both `message` and `app_mention`) |
| `app-loop` | is an app's (another coworker's or a bot's, watched or not) in a thread where apps have started `max_app_turns` (default 10) turns since a person wrote |
| `already-handled` | is a retry of an event another try handled |

Other reasons:

- The sender is not a full member of Tahoma's workspace (a guest, a deactivated account,
  or someone from another organization); the log shows which `users.info` field said so.
- The event comes from another workspace.

A failure is not a drop: a `users.info` call that Slack rate-limits or that times out, a
read of the thread's earlier messages that fails on Slack's side (one Slack rate-limits, or
refuses for good such as for a missing scope, starts the turn without them), a database
error, or a workspace still unknown because the root app's `auth.test` failed.
Tahoma retries such an event 30 seconds after each try, at most three times. If every
retry fails, it drops the event and logs the last error at Error level. An event Slack sent more
than an hour ago, as after a long outage, is dropped instead of retried. Slack's own
retries of an event start nothing new, and one event never starts two turns: the turn is
queued in the same transaction that marks its event `done`. A message waiting for a retry
still makes its thread the coworker's, so replies in the thread are answered meanwhile. A
stop press that is retried stops only the turns asked for before the press, and one whose
cancel fails is retried. A coworker's mention of another that cannot join the channel yet
is retried too, but a coworker that already took the handoff isn't joined again. A lab command's event is marked `done` in the same transaction as its job.
Once an event is `done` or `dropped`, its stored payload is cleared; the row keeps its id,
state and reason for a day.

The messages of one thread are queued in the order Slack sent them. A retried message is
the exception: it is queued after the messages that came during its 30-second wait.
A stop press doesn't wait behind them. A message is judged on the coworker's config when
its turn comes, so an `alert_bots` edit made while it waited applies to it. The order holds within one Tahoma process. With several processes behind one
address, two messages of a thread sent close together can be queued in either order.
A person's `users.info` result is remembered for five minutes, so a busy thread asks Slack
once. A failed lookup is not remembered. A failed `auth.test` for the root app is retried
every 15 seconds until it succeeds, with the token the app was attached with, and in the
background, so a slow Slack doesn't hold up Tahoma's other cleanup. A coworker new to a long thread reads at most 20 pages
(4,000 messages) of it.

### Every answer is delivered

A finished turn's answer reaches its Slack thread once. The run's `reply_state` records how
its delivery went, and its page shows it:

| `reply_state` | Meaning |
|---|---|
| `pending` | Tahoma is posting it |
| `posted` | every part is in the thread |
| `skipped` | nothing was meant for Slack; `reply_error` says why (a watch, peer, or quiet turn with nothing to say, a check-back turn with nothing to say while another is to come, a conversation with no Slack thread, a turn another run continues) |
| `failed` | Slack refused it; `reply_error` holds the reason (Slack's error when it is one you can act on, such as `channel_not_found`; otherwise a generic one), the log has a `reply failed` line with the details, and the run's page says the answer was not delivered |

An answer longer than one message's 12,000 characters is posted as several. Tahoma cuts
it at a paragraph break where it can, never inside a character, and closes a code block it
cuts at the end of one message and reopens it in the next. An answer past 39,000 characters
is cut there and says so; the full answer is on its run's page.

A part Slack fails to take (a 5xx, a timeout, `internal_error`) is posted again, at most 3
times, half a second later and then twice as long each time. A rate limit waits as long as
Slack's `Retry-After` asks, up to 30 seconds. `reply_parts` counts the parts posted, so a
process that takes over a delivery, after the one posting it stopped, posts only the parts
after those. Only the part in flight when a process stopped can appear twice. A process
retries a part only while it still holds the run, and a part whose count the database
didn't take leaves the run to the process that takes it over, which posts the rest.

A scheduled turn's first post starts its thread. If a tool's post, such as an `ask_choice`
question, started it first, the answer goes into that thread instead of starting another.

## Coworkers and other apps in a thread

Coworkers can bring each other into a thread: in Slack conversations each one is told the
others' handles (also in `list_coworkers`), and another coworker's message wakes one only
by mentioning it. That turn counts as the mentioning coworker's (`peer`), so the
management tools and `request_secret` refuse it. If the coworker's entire answer is
`NO_REPLY`, nothing is posted to Slack (and its thinking reaction and status are
cleared). Any other app with a bot user in Tahoma's workspace, such as Devin, wakes a
coworker the same way: only by mentioning it, in a turn that counts as the app's (`bot`),
with the same limits. The turn names the app as `<@id>`, so the coworker can mention it
back. Each app-started turn in a thread sees `app turns in this thread since a person
wrote: N of M` in its prompt. When `M >= 3` and the streak reaches `M - 2`, Tahoma posts
once per streak: `"2 AI turns left before I pause this thread. A person's reply resets it."`
After `M` turns from apps in a thread (`max_app_turns` on the coworker, or
`TAHOMA_MAX_APP_TURNS`, default 10), coworkers stop answering apps there until a person
writes. An app without a bot user,
such as an incoming webhook, wakes a coworker only as an alert sender ([Alerts](aws.md#alerts-and-aws-access)). A
coworker mentioned in a thread for the first time also gets what was said there before,
and its later turns there get what others wrote since (below).
A coworker that another coworker mentions in a public channel it isn't in joins the
channel and answers: Slack sends an app no events from a channel it isn't in, so Tahoma
takes the mention from the copy Slack sends the mentioning coworker's app. A private
channel can't be joined; a person adds a coworker there with `/invite`.

### Who answers in a thread

For a person's reply in a thread a coworker is in:

- A reply that mentions the coworker is answered.
- A reply that mentions someone else, and not this coworker, doesn't wake it: a person, an
  app, another coworker or a user group, even in passing. The coworker's Slack events tab
  shows the reply dropped as `for-someone-else`. `@here` and `@channel` don't count, since
  they mention everyone.
- Any other reply is a quiet turn ([Quiet thread replies](#quiet-thread-replies)): the
  coworker decides whether it calls for an answer, with what was said in the thread to go
  on.

A turn of a coworker in a thread it is already in also shows, after its message, what
others wrote there after the message of its last turn: the replies that didn't wake it,
and other coworkers' and apps' answers, with the names of the files posted with them. It
copies none of those files, since a turn's files go along with each question it asks with
`ask_coworker`. Its own messages are left out, and a DM, where every message wakes it,
shows nothing more. This read and a first turn's both leave out what a person or an app's
bot user outside Tahoma's workspace wrote (a guest, someone from another organization, a
deactivated account), with its files: one that can't start a turn doesn't reach one
through the thread either. So is a message whose author Slack refuses to look up for good,
or rate-limits, so no later reply in the thread waits on it. An incoming webhook's message
has no user to check: a catch-up keeps it only from a bot on the coworker's `alert_bots`
list, the webhooks that can start its turns, while a first turn keeps it, since whoever
brought the coworker into the thread may be asking about it. In both, a credential (one of
the coworker's secrets, or a token of a known shape) is masked, as in run output, since the
history goes into the turn's stored prompt. An alert's turn that gets the coworker's
`aws_role` gets no catch-up: only the alert steers a turn with AWS credentials.

## Watching channels

A coworker can watch channels, for alerts, incidents or requests posted there that don't
mention it: `watch` in its config lists channel ids (`C…`). Watching only adds turns: a
mention, and a person's reply in a thread the coworker takes part in (it was mentioned or
has posted there), wake it as in any channel. Any other message there starts a `watch` turn
in its thread: a person's, and an app's that is not a reply in a thread, if a mention from
that app would wake the coworker. An app's reply in a thread still needs a mention, so two
coworkers watching one channel don't answer each other without end, and an app's watched
message counts toward the limit of 10 app turns in its thread, as its mention would. The turn's prompt says
the message doesn't mention it and to answer `NO_REPLY` when nothing calls for it; then
nothing is posted, nor when the turn fails or is cancelled (the dashboard shows the run).
While the turn runs, the coworker reacts to the message with 👀 and takes it away when the
turn ends, whether or not it posted. It doesn't show the thinking status a mention's turn
shows, which says an answer is coming. A watch turn has no person's authority. The coworker
must be in each channel: Slack sends an app the messages of the channels it is in
(`message.channels`, `message.groups`, which every coworker's app already subscribes to).
Watching is off until a person turns it on: on the Config tab, or by asking
the coworker or Tahoma, whose `update_coworker` sends the asker a link that shows the
channel and changes nothing until they confirm. Coworkers are told to set `watch` only when
a person asks, and a turn no person started (a watch turn included) can't ask for it, nor
can the answer to its `ask_choice` question: a press on a question a turn no person
started asked (or pressed by someone other than the person who started the asking turn)
starts a `choice` turn, which has no person's authority, whoever pressed. New questions use
`answer-` buttons so older processes ignore them during a deploy, though any pending
`choice-` button posted before the upgrade keeps its old handling until every old
`/slack/interactions` handler is drained. Each
watched message costs a model turn, so watch only channels where that is worth it.

## Answering DMs

A coworker answers a person's DM message in a thread of its own, as Slack's agent DMs hold
each conversation in a thread: each top-level DM message starts a new conversation, and so
a new harness session, and a reply in its thread continues it.

## Quiet thread replies

A person's reply in a thread a coworker is in that mentions no one, or only `@here` or
`@channel`, is a quiet turn (outside a DM or a group DM, whose replies are answered): it
may be for someone else in the thread, so the coworker decides. Its prompt says the reply
doesn't mention the coworker and
tells it to answer only if the reply is for it or it can add something useful no one has
said, and otherwise to answer `NO_REPLY`. Then nothing is posted, and the thinking status
the turn showed while it ran, as any turn does, is cleared. Nothing is posted if the turn
fails or is cancelled either (the dashboard shows the run). Any other answer is posted as
usual. The turn stays a `human` turn, with its person's authority. A mention and a DM are
unchanged: `NO_REPLY` in them is posted as text, and once a conversation has had a quiet
turn, their prompt says `NO_REPLY` is not available.

## Calling the people a card waits on

With `call_people` on ([Thread and message settings](#thread-and-message-settings)), a
coworker's answer in a Slack thread, while its conversation's [status
card](dashboard.md#status-cards) is `waiting` or `stuck`, ends with one line that mentions the
people the card's `needs` names. Only an answer from a turn that succeeded does, not the notice
Tahoma posts for a turn that failed or was cancelled:

> Waiting on @Daniel Reyes: to approve the accruals

The mention is what makes Slack notify them: there is no message of its own and no button.
A person is found by their whole name as Tahoma knows it from Slack, in any case and between
word boundaries, so a first name alone, or a name Tahoma has never seen, calls no one.
Longer names win over shorter ones inside them, and a line mentions at most 3 people. A name
two people share calls neither, and a coworker's bot is never called; neither lets a shorter
name inside it call someone else. A person is called only when Slack's `users.info` says they
are a full member of Tahoma's workspace, as for [a DM](#sending-a-dm): not a guest, a bot, or
someone who left. When the names lead `needs`, the line leaves them out after
the mentions. The rest of `needs` is text: Slack syntax in it, such as a user group's
mention or a Markdown link, shows as written, so it notifies no one and links nowhere. Each person is called once per
conversation, so a later answer calls only someone the card newly waits on. A DM, whose one
person reads every answer, and a conversation outside Slack get no line. The line is part of
the answer: it is scanned for credentials, and goes out under the coworker's
`no_broadcast_pings`, as the rest of the answer does. An answer cut to Slack's length still
ends with it, and a delivery that resumes after a restart posts the line the first attempt
made.

## Reminders for open requests

When a coworker saves a `waiting` or `stuck` [status card](dashboard.md#status-cards)
with a new request in `needs`, it sends a Slack DM right away and follows up every
24 hours. Reminders stop when the recipient replies in the original conversation or
the coworker closes the request. Each DM includes the request and a link to answer
in the original Slack thread or on the dashboard. Follow that link so the reply counts.

Tahoma picks one person who has spoken in the conversation. It uses Slack mentions
saved from `needs` first. Without mentions it checks the full name in `who`, then names
in `needs`. If none match a participant, it asks the first human who spoke to follow up.
Messages from people in watched channels count too. A reply in the original Slack
thread counts even if it mentions someone else and the coworker stays quiet.

Tahoma skips local dev identities. Matching a dashboard participant by verified email
requires `users:read.email`. The recipient must be a full workspace member. For Slack
conversations, Tahoma checks current access even when dashboard scoping is off.
If the app lacks permission to check a private channel (`groups:read`) or group DM
(`mpim:read`), it skips the reminder.

This applies to every unpaused coworker with Slack connected, independently of `call_people`.
At startup and every five minutes Tahoma checks for reminders due, including requests
already on **Needs a person**. After downtime it sends at most one overdue DM per
request, then waits another 24 hours. Editing the headline or steps, or switching
between `waiting` and `stuck`, keeps the same recipient and schedule. Changing `needs`
or reopening a closed request starts a new one.

## Files

Files posted with a message (screenshots, photos, PDFs, logs, any file) reach the turn it
starts, and a coworker mentioned in a thread for the first time also gets the last 10 files
posted there before. When the turn starts, Tahoma downloads each file with the coworker's
bot token (scope `files:read`), up to 20 MB each, copies it into the sandbox at
`attachments/<file id>/<name>`, and lists the paths in the prompt. The harness opens them with
its own tools: Claude Code's Read shows it images and PDFs, Codex has `view_image`. The token
goes over HTTPS to `files.slack.com` and to no other file host, so a file another app keeps
elsewhere is listed as not copied, and so is one Slack refuses; the coworker can tell the
person why. The dashboard shows a turn's files under its message. A coworker asked with
`ask_coworker` gets the files of the turn that asked, fetched by the asker's app, since its
own may not be in that conversation.

A coworker posts a file of its own, a screenshot, a chart or a report from its sandbox, with
`post_file`: Tahoma reads it (up to 20 MB) and, with scope `files:write`, uploads it to the turn's Slack conversation,
in its thread, through `files.getUploadURLExternal` and `files.completeUploadExternal`. Its
name, its comment, and the file when it is text are scanned as an `ask_choice` question is:
one holding a credential, the turn's own Tahoma token included, is not posted, and the run
is flagged unless that token was all it held. A scheduled turn's first file starts its
thread, with the comment (or the file's name) as a message of its own, and the turn's other
files and its answer follow there. A conversation outside Slack, such as the dashboard's or
one `ask_coworker` started, has nowhere to post.

## Sending a DM

A coworker sends a person a direct message with `send_dm`, given their Slack user id: the
`U…` in a mention, or one a service it uses gives, such as a `slack_user_id`. It may be
telling whoever is on call about an alert it is looking into, or doing what a person asked
(find someone, then DM them). It works in any turn, a watch or alert turn included, so
anyone who can start a turn can have the coworker DM a person, as they can have it mention
one in a thread. The DM comes from the coworker's own app (`conversations.open`, then
`chat.postMessage`, with scopes every coworker's app has). Only a full member of Tahoma's
workspace gets one, checked with `users.info` as for who starts a turn: not a guest, a bot,
or someone from another organization. The message is scanned as an `ask_choice` question
is, and goes out as the coworker's answers do, in Markdown blocks and under its
`no_broadcast_pings` setting.

Tahoma starts the message with a line saying where it came from. When a person started the
turn, the line names them (`Sent at @Ada's request:`; a dashboard user by email, and nobody
for AG-UI, whose clients share one user): a DM asked for in another DM would otherwise not
show who asked, and putting it first puts it in notification previews ahead of the
coworker's words. When the turn's conversation is a thread in a channel, the line links to
it (`chat.getPermalink`), because the person's reply in the DM goes to the coworker's DM
conversation with them, which has none of the thread's context. A turn in a DM gets no
link, since only that DM's person can open one. A DM is one Slack message: with its line,
it is at most 12,000 bytes, and the tool refuses a longer one, where the answers' splitting
into several messages would leave later parts without the line. Each DM is a `dm` row in
the coworker's audit log, naming the person and the run.

## Posting in a channel

A coworker posts a new message in a Slack channel with `post_message`, given the channel's
`#name` or its id. A person asks for one from a thread in another channel, a DM, the dashboard
or a [voice call](dashboard.md#voice-calls), none of which is that channel, so the coworker's
answer can't land there. Only a turn a person started can post, as only one can create a
schedule, which also posts in a channel it names: a turn no person started (a schedule, a
watched message, an alert, another coworker, a button press) is refused, and answers instead. A
manager (every dashboard user, and the Slack users in `TAHOMA_MANAGERS`) can have it post in
any channel its app can; anyone else, only in the workspace's public channels, as
`conversations.info` describes them. Slack checks only the app's membership, so through the app
a person outside a private channel, or one shared with another organization, could post there.
A turn that names no one who asked can't post: an AG-UI client's, since AG-UI clients share one
user, or a local dev login's. The post comes from the coworker's own app (`chat.postMessage`).
When Slack answers `not_in_channel`, for a public channel the app isn't in, the app joins it
(`conversations.join`) and posts again. A private channel needs the app invited, and its id,
since `conversations.list` shows an app only public channels. The message is scanned, signed
and sent as a DM is ([Sending a DM](#sending-a-dm)): it starts with the line naming who asked and
linking the turn's thread, and with that line it is at most 12,000 bytes. No conversation of
the coworker's has the thread a post starts, so a reply there reaches the coworker only when it
mentions it, in a new conversation. Each post is a `post` row in the coworker's audit log, by
the person who asked, naming the channel and the run.

## Retrying a DM or channel post

Within a run, `send_dm` and `post_message` each treat the same destination ID and original
Markdown as one send, even across harness retries. To deliberately repeat an identical
message, give the repeat a distinct `delivery_id`. Keep that ID on retries. Reusing an ID
for a different message or destination in the same run and tool is refused.

Tahoma records the intent before posting. After checking permissions again, a retry
returns the original confirmation if Tahoma saved Slack's message timestamp. A definite
refusal allows another attempt. If Slack's response is lost or Tahoma stops between
recording the intent and saving the result, delivery is **unresolved**. The tool reports
this on retry and the run shows a warning at completion. Check Slack before sending again.
The message may already be there, or Tahoma may have stopped before it reached Slack.

## Name and picture

A coworker changes how it appears in Slack when a manager asks it to, with `update_profile`.
Its display name, the name Slack shows above its messages (old ones too), is sent with
`apps.manifest.update` and then saved as `display_name` in its config; Slack shows it within
about a minute, without a reinstall. Its picture is a PNG, JPEG or GIF in its sandbox, such as
one just posted in Slack: Tahoma takes the middle square, scales it to 512 pixels, and sets
it as the app's icon with `apps.icon.set`. Both use Tahoma's app configuration token, so
they work only for apps Tahoma made; Tahoma's own, made by hand, is changed at
api.slack.com/apps. The `@handle` stays: Slack makes it from the display name at the app's
first install and keeps it. The dashboard shows each coworker's Slack picture beside its name,
from the link `users.info` gives for its bot user. Tahoma stores the link when the app is
installed, when `update_profile` sets a picture, and at every start, which picks up a picture
a person set at api.slack.com.

## Renaming

A person renames a coworker with **Rename** on its dashboard page, which acts at once, or by
asking Tahoma, or the coworker itself, in Slack: `rename_coworker` asks them to confirm, as
for any change, and nothing changes until they press Confirm. A rename changes the
coworker's name everywhere Tahoma shows it (the dashboard, prompts, commits, other
coworkers' lists), its Slack app's name, and its bot's display name, which becomes the new
name in lowercase with hyphens, or the handle given with the rename. Tahoma sends Slack the
new manifest with `apps.manifest.update` first and saves the name only once Slack accepts it;
Slack shows it within about a minute, without a reinstall. A rename is a fresh identity: the
new revision's `handle` is the one given, or none, and its `display_name` is cleared. The
coworker's id stays: Finch renamed Falcon is still `finch`, so its dashboard URL, sandbox,
memory, secrets, sign-ins, history and running turns are untouched, and tools find it by its
new name or its id. No coworker can be created as, or renamed to, another coworker's name or
id. Tahoma's own coworker can't be renamed. Whether the `@handle` people type follows the
new display name on an app that is already installed has not been checked against Slack.
`tahoma rename-coworker ID NEW-NAME`, run on the server, changes the id as well, and
running processes see it only after Tahoma restarts; it is for changing an id.

## Manifest updates

When Tahoma's app manifest changes (scopes, events, interactivity), it updates every
Slack app it created the next time it starts (`apps.manifest.update`), so existing
coworkers get the change with the deploy that ships it. A coworker's changed `handle`, or a
`display_name` changed in the dashboard, reaches its app the same way, at Tahoma's next
start. New permissions still need a
person to approve them: Tahoma records the scopes each install granted, and a coworker
granted fewer than the manifest now asks for shows a **Reinstall in Slack** link on its
dashboard page. The root app was made by hand, so update it yourself from
`tahoma slack-manifest`.

Changes to the apps Tahoma made (creating one, a rename, a display name, and each app of
that sync) run one at a time across all Tahoma processes. Each change holds a lease
(`slack.apps.claim` in the `kv` table) rather than a database transaction, and the sync
releases it between apps, so a rename made during a long sync waits for one app, not for the
whole sync. A change that waits more than 30 seconds gives up with "another Slack app change
is in progress; try again in a minute". A process that dies holding the lease frees it two
minutes later.

The manifest of a coworker with an asker connection, or of every coworker when
`TAHOMA_SCOPE_CONVERSATIONS=true`, also asks for `users:read.email`, `groups:read` and
`mpim:read` (for `Tahoma-Asker` stamps — see [Who asked](tahoma-asker.md) — and for
scoping private dashboard conversations); when `TAHOMA_SCOPE_CONVERSATIONS=false`
(default), other coworkers' apps omit them. If you enable `TAHOMA_SCOPE_CONVERSATIONS` on
an existing deployment, previously installed coworker apps missing those scopes show
"Reinstall in Slack" until reinstalled. The email is kept per coworker app, as that app last
read it, and dropped when its lookup returns none: granting the scope to one coworker's
app does not put the email in another coworker's stamps. It is kept only for a person who
starts a turn or presses a button, not for one whose message is only in a thread's history.

## Thread and message settings

Set in the JSON on the dashboard's Config tab, per coworker, and off (or default) unless set.

```json
"keep_thread_root": true,
"no_broadcast_pings": true,
"call_people": true,
"max_app_turns": 20
```

- **`max_app_turns`** overrides the deployment default (`TAHOMA_MAX_APP_TURNS`, default `10`) for how many app-started turns may run in a Slack thread since a person last wrote. `0` uses the deployment default.

- **`keep_thread_root`** changes what a coworker is shown of a thread it is first mentioned
  in. Tahoma gives it the thread's earlier messages, at most 20,000 bytes. Normally, when
  there are more, the oldest go, the thread's first message with them. With this on, the
  first message stays, a line says how many messages were left out (`[… 12 earlier messages
  left out …]`), and the newest messages fill the rest of the 20,000 bytes, each whole
  except possibly the very newest if it alone is too big. A first message over 10,000 bytes
  is cut to its first 10,000, so the newest messages get about half. A
  thread that fits is shown whole either way.
- **`no_broadcast_pings`** keeps the coworker's Slack messages from notifying a whole
  channel. `<!here>`, `<!channel>` and `<!everyone>`, with or without a label
  (`<!here|here>`), become the plain word (`here`, `channel`, `everyone`) in what the
  coworker posts, including the question on a button prompt. A `<@U…>` mention is left as
  written, because coworkers bring each other in with it. Other special mentions, such as
  user groups, are not changed.
- **`call_people`** ends the coworker's answer in a Slack thread with a line that mentions the
  people its status card waits on, each once per conversation ([Calling the people a card
  waits on](#calling-the-people-a-card-waits-on)).

## Goals in Slack

When [`TAHOMA_GOALS_ENABLED`](configuration.md) is `true`, you can start, follow, redirect,
approve, accept, and stop [goals](goals.md) directly in Slack (when `false`, coworkers and
the root app behave identically to before and goal tools are not registered):

- **Starting a goal:** Mention a coworker to run a goal on that coworker, or mention the root
  coworker (`@tahoma`) to start an isolated ad hoc goal (a temporary coworker runs the work,
  never the root coworker itself). Coworkers call `start_goal` (with optional `plan_first: true`
  for large or unclear goals), which is allowed only in a turn a person started (never in
  AG-UI, scheduled, webhook, watch, peer, bot, alert, choice, poll-callback, or goal turns).
  Tahoma stores the person's own message word for word as the objective (excluding earlier
  thread history) and keeps coworker notes separate in `context`. When it is not clear that the
  person asked for a goal (or in an unmentioned quiet thread reply), Tahoma posts a
  confirmation card with **Start goal** and **Cancel** buttons that only the requester can
  press; pressing **Start goal** upgrades that message in place into the live progress card.
- **Live single-message progress card:** A goal's swarm turns run in conversations without a
  Slack channel, so raw agent chatter stays off the thread. Instead, Tahoma's own code posts
  one Block Kit progress card in every linked Slack thread and edits it in place with
  `chat.update` as tasks, agents, proposed plans, CI checks, open questions, ready results, and
  final states change (posted by the coworker's app, or the root app for ad hoc goals).
  Untrusted text is masked for credentials, stripped of broadcast mentions, and escaped before
  posting. Buttons use fixed code-owned labels: **Stop**, **Approve plan** / **Revise** (plus
  **Edit on dashboard** for task/check edits and question answers) when a plan awaits review,
  **Approve** / **Decline** for open questions, **Accept** / **Send back** for ready results,
  and **Open in dashboard**.
- **Multiple goals in one thread:** Each live card's **Stop** button stops only that goal
  (owner or manager only). If a thread has two or more open goals and no ordinary chat turns
  are running, Slack's thread-level Stop button (`agent_session_stopped`) never guesses — it
  lists the open goals and asks you to press the specific card's **Stop** button or write
  `stop goal #<id>`. Explicit replies naming `goal #<id>: <message>` (or pasting a goal card's
  permalink) forward straight to that goal; a coworker's `message_goal` tool also refuses to
  guess in a multi-goal thread if the person's message did not name a goal.
- **Waiting DM reminders:** When a goal enters `needs_person`, `ready`, or `planning` awaiting
  plan approval, Tahoma sends the owner a Slack DM right away and follows up every 24 hours
  until the decision is answered or the goal ends (using the coworker's Slack app, or the root
  app for ad hoc goals). The DM includes **Approve plan** / **Revise**, **Approve** /
  **Decline**, or **Accept** / **Send back** buttons along with links to the dashboard and
  Slack thread, so a goal started from your terminal or dashboard can be approved or accepted
  in Slack too. Thread replies do not cancel goal reminders because messages never answer an
  open approval. For goals started in a private Slack channel or DM, Tahoma checks current
  channel membership before DMing and skips if the app lacks permission to verify access.
- **Verified Slack and dashboard identity pairing:** Tahoma pairs a Slack workspace member with
  a verified dashboard email (`web:<email>` from OIDC or ALB — never local `dev:` login) using
  Slack's `users.lookupByEmail`, verifying full workspace membership and invalidating the pair
  immediately if the Slack user is deactivated or changes email. Paired identities share goal
  ownership for approvals, rate limits, **My goals**, and the dashboard waiting badge. Looking
  up dashboard users in Slack requires the `users:read.email` scope (granted when
  `TAHOMA_SCOPE_CONVERSATIONS=true`, on coworkers with an asker connection, or added to the
  root app's manifest). Without `users:read.email`, Tahoma degrades cleanly by treating Slack
  and dashboard identities as separate people: a goal started in Slack is answered in Slack.
