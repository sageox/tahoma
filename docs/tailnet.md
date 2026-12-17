# Tailnet

A coworker can use Tailscale to reach services on the company tailnet. By default,
a manager approves access for one conversation. A deployment can also allow the
creator to grant standing access [in one private conversation](#standing-access-in-one-private-conversation)
or [on every turn](#standing-access-on-every-turn).

For temporary access, the person who asked approves it in a Slack
thread, or a dashboard conversation when the dashboard's sign-in is a load balancer's or
OIDC (dev login can't let a coworker on). It asks with `request_tailnet`; that person gets
Allow and Cancel, buttons only they see in Slack or a card in their dashboard conversation
that only they can answer, and Allow lets every turn in that conversation for the next 8
hours start on the tailnet. Cancel tells the coworker in a quiet turn. Before such a
turn, Tahoma logs the sandbox in, unless another of the coworker's turns already did,
with a key it makes from its own OAuth client: single-use, ephemeral, pre-approved, tagged
`tag:tahoma-coworker`, expiring in 10 minutes. The first time, the sandbox installs
Tailscale 1.104.7 in `$TAHOMA_HOME/.tailscale`, checking the download's checksum; it runs
`tailscaled` in userspace mode with its state in memory. Tailscale counts the network as down,
and never logs in, when the only IPv4 addresses are loopback and link-local ones, as in an E2B
sandbox (`eth0` is `169.254.0.21/30`); there Tahoma first puts `192.0.2.1/32`, from a
documentation range, on a dummy interface with `sudo`, and traffic still leaves by the default
route. The turn is told which machines on the tailnet take Tailscale SSH and to use
`$TAHOMA_HOME/.tailscale/tailscale ssh`, because plain `ssh` has no route in userspace mode. Once none of the coworker's turns that brought the device up is
unfinished (running, or queued to retry), Tahoma deletes the device through Tailscale's
API; a turn that started on the tailnet keeps it until it ends. A coworker's threads share
its sandbox, so a turn in another thread that runs at the same time can use the tailnet too,
and its turns log in one at a time, sharing one device. Only Linux sandboxes join: `docker`,
`e2b`, `daytona`, or a Linux machine.

The tailnet policy decides what the tag reaches, e.g. SSH as the user `lab` to machines
tagged `tag:lab`:

```jsonc
"tagOwners": {"tag:tahoma-coworker": ["autogroup:admin"]},
"grants": [{"src": ["tag:tahoma-coworker"], "dst": ["tag:lab"], "ip": ["tcp:22"]}],
"ssh": [{"action": "accept", "src": ["tag:tahoma-coworker"], "dst": ["tag:lab"], "users": ["lab"]}],
```

Then create an OAuth client in the Tailscale admin console (Settings → Trust credentials)
with write access to Auth Keys and Devices Core, tagged `tag:tahoma-coworker`, and give
it to Tahoma as `TAILSCALE_OAUTH_CLIENT_ID` and `TAILSCALE_OAUTH_CLIENT_SECRET`. Keep
them out of `TAHOMA_SANDBOX_ENV`: they make keys, and no sandbox gets them. Without them
no coworker has `request_tailnet`.

To give one coworker its own SSH policy, set `"dedicated_tailnet_tag": true` in
its config after installing its Slack app. Tahoma requests only
`tag:tahoma-bot-<lowercase Slack bot user ID>`. The bot ID comes from the
Slack installation. A rename keeps the identity; a replacement bot needs its
own rule and a fresh Allow. Existing shared-tag approvals do not authorize the
dedicated tag. Drain active tailnet turns before switching tags because a
coworker’s concurrent threads share its sandbox.

In Tailscale, give the Tahoma control-plane OAuth credential a dedicated
issuer tag. Let that issuer own the shared enrollment tag and each explicitly
approved bot tag. Keep the issuer off sandbox devices. Scope the credential
for key creation and device cleanup. Grant the bot tag TCP port 22 to the
intended destination tag and add a matching SSH rule for the intended local
account. Check the effective policy with SSH tests for other source tags,
hosts and accounts before enabling the coworker config. See the
[Tailscale tag ownership rules](https://tailscale.com/docs/features/tags).

## Standing access on every turn

Use this option only when the destination can enforce the same narrow permissions
for every caller. Any turn, including an alert or a webhook, can use this access.
First restrict the dedicated tag to the required destinations and ports. Verify
the service independently enforces its read and write permissions. Network
enrollment alone does not enforce read-only access.

Add the bot ID to both `TAHOMA_TAILNET_DM_BOTS` and `TAHOMA_TAILNET_ALL_TURNS_BOTS`.
After rollout, the signed-in creator can set `all_turns: true` in the existing
`tailnet_dm` object below. Omit `schedules`. The private conversation binds the
operator to the bot. The operator must remain a manager. The grant applies to
new turns with matching configuration at both enqueue and execution. Tahoma
still issues and removes a separate device per turn.

To return to DM access, remove `all_turns` from the configuration. Removing the
bot from the extra deployment list disables the all-turn grant. Existing temporary
conversation approvals expire independently.

## Standing access in one private conversation

A deployment operator can add an installed Slack bot user ID to
`TAHOMA_TAILNET_DM_BOTS` (comma-separated exact IDs). Once that change has
rolled out, the person who created that coworker on the dashboard can authorize
one Slack operator in one existing DM conversation. On the coworker’s Config
tab, set the following fields using the installed bot ID, the operator’s Slack
user ID and the numeric conversation ID from Tahoma. Keep the existing
dedicated tag’s narrow network and SSH policy.

```json
{
  "dedicated_tailnet_tag": true,
  "max_runs": 1,
  "tailnet_dm": {"bot_user": "U123BOT", "operator": "U456PERSON", "conversation": 42}
}
```

The operator must have sent a message in that conversation and qualify as a
Tahoma manager. Only the operator’s own Slack messages in that private DM
can start a standing enrollment. A coworker answers each DM message in a thread of
its own, so the grant covers every thread the operator starts in that DM, but not a
thread under a message the coworker posted there (a `send_dm` someone else asked for,
say). A new turn gets a single-use ephemeral
enrollment just as it does after a button press. Other turns wait for the
device to be deleted before using the coworker’s shared sandbox. When a standing
turn ends, Tahoma asks Tailscale to delete its recorded device. If Tailscale
cannot confirm deletion, the sandbox logs out the exact node and Tahoma checks
that its daemon needs a new login. The audit records which operation succeeded.
The scheduler can still delete a device after a crash. An unknown device or an
unconfirmed HTTP 404 moves the device record to `unverified` and holds later turns
for operator inspection; the scheduler retries deletion automatically, or a manager
can confirm the device is gone on the coworker's Access tab ("Mark device gone")
to unblock later turns (audited as `tailnet device marked gone`). Persistent code
and files in the coworker’s sandbox share its existing OS-user trust boundary.

The same grant can list schedules of the coworker whose turns start on the
tailnet without a button. Each firing of a schedule opens a new conversation,
so the listing is by schedule ID:

```json
{
  "tailnet_dm": {"bot_user": "U123BOT", "operator": "U456PERSON", "conversation": 42, "schedules": [7]}
}
```

Each ID must already be one of this coworker’s schedules when the grant is
saved. A schedule keeps its prompt, cron, time zone and channel for its whole
life (Tahoma only enables, disables or deletes one, and never reuses an ID),
so a listed ID runs what the operator reviewed; a test fails if any code starts
updating them. A scheduled turn gets standing access only while its schedule is
listed in both the coworker’s current revision and the one the turn started
under, is enabled, and fired the turn in its own channel with its own prompt.
It then gets exactly what an operator’s DM turn gets: the dedicated tag, a
single-use ephemeral enrollment, removal at the end of the turn and the same
cleanup gate. The audit entry names the schedule. While device removal stays
unconfirmed, a scheduled turn held behind the gate posts one message in its
schedule’s channel saying so. Listing or unlisting a schedule does not affect
turns from the operator’s DM; without `schedules` no scheduled turn starts on
the tailnet. To stop a schedule’s access, remove its ID, or disable or delete
the schedule.

To revoke, remove `tailnet_dm` on the Config tab. A grant edit is recorded as
a revision. Removing the bot from the deployment setting also disables new
standing enrollments once the updated deployment is serving. An uninterrupted turn already
using the device completes with the existing end-of-turn cleanup. A retry
that still owns a device stops when its authorization has been removed.

Before the first grant, finish rolling out the supporting binary to every
replica. Before a binary rollback, revoke standing grants and
wait for the associated turns and device cleanup to finish.
