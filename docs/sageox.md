# SageOx

SageOx is optional. Cloning this repository does not connect your deployment to
the Tahoma project's SageOx team. The recording switch in Settings does not
connect it either.

By default, Tahoma tells coworkers to check their memory and available project
docs for team decisions. When a coworker's secrets include `SAGEOX_TOKEN`,
Tahoma tells it to search your team's discussions with `ox query`. The instructions
update on the next turn, without editing `AGENTS.md`.

## Connect a coworker

Create a [team access token](https://sageox.ai/settings/tokens) with an AI coworker
attached. Save the `oxt_` token as `SAGEOX_TOKEN` through [`request_secret` or the
dashboard](secrets.md). Tahoma checks it with `/api/v1/auth/introspect`. The token
picks the team, so `ox query` works with or without a repo.

To record coding sessions, give the coworker a repo set up for SageOx (it has `.sageox/`).
Bootstrap starts the ox daemon in it, and a turn that starts the harness inside that repo's
worktree runs the repo's own hooks (`.claude/settings.json`, or `.codex/hooks.json` for
Codex), which prime and record the session as the coworker (`OX_SESSION_RECORDING=auto`). Codex
runs hooks only after a person trusts them, so the `codex` harness sets `bypass_hook_trust` in
the config `codex-acp` gives Codex (`CODEX_CONFIG`). OpenCode gets user-level ox hooks instead. Tahoma
never sets `CI` (that forces ox's ephemeral mode). On the `local` and `machine` sandboxes,
which share your HOME for harness CLI logins, Tahoma isolates `ox` from your local SageOx
login, data, cache, and daemon by default: without a coworker `SAGEOX_TOKEN`, `ox` hooks are
silent no-ops, recording and the daemon are disabled, and other `ox` commands refuse rather
than falling back to your account; with a coworker `SAGEOX_TOKEN`, `ox` uses per-sandbox XDG
directories instead of yours. To explicitly share your host SageOx login with `local` or
`machine` coworkers instead, opt in during `./setup.sh` (or set
`TAHOMA_LOCAL_SAGEOX_LOGIN=true` on Tahoma and any `tahoma machine` daemon).
A running ox daemon keeps the `SAGEOX_TOKEN` it started with, and the hooks start one even
before the coworker has a token, so after the token is set or changed the next bootstrap
restarts the daemon (not on the `local` and `machine` sandboxes).

## Turning recording off

**Turn off recording** on the dashboard's Settings page stops automatic recording in the
turns coworkers start after it. They run with `OX_SESSION_RECORDING=disabled` in place of
`auto`, so ox's hooks and `ox agent prime` start no recording, and with
`OX_SESSION_PUBLISHING=manual`, so ox holds any recording such a turn adds to in the
sandbox, out of the ledger and off sageox.ai. That covers a recording the coworker starts
by hand (`ox agent session start`, which doesn't check `OX_SESSION_RECORDING`), and one an
interrupted turn left open, which ox's hooks append the next turn to when it resumes the
session: ox holds it when that next turn ends, but if that turn is interrupted too, ox's
daemon later recovers the recording by the publishing mode it started with, and can upload
it. It isn't a lock: the coworker
keeps its `SAGEOX_TOKEN`, so a turn that runs `ox session upload` itself still publishes
what it holds. A setting Tahoma can't read counts as off. Team context and `ox query`
keep working. A turn already running keeps recording, and the ox daemon still uploads
sessions recorded before. **Turn on recording** goes back to `auto`. The audit log names
who did either (`sageox recording`).

While recording is on, a secret named `OX_SESSION_RECORDING` on a coworker's Access tab
sets the mode for that coworker; while it is off, the secret is ignored. To turn one
coworker's recording off, use `none` rather than `disabled`: ox reads `none` as
`disabled`, and Tahoma masks secret values of 8 or more characters in coworker output,
so `disabled` would be masked wherever the coworker writes the word.

## Several repos

A coworker with one repo starts every turn inside it. One with several starts a
conversation's turns above them, in `conv/<id>/`, where no repo's hooks run, until the
coworker calls `work_in` with the repo the work is in. That turn then ends, and a turn
continuing the same request starts at once inside the repo, under the request's revision,
resuming the same harness session; ox records a resumed session from where its transcript
ends, so each repo's ledger holds only the work done inside it. The turn that ended posts
nothing and leaves the Slack status on: the continuation answers, under the same
`NO_REPLY` rules, and a delegated answer goes back to the asking coworker once. Later
turns of the conversation start inside the repo too, and a request can move between repos
5 times. Cancelling the turn that moved, in Slack or on the dashboard, also cancels the
turn queued to continue it. When a conversation changes exactly one of several repos
without `work_in`, its later turns start inside that repo.
