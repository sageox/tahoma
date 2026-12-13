# AWS access

A coworker's `aws` grants give every one of its turns AWS access, an account at a time:

```json
"aws": {
  "prod": {"policies": ["ReadOnlyAccess", "job-function/ViewOnlyAccess"]},
  "test": {"statements": [
    {"Effect": "Allow", "Action": ["logs:GetLogEvents", "logs:FilterLogEvents"], "Resource": "arn:aws:logs:*:*:log-group:/aws/codebuild/*"}
  ]}
}
```

`TAHOMA_AWS_ACCOUNTS` names the accounts, each with the one role Tahoma assumes there
for every coworker. A grant is that session's policy: AWS managed policies by name (or any
policy by ARN, at most 10) and IAM statements (at most 2,048 characters). AWS gives the
session only what both the grant and the role's own policy allow, so the role's policy is
the most any grant reaches in its account.

Every coworker's instructions name the accounts and how to ask: a coworker asked for AWS
access calls `update_coworker` for itself with
`{"<account>": {"statements": [{"Effect": "Allow", "Action": "*", "Resource": "*"}]}}`, which
grants everything that account's role allows. Deployment-specific guidance (such as which
accounts read secrets or commands to run with them) can be added with `TAHOMA_INSTRUCTIONS`
([Configuration](configuration.md)). People give grants in chat, too: Tahoma's
`update_coworker` takes `aws`, replacing the grant of each account it names (an account
named with no policies and no statements loses its grant), and the person who asked
confirms it, as for any change to what a coworker can reach. The dashboard's Config tab edits them too. Tahoma refuses a grant for an
account it has no role in, an empty grant (its session would get all of the role's
permissions), a grant on the `machine` sandbox (a machine's commands wait in the database
with their environment), and grants beside an `aws_role`. Tahoma itself reads every
account in `TAHOMA_AWS_ACCOUNTS`; that is set in code.

