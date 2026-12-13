# Secrets

Stored AES-GCM encrypted (`TAHOMA_SECRET_KEY`, 64 hex chars; a dev key is generated in the
data dir if unset). **Names that look like environment variables go into the sandbox**
(`SAGEOX_TOKEN`, `GITHUB_TOKEN`, `ANTHROPIC_API_KEY`, `LINEAR_API_KEY`); global ones apply
to every coworker. A coworker's own secret takes the place of a global one or a
`TAHOMA_SANDBOX_ENV` variable of the same name, so coworkers can share one
`ANTHROPIC_API_KEY` (for Codex, `CODEX_API_KEY`) and anyone who wants a coworker's usage
billed to them gives it their own.
A coworker that gets `CLAUDE_CODE_OAUTH_TOKEN` (a Claude subscription's, from `claude setup-token`)
gets `ANTHROPIC_API_KEY` set empty, which Claude Code takes as none, since `claude -p` uses a key
whenever it has one ([A Claude subscription](sandboxes.md#a-claude-subscription)).
Anything else (`linear.key`, `slack.bot_token`) never leaves Tahoma, and neither does a model
key Tahoma keeps ([below](#model-keys-tahoma-keeps)).

Set them from the dashboard's *Access* tab, or have a coworker ask: `request_secret`, or
`connect` for a service that takes a key. The person who asked pastes the value where only
they can, and the model never sees it: from Slack, on a one-time setup link Tahoma sends
them by DM, since Slack never sees a value; on the dashboard, in a field on a card in their
conversation ([Questions](dashboard.md#questions)). Saving it tells the coworker in a new turn
in that conversation, from the person who saved it, so it carries on with the secret; Cancel
on the card tells it in a quiet turn.

`GITHUB_TOKEN` clones the coworker's repos and is `gh`'s token, so the token's GitHub
account opens the coworker's pull requests. Commits carry the coworker's name at that
account's noreply address, e.g. `Finch (Tahoma) <12345+our-bot@users.noreply.github.com>`,
so GitHub credits them to that account too. Give every coworker one bot account's token
the way they share `ANTHROPIC_API_KEY`, through `TAHOMA_SANDBOX_ENV`, and every coworker
is that one account on GitHub, and one seat in services that seat people by GitHub account.
Without a token, the address is at Tahoma's host (`TAHOMA_PUBLIC_URL`).

Every event and every Slack reply is scanned for the exact secret values injected into
that run plus token prefixes (`oxt_`, `oxp_`, `glpat-`, `ghp_`, `github_pat_`, `xox?-`,
`sk-ant-`, `tskey-`) and the shapes of an AWS access key id and an STS session token; hits are
redacted and the run is flagged for a person, who marks it reviewed on the dashboard's Turns
page ([Flagged turns](dashboard.md#flagged-turns)). Nothing is revoked automatically. The turn's
own Tahoma token is redacted too but flags nothing: it stops working when the turn ends.

## Model keys Tahoma keeps

A key `TAHOMA_PROXY_KEYS` lists (`ANTHROPIC_API_KEY`, `CODEX_API_KEY`) stays out of the
sandbox, wherever its value comes from: the variable of that name (no need to list it in
`TAHOMA_SANDBOX_ENV` as well), a global secret or the coworker's own. (A `local` sandbox
shares Tahoma's own environment, keys and all.) The turn's harness gets
the turn's own Tahoma token in the key's place, with Tahoma's address for that API:
`ANTHROPIC_BASE_URL` for Claude Code, and `openai_base_url` in Codex's config. Tahoma sends
each request on to the API with the real key, so a copy of the token taken from the sandbox
stops working when the turn ends, and a stream or WebSocket Tahoma is still forwarding ends
with it. The other commands Tahoma gives the coworker's secrets to, `setup.sh` among them, get
the key empty. A coworker's own `ANTHROPIC_BASE_URL` still gets requests made with its own key.
Tahoma's key goes only to an address the operator set (`ANTHROPIC_BASE_URL` in
`TAHOMA_SANDBOX_ENV`) or to Anthropic's: anyone signed in to the dashboard can save a secret,
and a saved address must not take the deployment's key elsewhere. Tahoma sends the key only to
the paths the CLIs call, and what is below them: Anthropic's `/v1/messages`, `/v1/models` and
`/api/hello`, OpenAI's `/v1/responses` and `/v1/models`. None of them hands out a credential of its
own, as OpenAI's `/v1/realtime/client_secrets` would, for up to two hours. A turn has at most 16
of these requests in flight at once.

During a turn, a tool in the sandbox that reads `ANTHROPIC_BASE_URL`, as Anthropic's SDKs do,
works the same way; one that calls the API at its own address gets the token as its key, and
the API refuses it. Tahoma's refusals are 403s in the API's own error shape, which Claude Code
shows at once; it retries a 401 instead of showing it.
