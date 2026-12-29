# Dashboard

The dashboard is at Tahoma's address, for everyone signed in via OIDC, an AWS load balancer, or local dev login
([The dashboard's sign-in](deploy.md#the-dashboards-sign-in)). By default, everyone signed in sees all of it:
every coworker's conversations, Slack DMs and private channels included, with each turn's
prompt (the messages it was given, a thread's history among them) and its answer. When
`TAHOMA_SCOPE_CONVERSATIONS=true`, Tahoma resolves the signed-in viewer's email in
Slack and scopes Slack conversations to their channel and DM participants — public channels
to full workspace members, private channels and group DMs to channel members, direct
messages to that DM's participant, and `ask_coworker` child conversations by inheriting
their ancestor conversation's visibility — while exempting Slack managers listed in
`TAHOMA_MANAGERS` (either their resolved Slack user ID or `*`), failing closed on
missing scopes or lookup errors, and keeping root non-Slack conversations (dashboard web
chats, AG-UI sessions, voice calls, scheduled non-Slack runs, and goals started from the
dashboard or `/mcp/goals`) visible to signed-in users (goals started from a Slack thread
inherit that thread's visibility, and only a goal's owner can decide its approvals).

- **Overview**: who is needed, first. A line of facts (how many asks need a person, how many
  coworkers are at work, the last day's turns and spend), then **Needs a person**: every
  stuck or waiting [status card](#status-cards), the longest wait on each page first, each with **Reply**
  and its Slack thread (goal cards open the [goal's page](#goals) directly with no **Reply** button,
  because messages never answer goal approvals). Then, in a dashed strip, what someone who runs Tahoma must look at
  (the open [problems](problems.md), each with whose move it is, turns flagged for a credential and not yet reviewed ([Flagged turns](#flagged-turns)), a
  Slack app that needs reinstalling, turns that failed in the last day), the work that is
  **Moving**, and every coworker as a card: its picture, name and state, then what it is doing
  (the conversation its turn is in) or when it last worked, its turns that failed in the last
  day, and its flagged turns no one has marked reviewed. With nobody needed and nothing to fix, it says "All quiet". On a
  phone it is one screen: each ask as a two-line card with Reply, a line for moving work, and
  the coworkers' cards two across.
- **Studio** (at `/studio`): a live eye-level 3D studio where coworkers work across four connected
  zones (Loft, Café, Conservatory, and Ops Bay). **Overview** shows the whole floor from above,
  and **Walk In** (`F`) enters true First-Person View at the studio's glass entry doors with
  pointer-lock or click-drag mouse-look, `WASD` walking (`Shift` for brisk walk), wall-sliding
  collisions, an interactive floorplan **Mini-Map** (`M`), and contextual proximity prompts (`E`
  to inspect/unblock coworkers, brew and carry a steaming espresso to any desk, toggle the Loft
  vinyl console, ring the Café shipping bell, inspect the live rolling team whiteboards, pet
  the A\* studio companion, or greet the autonomous **Matic** floor-cleaning robot patrolling
  across all four zones; `V` to call a nearby coworker). Press `/` to search by name, group,
  task, or zone and `Enter` to jump to the first match. Switch between **Morning**, **Golden**,
  and **Rainy Night** atmospheres, toggle opt-in Web Audio spatial soundscapes (floor footsteps,
  nearby keyboard typing, vinyl lo-fi, espresso steam, and Ops hum), and inspect live Ops Bay
  cluster telemetry and external service call pulses (`stage.services`). Coworkers earn desk
  upgrades (succulents, brass stars, and golden trophies) and Loft Trophy Shelf milestones from
  live activity and unblocks, with celebratory confetti bursts on completed runs and assists.
  Click a coworker to glide over their shoulder and read their live dual monitors (streaming
  recent tool events alongside their current status card), with inline **Reply**, one-click
  **Call** (ringing their desk phone so they pick it up to their ear and talk while typing
  one-handed if actively working, powered by `/api/voice` when `OPENAI_API_KEY` is set), and
  animated handoff arcs plus desk-to-desk walks when coworkers delegate with `ask_coworker` or tag
  each other. **Coffee** walks the selected coworker to the café's espresso machine and back to
  their desk with a mug, the camera following; only the Studio's picture changes, not their work.
  On their own, coworkers idle for ten minutes or more now and then take a coffee break, a desk mug
  steams for five minutes after a coffee run, and a coworker the page saw working reacts at the
  desk when the work ends: a thumbs-up after 30 seconds or more of it, a stretch after two minutes
  or more, a facepalm when the last turn ended in an error.
  Studio reads `GET /api/stage` and includes animated coworkers and furniture. Optional 3D
  `.glb` avatars, props, retargeted animation clips, PBR textures, and HDRIs load
  from `TAHOMA_STUDIO_ASSETS_URL` (or `TAHOMA_STUDIO_ASSETS_DIR`).
- **Skills** (at `/skills`) opens the [skill library](coworkers.md#skill-library).
  Draft or import a skill, try it on a sample and review proposed versions.
  Publishing a version leaves each coworker's selection in Config unchanged.
- **Goals** (at `/goals`, visible when [`TAHOMA_GOALS_ENABLED`](configuration.md) is `true` or `drain`):
  lists and starts [goals](goals.md), opens each goal's detail page (`/goals/<id>`), and displays
  a waiting-count badge in the sidebar for goals awaiting the signed-in owner ([Goals](#goals)).
- **A coworker's page**: what it does and is doing, with **Pause**, **Rename**, **Delete**
  and, with `OPENAI_API_KEY` set, **Call**, and its setup in an About box. **Delete** asks
  once, then removes the coworker as `delete_coworker` does ([Tools](tools.md#authority)),
  with no Slack needed. A coworker with a lab grant takes a lab admin to delete, and one with
  a standing tailnet grant the person who created it, as taking either grant away does.
  Tahoma's own page has no Delete, Pause or Rename. Its five tabs: **Conversations** (each Slack thread or dashboard
  chat, with every tool call, file and cost, and a link each way where one coworker asked
  another ([Handoffs](#handoffs)); start one here — live updates stream over SSE
  via Postgres `LISTEN`/`NOTIFY` with a 5-second fallback, a 20-second keep-alive comment,
  and `Last-Event-ID` reconnect so no retained events are missed or repeated), **Config** (a
  unified **Files & config** card with rendered Markdown for `.md` files, syntax-highlighted
  Shell/JSON/code for `.sh` and `tahoma.json`, inline **Edit / Preview / Save** per file and
  **Export bundle**; [behavior & channels in words](#the-config-and-access-tabs); live **Schedules**
  with Pause/Resume/Delete; **Ask Tahoma**; and revisions with diffs and rollback), **Memory** (saved files and [backup size](problems.md#skipped-memory-backups)), **Access** (unified **Connections** with sign-in
  state, **Connect**, **Revoke** and **Remove**; **Secrets**; **Temporary access** for AWS and
  Tailscale; and **Repositories**), and **Ops** (sub-tabs for **Activity** audit log, **Slack
  events** for the last 24 hours via `GET /api/coworkers/{id}/slack-events`, and, for `e2b` and
  `nitro` sandboxes, **Resources** and **Terminal**). Direct links to `/c/{id}/schedules`,
  `/c/{id}/activity`, `/c/{id}/slack-events`, `/c/{id}/resources` and `/c/{id}/terminal` continue
  to open the matching section.
  **Conversations** shows ten threads per page, latest turn first. Use **Previous** and
  **Next** to change pages. Searching titles covers the full history and starts on page one.
- **Turns** (at `/runs`, or `/turns`): every turn, newest first, by state and coworker: a
  Slack thread with three turns is three rows here and one on its coworker's **Conversations**
  tab. A row opens its conversation, where a running or queued turn has **Cancel**. Its
  **Flagged** tab lists the turns the leak scan flagged ([Flagged turns](#flagged-turns)).
- **Analytics** shows a [team recap](#analytics), activity and spend for the last 24 hours,
  7, 30 or 90 days, with a filter for one coworker.
- **Audit log**: who created, changed, paused, renamed or deleted a coworker, set a secret,
  or signed one in to a service or revoked it; each call through a connection; terminals
  opened; DMs sent; messages posted in a channel; AWS and tailnet access granted; and personal
  access tokens created or revoked. A config change names the fields and
  skills it changed. Each entry is also in Tahoma's log ([Deploy](deploy.md#running-in-production)).
- **Settings**: what applies to every coworker. **Turn off recording** stops coworkers'
  automatic SageOx recording from their next turn ([SageOx](sageox.md#turning-recording-off)).
  When goals are enabled, Settings also includes [**Access tokens**](#access-tokens) (`tat_…`)
  for connecting coding agents to `/mcp/goals`.
- **+ New** creates a coworker from a form, or from a folder another Tahoma exported.
  **+ Group** makes a group in the sidebar; drag coworkers into it, and collapse it. A
  collapsed group still lists its coworkers with a turn running, and the one whose page is
  open. The palette icon picks one of 13 themes. The dashboard works on a phone.
- **⌘K** (Ctrl+K off a Mac) jumps to a page, a coworker or a conversation, or opens **+ New**,
  **+ Group** or the theme picker: type part of its name (a conversation's title), or a
  coworker's group, and press Enter. Conversations come from every coworker, latest turn first
  (`GET /api/conversations?q=`).

Use **Previous** and **Next** to browse ten items at a time in the skill library, pending
reviews, the skill picker and schedules in Config, connections in Access, operator issues,
and the coworker table in Analytics, and twelve cards at a time in Overview's coworker grid.
Each list pages independently. Searches
and filters cover the full list and return you to page one. All versions of a skill stay
on one card, and choosing skills across pages keeps your selections in the same Config draft.

## Analytics

Each turn counts when it was queued, by hour or day in your time zone. **Conversations**
counts each conversation once if it had a turn in the period. **People asking** counts
distinct people who started turns. **Turn success** divides successes by successes plus
failures, leaving out cancelled and unfinished turns. The arrows compare with the preceding
period of equal length.

- **Next** cycles through highlights. **Replay handoff** traces a question and its answer
  between two coworkers and links both conversations. The count includes answers returned
  during the period, excluding mentions and failed requests. **Team map** shows all recorded
  relationships between coworkers and services.
- **Activity** switches between turns and spend. Choose a bar or use the list below it to
  see which triggers accounted for the turns and cost, then open a conversation.
- **Worth a look** groups failures by error. A turn that succeeded after a retry counts as
  one success. [Unconfirmed Slack sends](slack.md#retrying-a-dm-or-channel-post) count
  unresolved DM and channel posts once the turn ends, even if it succeeded. Check Slack
  before resending.
- Choose a coworker in the table to filter the page. **Explore** shows activity by weekday
  and hour, triggers, channels, coworker pairs, tools and unusual turns. Tool counts cover
  only retained events (`TAHOMA_EVENT_RETENTION`, default 30 days).

Totals cover the selected team or coworker. Conversation links and handoff examples respect
[conversation visibility](#dashboard). Activity, retry and Slack details show up to five
examples from the first 50 matching turns, so you may see fewer examples than the total.

## People's words

The dashboard shows what a person would say, not Tahoma's identifiers:

- **Names**: a Slack user Tahoma knows is shown by name, as "Daniel Reyes" rather than
  "Daniel Reyes (U0EXAMPLE1)", in revisions, a coworker's paused notice, its sign-ins, its
  activity and a conversation's turns, with the ID in the name's tooltip, since two people can
  share a name. A dashboard sign-in is shown as its email.
- **Titles**: a conversation's title is the start of the message that began it, so Slack's
  markup is taken out where titles show (the overview's board, a coworker's conversations, a
  conversation's page and ⌘K): `<@U…>` mentions are dropped, `<#C…|ops>` is "#ops", a link is
  its label, and `*bold*`, `_italic_` and `~struck~` lose their marks.
- **Schedules**: a common cron is said in words, such as "Every weekday at 9:00" for
  `0 9 * * 1-5`, with the cron as its tooltip; a cron the dashboard can't put in words is shown
  as it is.
- **Coworker states**: a coworker's dot always has the word for its state beside it:
  filled in the theme's running color for running, a ring of it
  for queued, grey for idle and hollow for paused. Gold
  means a person is needed, as on a waiting status card.

The **New coworker** dialog warns before choices that give up an agent or isolation: the
`script` harness, which runs a shell script instead of an agent; the `acp` harness from an
imported `tahoma.json`, whose `args` are the command it runs as the agent (the dialog shows
the script or command whole); the `local` sandbox, which runs
the coworker on Tahoma's own computer with its files and sign-ins; and the `machine` sandbox
(from an imported `tahoma.json`), which runs it as the user running `tahoma machine`, with
that account's files and sign-ins. Its "default" options name the
deployment's defaults (`TAHOMA_DEFAULT_HARNESS`, `TAHOMA_DEFAULT_SANDBOX`, read from the
root `tahoma` coworker), and leaving one on a default that is one of these warns too;
Create waits until the defaults are read, and if they can't be, asks for a harness and a
sandbox to be chosen. An imported `setup.sh` is shown whole too, since it runs as the sandbox
is set up, and so are `args` an import gives any other harness (extra arguments to its CLI,
which can add a command to run) and an image it picks. Create asks once more before making such a coworker, with a short line for each risk (the
sandbox's first) and the full commands, scripts and image left to the form. An import whose
values the form can't take changes nothing, and an imported image keeps its warning until the
Image field is changed. An imported `tahoma.json` is
read as Tahoma reads it (keys in any case, the last winning); one with a key that isn't
ASCII letters, digits and `_` is refused, since Tahoma would fold some such keys into others.

## The Config and Access tabs

A coworker's **Config** tab combines its files and raw settings in **Files & config** at the top,
followed by **Behavior & channels** and live **Schedules**:

- **Files & config**: lists `AGENTS.md`, `SOUL.md`, `setup.sh`, any files under `skills/`, and
  `tahoma.json` together, with **Export bundle** in the card header and an inline input to add a
  skill or file. Each file shows its line count or `empty` and opens in a rich read view by
  default — parsed Markdown (with YAML frontmatter pills for `SKILL.md`) for `.md` files, and
  syntax-highlighted code with line numbers for `.sh`, `.json`, `.py`, `.js`/`.ts` and `.yml`
  files. Clicking **Edit** (or **Add**) opens an inline Write/Preview editor with **Save as
  revision N** and **Cancel** right inside the file (`⌘`/`Ctrl+Enter` also saves).
- **Behavior & channels**:
  - **Watched channels**, the Slack channels in which every message wakes the coworker, not only
    one that mentions it (`watch`), as chips by name, such as **#ops**. Type part of a channel's
    name and pick it from the matches to add it; a chip's **×** removes it. The matches are the
    channels Tahoma has named before and the public ones the coworker's own Slack app sees
    (`GET /api/coworkers/{id}/channels`, which answers `[{"id": "C…", "name": "ops"}]`; what the
    app saw is reused for two minutes, so opening the tab again doesn't ask Slack again). A
    channel Tahoma has no name for is shown as one, with its id in the tooltip. The coworker
    must be in each channel it watches.
  - **Calling people**: a switch for `call_people`. On, the coworker's answer in a Slack thread
    whose status card is waiting or stuck ends with a line that mentions the people the card waits
    on ([Calling the people a card waits on](slack.md#calling-the-people-a-card-waits-on)). Off
    leaves the key out of the config.
  - **Voice on calls**: picks the spoken voice used on dashboard and Studio calls.
  - Changing any of these reveals an inline **Save as revision N** / **Discard** bar at the bottom
    of the card and stays in step with `tahoma.json`: a change in the form updates `tahoma.json`,
    and valid JSON edited in `tahoma.json` redraws the form; while `tahoma.json` isn't valid or
    spells a key the form reads (`watch`, `connections`, `call_people`, or a connection's own, such
    as `url`) in another case or twice, the form is off because Tahoma reads keys case-insensitively
    and keeps the last. **Save** writes one new revision through `/api/coworkers/{id}/revise`, with
    an automatic note when none is typed (such as `"Watch #deploys; call people a card waits on"` or
    `"Update AGENTS.md"`). Tahoma's own config is set in code, so its files open read-only.
- **Schedules** (live): each schedule in words with its timezone, next fire on its own timezone's
  clock ("Every weekday at 9:00 · next Wed 9:00 AM"; an `@every` schedule counts from its last
  fire, as the scheduler does), channel, last fired time, prompt, and live **Pause** / **Resume**
  and **Delete** actions. Schedules are not part of config revisions and take effect immediately.
- **Ask Tahoma to change it** (in the right column above **Revisions**): a request typed here
  starts a conversation with the root `tahoma` coworker with the request in it and this
  coworker's id (not its name, which others can change); the change Tahoma makes is a new
  revision.

A coworker's **Access** tab is the single home for everything the coworker can reach:

- **Connections**: unifies configured connections, sign-in state and active grants into one list.
  Each row shows the service name, kind, host (in ASCII punycode so lookalike letters are visible),
  what the harness sees (`/mcp/c/{id}`, plus `GOOGLE_ACCESS_TOKEN` for Google), and status
  ("connected", "needs sign-in", "waiting for sign-in", "sign-in failed", or "waiting for
  secrets"). A connection a person signs in to, and nobody has, has **Connect**: it opens the same
  one-use sign-in link the `connect` tool sends in Slack
  (`POST /api/coworkers/{id}/connections/{conn}/connect`), made for the person who pressed it, who
  signs in as themselves. That page names the MCP server's host and the host of the sign-in page
  Continue goes to, or, for a sign-in Tahoma does itself, such as Google Drive, what it grants.
  A browser that blocks the new tab gets the link in the row instead. Connected grants have
  **Revoke** and key-based MCP connections have **Remove**.
- **Secrets**, **Temporary access** (AWS and Tailscale), and **Repositories** sit in their own
  cards below **Connections**.

## Flagged turns

When a turn's output holds a credential, Tahoma redacts it and flags the turn
([Secrets](secrets.md)); nothing is revoked for you. The Turns page's **Flagged** tab lists those
turns, the ones no one has reviewed first, newest first, then the reviewed ones. Each row says
in words what the scan found, such as "an AWS access key and the secret GITHUB_TOKEN", from the
labels the scan recorded: the start of a token's shape, or the name a secret is set under.
Once you have decided whether to revoke it, **Mark reviewed**. A reviewed row stays listed,
muted, with who reviewed it and when, and **Undo** makes it unreviewed again. Any later hit on
the turn makes it unreviewed again too, even one with a label the flag already has: two GitHub
tokens share one label. A review of a turn the scan has hit since you loaded the page is
refused, so you don't mark reviewed a credential you haven't seen; the list shows it again.

The overview's flagged counts, per coworker and in all, count only unreviewed turns. Each
review and undo is in the audit log (`review flag`, `unreview flag`), written with the review
itself; reviewing a reviewed turn changes nothing. The page uses `GET /api/runs?state=flagged`,
whose rows carry `FlagReviewedAt` (unix seconds, `0` until reviewed), `FlagReviewedBy` and
`FlagHits` (the scan's hits on the turn), and `POST /api/runs/{id}/review` with
`{"FlagHits": n}`, the count the person saw, or `{"Reviewed": false}` to undo. A count that has
moved on is refused with `409`, and a turn with no flag with `400`.

## API errors

The dashboard's API answers a refused request with its reason as written: a bad config
is `400`, an unknown coworker or row is `404`, a grant the signed-in person may not
change is `403`, and a sandbox that is busy is `409`, each as `{"error": "…"}`. Any other
failure, such as the database being down, is `500` with
`{"error": "internal error", "request_id": "…"}` and the same id in `X-Request-Id`; the
cause is logged once at error level with that `request_id`, so on-call can find it. The
sign-in and Slack-install pages and the load balancer's `401` show a fixed message and
log the cause.

## Status cards

A coworker says where a conversation's work stands, and what it needs from a person, with the
`set_status` tool. Every coworker has it, and every card has the same few fields, so the
dashboard draws them all the same way:

| Field | Holds | Limit |
|---|---|---|
| `light` | `moving` (green: it is working), `waiting` (yellow: on a person or on something outside) or `stuck` (red: it cannot go on without help) | required |
| `headline` | one sentence on where the work stands | required, 120 characters |
| `stops` | the work as stations on a line, each with a `title`, an optional `sub` and a `state`: `done`, `now` or `next` | 5 stops, in order: the `done` ones, then at most one `now`, then the `next` ones; title 40, sub 60 |
| `next` | the next step | 160 |
| `who` | who takes it: the coworker's own name, or a person's | 40 |
| `needs` | what the coworker needs, and from whom, by name | 160 |

Each call replaces the conversation's card, and `clear: true` alone removes it. A call that
breaks a limit is refused with what to change, and so is one that holds a credential in any
field, which also flags the turn. A card is plain text: each field is kept as one line and
shown as written, so markup in one shows as its characters. Characters that show nothing or
turn the reading direction around are dropped, and a headline or a stop's title needs one a
reader can see. A Slack mention (`<@U…>`, `<#C…>`) is saved as the name Tahoma knows for it,
or else as the mention's own label (`<#C…|general>`), since the dashboard shows the card's
words and not Slack's; the limits count the name. Saving the card that is already
there changes nothing, its time included. The tool's description and a line in every
coworker's prompt say when to call it: first, to remove the card with `clear` before its final
answer when the work is done; until then, as soon as it knows the work will take more than a
quick answer (minutes rather than seconds, more than one turn, or something a person must do),
then at each milestone, when it waits on someone and when it is stuck. A quick answer, and a
scheduled turn that finds nothing a person must act on, get no card.

The card shows in three places:

- **A conversation's page** has it after the newest turn, just above the reply box, and it
  scrolls with the turns. It leads
  with what it asks: the light and how long it has been so ("Waiting 3h", counted from when the
  coworker began to ask that, not from its last edit), then who is needed and for what (`needs`;
  the headline when nobody is), the headline under that, the stops with the one the work is at
  lit (it pulses, unless the browser asks for reduced motion; **Hide steps** folds them, on
  every card), and the next step with who takes it. It changes as the coworker changes it,
  without a reload.
  - A card that needs a person has **Reply**: the answer goes to the coworker as the signed-in
    person's turn and into the Slack thread (below). On the conversation's page it goes to the
    page's own reply box, under the card.
  - While it asks, it says who last replied, on Tahoma or in Slack, and that it is still
    waiting: the reply may come from someone other than the person asked.
  - Once the coworker no longer needs it, the card says so, and who answered, where and after
    how long: the person whose turn changed the card, or else the last person who replied while
    it asked.
  - Removed, the card leaves a dashed **Done** line in its place with what it last said.
- **A coworker's Conversations tab** has each conversation's light and headline under its title.
- **The overview** has the work that is going on. Each stuck or waiting card is a row in
  **Needs a person**, the longest wait on each page first: how long it has waited, whom it needs for what,
  where its stops stand, its coworker, **Reply** (as on the card) and **or in Slack ›** to its
  thread (not a direct message's, which only its own person can open). Goal cards are written by
  Tahoma from the goal's record (`set_status` is refused in goal turns), link straight to
  `/goals/<id>`, and omit **Reply** so owner decisions happen on the goal page's approval
  buttons. A stuck or waiting card
  stays until its coworker changes or clears it. Moving cards are under **Moving**; one leaves
  7 days after it last changed, and one whose stops are all `done` is finished, so it is not
  shown. Each page holds up to 20 cards per light. **Next** shows older cards in that
  section. A reply in progress stays visible when you change pages. Each row and card
  opens its conversation.
  A coworker with Slack connected [DMs a participant](slack.md#reminders-for-open-requests)
  right away and every 24 hours until that person replies or the coworker closes the request.

The dashboard's API carries it too: `status` and `status_at` (unix seconds; `null` and `0`
without a card) in `GET /api/conversations/<id>`, with `status_since` (when the card began to
say what it says), `status_answer` (the last ask that was answered: its `needs`, when it was
asked, the `name` of who answered, `via` `web` or `slack`, `at` and the turn), `status_reply`
(while the card asks, the newest reply since it began to: `name`, `via`, `at`, `run`) and
`status_last` (once the card is removed, its last `headline` and when, `at`); the page's stream
sends the same as its `status` event; `Status` and `StatusAt` in each row of
`GET /api/coworkers/<id>/conversations` and `GET /api/conversations`, and in
`GET /api/overview` the board as `board` (each row with `StatusSince`, `InSlack` and
`SlackLink`, the thread's address in Slack when Tahoma knows the workspace), with the number of
cards each light has as `board_totals` and the page size per light as `board_page_size`.
The query parameters `needs_page` (stuck and waiting) and `moving_page` both default to 1.
Each entry in `coworkers` has `Doing`, the title of the conversation its running turn is in.

After 24 hours, Tahoma [wakes the coworker to revisit the request](tools.md#daily-checks)
in the same conversation. A check that leaves the request unchanged preserves its age.
This works even when there is nobody to remind in Slack.

Under the card, a conversation's page shows the coworker's check-back still to come
([Checking back](tools.md#checking-back)): when it comes, `until` and the note, with
**Cancel**, which deletes it and goes in the audit log. It changes without a reload, as the
card does. The API has it as `check_back` (`due_at` in unix seconds, `note`, `until`; `null`
without one) in `GET /api/conversations/<id>`, and
`POST /api/conversations/<id>/check-back/cancel` cancels it.

### Replying from the dashboard

A reply written on the dashboard, in a card's **Reply** or the box under a conversation, is the
signed-in person's turn. When the conversation is a Slack thread, Tahoma also posts it into
the thread, with the coworker's own bot, as "**Name**, on Tahoma: …", so the people in the
thread see what the coworker was told, and its answer follows in the thread as usual. The reply
box says so before Send, and where: the channel by name ("#finance-close"), or a direct
message. The name
is the one the sign-in gives (its email when it gives none). A post Slack refuses, or one to a
coworker without a Slack app, doesn't stop the turn: the page says the words didn't reach
Slack. `POST /api/chat` answers `posted: true` when they did. What goes to Slack is one
message: its first 4,000 characters, then "… (the rest is on Tahoma)", with the coworker's
secrets and token-shaped strings masked as in the coworker's own posts. Everyone signed in to
the dashboard can see every conversation and reply in it, and so post in any of a coworker's
threads this way, as they can already make the coworker answer there.

## Markdown in messages

A conversation's page draws the markdown in each message (a coworker's answers and what a
person asked): headings, lists (ordered, unordered and nested), tables,
blockquotes, fenced and inline code, bold, italic, links and horizontal rules. A table wider
than its message scrolls sideways inside it.

It reads Slack's markup too, as Slack shows it, since a coworker that answers in Slack writes
for Slack: `<https://example.com|the comment>` is a link named "the comment", `<mailto:…|…>`
a mail link, `<@U123>` an @ and the person's name, `<#C123>` the channel's name and `<!here>`
@here. The page gets the names of the people and channels a conversation mentions with it;
one Tahoma has never seen shows its label, or else its ID.

A coworker's tool calls are quiet lines under its words, not boxes: the tool, and the part of
its input that says what it does (a shell command, a file, a search, a status card's
headline), with a dot that pulses while it runs and turns red when it fails. Several calls in a
row fold into one line, "N steps", that says the latest; each opens to its whole input and
result. Notes about the harness itself, such as lines of its output Tahoma could not read,
show only with **all events**.

A coworker's answer is model output, and anyone who can put words in front of the coworker (a
Slack message, a web page it reads, a tool's result) can steer it, so the dashboard shows HTML
in a message as text and never runs it. Links open in a new tab, and only `http`, `https`,
`mailto` and relative links are links: any other scheme (`javascript:`, `data:`,
`vbscript:`, in any spelling or encoding) is shown as text. So is a link whose address is longer than 8,192 characters, and every link in a message past its first 262,144 characters of addresses (1,048,576 across a conversation's turns). Lists and quotes nested more than
eight deep and tables of more than 64 columns are shown as text, and a message draws at most
20,000 elements (paragraphs, line breaks, list items, table cells, links, code, bold,
italic) and judges at most 2,000 candidate links and 2,000 runs of backticks in a line: the
rest of it is shown as written. A conversation's turns draw at most 50,000 elements between
them, the newest turns' first; older messages past that are shown as written.

Status lines (Tahoma's own messages in a conversation, such as a sign-in link, or an AG-UI
client's setup link) are shown as written, with no markdown read in them: they can hold a
coworker's words beside a link Tahoma made, and those words must not be able to make a
link of their own or hide the real one. The only link in a status line is the one Tahoma
sent with it. The renderer is
`web/src/dashboard/markdown.ts` (compiled into `internal/tahoma/web/assets/`); its tests, `internal/tahoma/testdata/markdown_test.mjs`,
run in `go test` when `node` is installed.

## Questions

A coworker that asks before it acts (`create_coworker`, `update_coworker`, `rename_coworker`,
`rollback`, `delete_coworker`, `request_tailnet`, `connect` for an MCP server not on Tahoma's
list, and `request_secret`) asks in a dashboard conversation with a card there: its buttons
(Confirm and Cancel, Delete and Keep, Allow and Cancel, Connect and Cancel, and for a secret a
field with Save and Cancel) for the person who asked, and whom it waits on for everyone else. A
change's card shows the change whole beside its Confirm while it can be answered, each field's
value at the revision asked at over its new one (`GET /api/approvals/<id>`); once answered it
shows what came of it, and a made change is in the coworker's revisions. A new coworker's Slack
install link goes under the card once confirmed. A secret's value goes from the field to Tahoma over the person's sign-in,
never into the conversation, and stays in the page alone until they save it. The answer replaces the buttons, in Tahoma's words, and
a card nobody answered within 30 minutes says it expired. The rules are the same as in Slack
([Tools](tools.md#authority)). The card is an event of the turn that asked, which the page
receives as it does the turn's other events; an answer is `POST /api/approvals/<id>` with
`{"Yes": true}` or `false`, and a secret's `"Value"`, taken only from the person who asked. A quiet turn whose whole
answer is `NO_REPLY` posted nothing, and the conversation says so in place of an answer.

## Goals

When [`TAHOMA_GOALS_ENABLED`](configuration.md) is `true` or `drain`, the dashboard adds
**Goals** to the sidebar and **⌘K**, and shows a count badge beside **Goals** for how many open
goals are currently waiting on the signed-in owner (`needs_person`, `ready`, or a `planning`
goal with a proposed plan awaiting approval). When `TAHOMA_GOALS_ENABLED=false` (the default),
all Goals pages, APIs, nav entries, and Settings access tokens are hidden and return `404`.

- **Goals page (`/goals`):** lists goals paged newest first with state tabs (**All**,
  **Planning**, **Working**, **Checking**, **Needs person**, **Ready**, **Accepted**,
  **Stopped**), coworker and **Mine only** filters, search, and **Start a goal**. Starting a
  goal takes an objective, a permanent coworker (excluding `tahoma`) or ad hoc sandbox, optional
  repository, branch/commit, checks, and a **Plan first** checkbox (explore and propose a plan
  before implementing). In `drain` mode, existing goals remain readable, approvable, and
  stoppable, while starting new goals and creating new tokens are disabled.
- **Goal detail page (`/goals/<id>`):** opens at the top of the goal header without
  auto-scrolling past the objective or open approvals. The header shows the owner's request
  (and separate coding-agent context when started through `/mcp/goals`, plus a collapsible
  **Approved plan** summary after plan approval and a collapsible **Milestone handovers** list
  with links to prior and current lead conversations once a handover has occurred), origin,
  state, a `Lead #N` generation badge when `lead_generation > 1`, owner, coworker, repository,
  base/submitted branch and commit SHA, pull request link, active time and failed-attempt
  budget, an owner-only **Hand over to fresh lead** button (with an optional next-focus note)
  while `working`, and **Stop goal** (with confirmation).
  - **Checks:** displays commit-level CI status for the submitted SHA. When a repository has no
    matching CI workflow (or all runs were skipped or neutral), the page displays **Not checked**
    explicitly — never a pass.
  - **7-day owner approvals:** proposed plans (`goal_plan`, fixed **Approve plan** and
    **Revise** buttons), open questions (`goal_question`, fixed **Approve** and **Decline**
    buttons), and ready results (`goal_review`, fixed **Accept** and **Send back** buttons)
    appear prominently at the top of the goal page and stay open for **7 days** (unlike the
    30-minute manager confirmations in [Questions](#questions)). For a proposed plan, the owner
    can review the rendered approach, toggle individual proposed tasks to keep or drop, edit a
    task's title/brief/check command inline, review check additions/removals and edit checks,
    answer all open questions at once, and approve atomically or send back for revision. Only
    the goal's owner can decide approvals (`POST /api/approvals/<id>`, checked server-side
    before spending); **Decline**, **Send back**, and **Revise** stay one-click when empty and
    accept an optional short feedback note (leak-scanned and passed to the lead). Answers apply
    atomically and reject stale or superseded approvals with `409`. Goals and goal approvals
    work under local dev login (`TAHOMA_DEV_USER`), while verified-only approvals (such as
    tailnet access) still refuse dev login.
  - **Lead conversation, Swarm & tasks, and Board:** subtabs switch between:
    - **Lead conversation:** live SSE stream; typing a message posts to `POST /api/goals/<id>/message`
      to redirect the lead, with a note above the composer whenever an approval is open reminding
      you that messages redirect the lead and do not answer approvals.
    - **Swarm & tasks:** lists every swarm member with its harness, model, role, and state
      (clicking **Inspect** opens that member's conversation read-only without opening extra SSE
      streams), alongside the task list showing **Tahoma checked** vs **Agent reported**.
    - **Board:** the goal's append-only shared board (`GET /api/goals/<id>/board`), automatically
      paging through saved history even for completed (`accepted` or `stopped`) goals.
    Direct `POST /api/chat` against goal conversations is refused (`409`), and opening any goal
    member conversation at `/conv/<id>` displays a banner linking back to `/goals/<id>`.
- **Needs a person:** Tahoma writes a goal's status card onto its lead conversation (`waiting`
  with the owner and reason while a question is open or a result is ready, `moving` otherwise).
  Goal rows appear in Overview's **Needs a person** list and link directly to `/goals/<id>`
  with **no Reply button**, because a message never answers an approval.

### Access tokens

When goals are enabled, **Settings** includes an **Access tokens** section (`GET /api/tokens`,
`POST /api/tokens`, `POST /api/tokens/<id>/revoke`) for connecting coding agents (Claude Code,
Codex, or any MCP client) to `/mcp/goals` ([Goals](goals.md#from-your-coding-agent)):

- **Prefix and show-once storage:** each token uses the `tat_` prefix (48 hex characters), is
  shown once at creation beside a copyable `/mcp/goals` client snippet, and is stored only as a
  SHA-256 hash. Any `tat_` token that appears in a turn's output is redacted and listed as
  *"a Tahoma access token"* in [Flagged turns](#flagged-turns).
- **30-day expiry and 7-day sign-in freshness:** tokens expire in 1–30 days (default 30 days)
  and automatically stop working if the owner has not signed in to the dashboard within the
  last **7 days**.
- **Auth mode, issuer, and subject binding:** each token records `(auth_mode, issuer, subject)`
  alongside the owner's email and requires an exact match against the server's active auth
  mode and latest non-superseded sign-in (preventing auth-mode changes or reused email
  addresses from retaining token access).
- **Status and revocation:** the table shows each token's name, owner, prefix, created, expiry,
  last-used time, and status (`active`, `stale_signin`, `expired`, `revoked`). A token can be
  revoked by its owner or any signed-in dashboard user, with an audit log entry.

## Handoffs

When a coworker asks another with `ask_coworker`, the answer is worked out in a conversation
of the coworker asked. A conversation's page links the two, both ways:

- **In the asker's turn**, the ask is a row in place of its tool call: who was asked and what,
  how that stands (waiting to start, working, asked another coworker, answered, or couldn't
  answer) and for how long, linked to the conversation where the answer is worked out. The turn
  that brings the answer back is headed "*Name* answered", linked to the same conversation.
  **all events** still shows the tool call as it was made.
- **In the conversation of the coworker asked**, the first turn is headed "*Name* asked" with
  the title of the conversation it asked from, linked to it, and the page's head says
  **asked by** *Name* where another conversation's says Slack or web.

The row's state changes without a reload, up to 5 seconds after the other conversation's does.
An ask that was refused, such as one past the limit of asks in a request, stays a tool call
with its error.

Every word of a row is Tahoma's record of the ask, and none of it is what the harness reported
of the call. The question is the start of it as Tahoma took it, which is the title of the
conversation it began. `ask_coworker` refuses a question that holds a credential, so that title
has none the asker had then, and the dashboard masks in it the ones the asker has now, as they
are masked in a tool call. The whole question is in that conversation, and **all events** shows
the call.

The dashboard's API carries them as `handoffs` in `GET /api/conversations/<id>`, for the turns
of the page it returns, and the conversation's stream sends a `handoffs` event with all of them
for the turns it streams, when it connects and whenever one changes or goes (its coworker was
deleted). An ask is among a page's when the page has the turn that asked or the turn that
brought the answer back, so an answer links to where it was given even when the turn that asked
is on an earlier page. Each has `Kind` (`asked` for an ask one of this conversation's turns made,
`from` for the ask this conversation answers), `Run` (the turn of this conversation that asked,
which can be earlier than the page's turns, or the first that answers), `ReturnRun` (for `asked`, the turn that brought the answer back; `0`
until then), `AskedRun` (for `asked`, the turn `ask_coworker` queued for the other coworker, the
run its result names, which is how the page tells the asks of one turn apart), the other end's `Coworker`, `Conversation` and `Title` (masked, for `asked`), the delegation's `State`
(`asked`, `answering`, `delegated`, `answered`, `returned` or `failed`) and `At`, when it last
changed (unix seconds).

## Voice calls

With `OPENAI_API_KEY` set, each coworker's page has a **Call** button beside Pause. The
person talks and hears the coworker answer, and can interrupt, as on a phone call. The
coworker's voice is an OpenAI [GPT-Live](https://developers.openai.com/api/docs/guides/live)
session (`gpt-live-1.1`). The microphone and the voice go between the browser and OpenAI over
WebRTC; Tahoma creates the session with the browser's offer, so the key never reaches the
browser, and attaches to it over a WebSocket of its own to run the two tools the session's
backend model (`gpt-6-luna`) calls:

- `coworker_status`: what a coworker is doing, read from Postgres, so it answers at once: its
  running and queued turns, what each running one is doing and since when (the tool it is
  running, in the words of its Slack status, or thinking), whether it is paused, its failed
  turns in the last day, and its last answer.
- `ask_coworker`: a turn of the caller's, as if they had typed it in the dashboard, so with a
  manager's authority, in a dashboard conversation with that coworker: one per coworker per
  call, so a follow-up continues the same session. Its prompt says the request was spoken and
  that the answer is read out. When the turn ends, Tahoma passes what it said into the call,
  and so with each later turn in that conversation, such as the one that brings the coworker an
  answer it asked another coworker for; the coworker says it, minutes later if need be. It also
  stays in the conversation.

While a turn the call asked for waits or runs, the call's panel shows a line for it under the
captions: its coworker, what it is doing (waiting to start or to retry, the tool it is running
in the words of its Slack status, or thinking) and for how long, with a spinner while it runs.
A line opens the turn's conversation. A turn a coworker asks another for in one of them shows
too, at any depth, and so do the later turns of that conversation, such as the one that brings
it another coworker's answer. The panel asks `GET /api/voice/<session>` every second; the call's
conversations carry its session in their thread (`call:<session>`), so any Tahoma process can
answer from Postgres.

The voice speaks as the coworker, in the first person and in the manner its `SOUL.md`
describes, and greets the caller with its name before they speak, so nobody talks before the
session listens: in testing, one session in eight took about 20 seconds to start listening.
Each coworker has a voice of its own: the one chosen on its Config tab (**Voice on calls**, one
of GPT-Live's 38), or else an English one Tahoma picks from its id, skipping the voices the
other coworkers speak with while any is left.
Its instructions also name the other coworkers, with the start of their instructions, so a
request that names another coworker, or is plainly another's job, goes to that one. It reads
a task that changes something back to the caller before sending it.

OpenAI gets the call's audio, the coworkers' names and the start of their instructions, the
called coworker's `SOUL.md`, and what the tools return: the start of the prompts and the
answers of the coworkers' turns, with their secrets masked as in a Slack reply. GPT-Live costs
$0.05 a minute, plus the backend's tokens (a few thousand per call). A call lives in the
Tahoma process that started it, which ends it when it stops, as in a deploy. The microphone
needs the dashboard on HTTPS or localhost. When the browser refuses it, the call panel says
where to allow it: an iPhone asks for each browser app only once, then refuses without asking.

## AG-UI

An [AG-UI](https://docs.ag-ui.com) client in a page on Tahoma's own origin, signed in
like the dashboard, can talk to a coworker: `POST /agui/<coworker>`. Requests from other
origins are refused, and there is no token for clients outside a browser. The `threadId` is the
conversation (the coworker remembers it across runs); the stream carries tool calls with
their results, the answer, Tahoma status lines as `CUSTOM` events, and `RUN_FINISHED` with
cost and tokens. Checked with the official `@ag-ui/client` `HttpAgent`:

```js
const agent = new HttpAgent({ url: "/agui/finch", threadId: "t1" });
agent.messages = [{ id: "u1", role: "user", content: "what's our deploy region?" }];
const { newMessages } = await agent.runAgent({ runId: "r1" });
```