A turn of a coworker with grants starts with `AWS_SHARED_CREDENTIALS_FILE` (a file in the
run's directory) and `AWS_REGION` (when `TAHOMA_AWS_REGION`, or
`AWS_REGION`/`AWS_DEFAULT_REGION`, is set; otherwise Tahoma uses its own AWS SDK config
for STS without setting `AWS_REGION` on turns), and its prompt names its accounts and grants.
It also says to pass `--profile <account>` to aws commands and set `AWS_PROFILE=<account>`
for any other tool; any deployment-specific notes or examples go in `TAHOMA_INSTRUCTIONS`.
When it needs AWS it calls `aws_credentials`: Tahoma assumes each account's role (session
`tahoma-<coworker>-run-<id>`, which is what CloudTrail shows) with the grant as the
session policy, and writes the credentials to that file, one profile per account, readable
only by its owner. The answer names the profiles and when they expire, never the
credentials. They last an hour, the most AWS allows a role that Tahoma's own role
assumes, so a longer turn calls the tool again. Tahoma removes the file when the turn
ends. A turn uses its own revision's grants: a change applies from the next turn, but for
a turn that continues a request after `work_in`, which keeps the request's revision. A grant
removed or narrowed gets no new credentials, but ones already written stay valid until they
expire, at most an hour, and any turn running in that hour can read them: a coworker's
turns share one sandbox and one OS user. Each call is in the coworker's audit log, a call
that gets no credentials as `aws-credentials-failed`. The leak scan masks all three values
of a credential in what the turn reports, and what the turn's tools show to people (a Slack
question, DM or file, a status card) is refused when it holds one, in the Tahoma process
that issued it; another process knows the key id and session token by their shape only
([the leak scan](design.md#8-what-reaches-the-sandbox-and-so-the-model)).

A coworker's grants are unavailable in conversations started by [webhooks](webhooks.md), including delegated requests. Other turns can use them. With `TAHOMA_MANAGERS=*`,
anyone in the workspace can also propose and confirm a grant, so the role's policy is what
bounds them: give a role only what you would accept any coworker doing with it.

## Alerts and AWS access

A coworker can be woken by an alert, with nobody asking. The settings are in the JSON on
the dashboard's Config tab. No tool a coworker can call sets them directly. `rollback`
can bring them back: it restores an older revision whole, alert bots and AWS role
included, once the manager who asked confirms it.

```json
"alert_bots": ["B0123ABCDEF"],
"aws_role": "arn:aws:iam::123456789012:role/alert-logs-read",
"max_runs": 1
```

- **`alert_bots`** lists Slack bot ids. A message from one of them that mentions the
  coworker starts a turn in that message's thread, as an `alert`: it has a coworker's
  authority, not a person's, so the management tools, `request_secret` and
  `request_tailnet` refuse it. An
  incoming webhook is the usual sender; its bot id is the `bot_id` on any message it
  posted (`conversations.history`). The coworker must be in the channel (`channel`). A
  message from a listed bot that does not mention the coworker, an edit of an alert, and
  an unlisted webhook's message start no alert; in a channel the coworker watches, the
  listed bot's message starts a `watch` turn, which gets no AWS role. Another app with a bot user wakes the
  coworker by mentioning it without being listed, but as a `bot` turn, which gets no
  AWS role. Anyone who can post as that bot, such as a holder
  of the webhook's URL, can start a turn, at a model turn's cost each; Tahoma does not
  limit how often.
- **`aws_role`** is an IAM role. When an alert starts a turn, Tahoma assumes the role
  for one hour (STS `AssumeRole`, session `tahoma-<coworker>-run-<id>`) and starts that
  turn with `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN` and
  `AWS_REGION` (when `TAHOMA_AWS_REGION`, or `AWS_REGION`/`AWS_DEFAULT_REGION`, is set). No other turn gets it: not one a person, a schedule or another
  coworker starts, and not a person's reply in the alert's thread. Those turns are told
  they have no AWS access. An alert in a thread the coworker is already in isn't shown
  what others wrote there since its last turn ([Who answers in a
  thread](slack.md#who-answers-in-a-thread)), so only the alert steers the turn. If the role cannot be assumed, the alert's turn runs anyway
  and is told the same; the reason is on the run's page. Every grant and refusal is in
  the coworker's audit log. For AWS access in every turn, give the coworker `aws` grants
  instead ([AWS access](#aws-access)); it cannot have both.

- **`max_runs`** lowers how many of the coworker's turns run at once, below
  `TAHOMA_PER_COWORKER`. A coworker with an `aws_role` must set it to 1, and Tahoma
  refuses the config otherwise. A turn waiting to retry counts as running, because its
  harness may still be going in the sandbox. Taking `max_runs` out of the config, or
  rolling back to a revision without it, lifts the limit only once every turn that
  started under it has finished.

Tahoma hands the credential to that turn's process and to no other, and does not itself
write it to the database, a file or a log; the leak scan masks it in what the turn
reports. That is a fence around the launch, not around the sandbox. A coworker has one
sandbox and one OS user in it for all its turns, so within the credential's hour:

- A turn running beside the alert's turn could read it from that process. `max_runs: 1`
  is what rules this out, which is why it is required.
- An earlier turn can leave something in the sandbox (a script on the PATH, a note in
  memory) that the alert's turn then runs with the credential.
- The alert's turn can write the credential to the sandbox's disk, and a later turn, or a
  reply in the alert's thread that resumes its session, sees whatever it wrote or printed.
- Tahoma keeps a copy of each turn's session transcript and of the memory files. In
  its copy a temporary AWS key id and a session token are masked by their shape; a
  secret key printed on its own is kept as written, and so is everything in the
  sandbox's own files.

So what bounds the credential is the role and its hour, not Tahoma: give the role only
what you would accept any turn of this coworker using. A coworker on the `machine`
sandbox cannot have an `aws_role`: a machine's commands wait in the database with their
environment. A turn that is retried after an infrastructure failure gets a fresh hour. A Tahoma
process that takes a run over from one that died never held the credential's value, so
it masks the key id and session token by their shape and would miss a secret key printed
alone, which is no use without the other two.

Tahoma assumes the role as its own AWS identity (on ECS, its task role), which must be
allowed to assume it, and the role must trust that identity: adding a role for another
coworker means changing both.

Which Slack event carries a webhook's mention is not in Slack's documentation. Its
maintainers show a bot's mention arriving as `app_mention` with the subtype `bot_message`
and no user, and a webhook's post arriving as `message` with the same subtype; coworker
apps subscribe to both, so Tahoma accepts either and starts one turn per message. Not
yet run against a live webhook.
