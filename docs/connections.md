# Connections

## Signing in to a service

`{"id":"linear","kind":"oauth","url":"https://mcp.linear.app/mcp"}` signs the coworker in to
the service's own MCP server, with no broker: ask the coworker to connect (it calls `connect`),
and the person gets a single-use private bearer link (valid for 30 minutes; Tahoma stores only
its token hash in the pending lookup table) that names the server's host and shows a confirmation
page naming the coworker, service and requester before redirecting to sign in. For a service on
Tahoma's list (Atlassian, Attio, Devin, GitHub, Honeycomb, Linear, Notion, PostHog,
SageOx, Sentry, Vexa: `knownMCP` in `internal/tahoma/oauth.go`) Tahoma uses the vendor's
server; for any other, the person is first shown the server's URL with **Connect** and
**Cancel** (buttons only they see in Slack, or a card in their dashboard conversation that
only they can answer; single use, 30 minutes), and Tahoma sends nothing to it unless they
press Connect. When a sign-in a coworker asked for finishes, Tahoma wakes the coworker in
the conversation where it asked, in a turn from the person who asked, so it carries on with
the service; one started from the dashboard's Access tab wakes no one.

The grant belongs to that coworker alone and records who approved it. Tahoma refreshes it,
logs every tool call in the audit log, and **Revoke** on the coworker's *Access* tab
(or `revoke_connection`) cuts off that coworker only and tells the service. Needs a server that
supports dynamic client registration, as most remote MCP servers do.

A sign-in is dropped, and the coworker's next turn asks for a new one, only when it is truly
dead:

- the token endpoint answers `invalid_grant` (the refresh token is revoked or expired);
- it answers `invalid_client` or `unauthorized_client` to a client Tahoma registered
  itself, which Tahoma then forgets so the next sign-in registers again; or
- the service refuses the access token and the sign-in has no refresh token.

Any other failure, such as a timeout, a 5xx, a 400 `temporarily_unavailable` or a gateway's
401 page, keeps the sign-in. The call fails with an error the coworker can retry. A slow token
endpoint only delays the call that is refreshing (no database transaction is held open across the
request); another call for the same connection waits at most 5 seconds for that refresh,
then fails with a retryable error. If the new tokens can't be stored, the call fails rather than
going on with tokens Tahoma will lose. The *Access* tab shows where each sign-in stands
(signed in, failed with the error, or needing a new sign-in), and expired sign-in links are
deleted a day after they expire.

## Services that take a token

GitHub, Devin and Vexa take a token rather than a sign-in: the proxy sends the coworker's
`GITHUB_TOKEN` or `DEVIN_API_KEY`, which its sandbox gets too (its own secret, or the shared
one from `TAHOMA_SANDBOX_ENV`), or the `vexa.key` secret, which stays out of the sandbox; if
it is missing, the person is asked to paste it ([Secrets](secrets.md)). `DEVIN_API_KEY` is the API key
(`cog_…`) of a service user made in Devin's Settings → Devin API → Service users; the
coworker's Devin sessions run as that service user, with what its role allows. Devin's API
calls nothing back when a session finishes or asks a question, so the coworker learns it only
when it checks the session with Devin's tools.

## Static keys and Pipedream

Static keys work too:
`{"id":"linear","kind":"mcp","url":"https://mcp.linear.app/mcp","headers":{"Authorization":"Bearer secret:linear.key"}}`
or `{"id":"gmail","kind":"pipedream","app":"gmail"}` (needs `PIPEDREAM_CLIENT_ID`, `PIPEDREAM_CLIENT_SECRET`, `PIPEDREAM_PROJECT_ID`). Composio's MCP URL works as `kind: mcp`.

## Code Mode pilot for GitHub checks

The optional [pr-ci skill](../examples/skills/pr-ci/SKILL.md) checks up to 30 open
pull requests in one repository. A fixed script makes the MCP calls in the
sandbox and returns PR numbers grouped by outcome. Job details stay out of
model context. Each read still goes through Tahoma's connection proxy.

1. In **Skills**, choose **Import link** with
   `https://github.com/sageox/tahoma/tree/main/examples/skills/pr-ci`, or choose
   **Upload folder** and select [examples/skills/pr-ci](../examples/skills/pr-ci).
   Review `SKILL.md` and `scripts/checks.mjs`, enter `github-ci` under
   **Required connections**, then choose **Propose v1**, **Mark reviewed**, and
   **Approve and publish v1** to add it to the [skill library](coworkers.md#skill-library).
   Each coworker still needs its own access.
2. Use an isolated sandbox with Node 22 and an ACP harness that passes
   `TAHOMA_ACP_MCP` to shell commands. This variable contains the turn's bearer
   token. Never print or save it.
3. In **Access**, save a dedicated read-only GitHub token restricted to the
   intended repositories as [`ci.key`](secrets.md). It needs to read pull
   requests and check runs. The dotted name keeps it out of the sandbox
   environment. Avoid granting a broader token to the same sandbox.
4. In **Config**, add this entry to `connections`. The
   [GitHub MCP server](https://github.com/github/github-mcp-server/blob/main/docs/remote-server.md)
   must support `list_pull_requests` and `pull_request_read` with `get_check_runs`.

   ```json
   {
     "id": "github-ci",
     "kind": "mcp",
     "url": "https://api.githubcopilot.com/mcp/",
     "headers": {
       "Authorization": "Bearer secret:ci.key",
       "X-MCP-Readonly": "true",
       "X-MCP-Tools": "list_pull_requests,pull_request_read"
     }
   }
   ```

5. Assign `pr-ci` to the coworker — either via **Use on coworker → Review in Config**
   after publishing, or under **Config → Library skills → Choose skills** — and save.
   In a new turn ask “Use pr-ci to summarize the open PR checks in OWNER/REPO.”
   Publishing a new version leaves each coworker on its selected version
   until you change it in **Config** and save.

To try the example with fake data, run
`go test -count=1 -run '^TestPRCISkill$' -v ./internal/tahoma` from the repository
root with the [test prerequisites](../CONTRIBUTING.md#prerequisites). This
proposes, reviews, approves and pins the skill in a disposable library and checks
the summary and proxy audit records for 30 synthetic PRs. No GitHub token or
model is needed.

The script reads the newest 30 open PRs and reports `limited: true` if it sees
another. It allows one page of 100 checks per PR, 1 MiB per response and a
minute for the sweep. Missing, incomplete or unreadable checks are unknown.
Only an all-success result passes. This snapshot excludes separate commit
statuses and branch protection rules.

The read-only boundary depends on upstream permissions. The turn bearer can
still use other configured connections. Each proxied call has its own audit
entry with the tool and HTTP status. A tool error inside HTTP 200 appears as 200.

## Google Drive

`{"id":"google-drive","kind":"google"}` signs the coworker in to Google Drive. It has no URL:
the id names a sign-in Tahoma knows how to do with its own OAuth client (`oauthProviders` in
`internal/tahoma/`; `google-drive` asks for the `https://www.googleapis.com/auth/drive`
scope). The person signs in the same way as for other services: the coworker calls `connect`
with `google-drive`, and the person gets a private link, picks their Google account, clicks
Allow and sees "Connected". One grant per coworker; it acts as the account that signed in.

From the next turn the coworker gets two things. First, Google's Drive MCP server
(`https://drivemcp.googleapis.com/mcp/v1`) at `/mcp/c/google-drive`, like any other connection:
Tahoma adds the access token to each request, and every tool call is in the audit log. Its
tools are `search_files`, `read_file_content`, `list_recent_files`, `get_file_metadata`,
`get_file_permissions`, `create_file`, `copy_file` and `download_file_content`. Second, as
before, the token itself: these tools carry a file's content as base64 inside the tool call,
which does not suit large or binary files, so the coworker can also call the Drive API
directly. At the start of each turn with a grant, Tahoma puts a fresh access token in the
sandbox as `GOOGLE_ACCESS_TOKEN`, with its expiry (unix seconds) in
`GOOGLE_ACCESS_TOKEN_EXPIRES_AT`; access tokens last about an hour, and the
`google_access_token` tool renews one mid-turn for long work: it writes a fresh token to a file
in the turn's sandbox (removed when the turn ends) and answers with the file's path and the
expiry, not the token. The refresh token stays in Tahoma, and the leak scan masks the access
token if it appears in what a turn reports.

Unlike other connections, though, the sandbox holds a usable Google token for up to an hour, so
the sandbox, and anything that can instruct the coworker, can use Drive as the signed-in
account for that time, and the scope is all of that account's Drive; what is done with it is
not in the audit log. Sign in with a dedicated account that has only the folders the coworker
needs shared with it.

The Drive MCP server is a Google Developer Preview, and Google serves it only after three
settings, made once ([Google's
guide](https://developers.google.com/workspace/drive/api/guides/configure-mcp-server)):
membership in the Google Workspace Developer Preview Program; the Drive MCP API
(`drivemcp.googleapis.com`) enabled beside the Google Drive API in the Google Cloud project of
Tahoma's OAuth client; and **Use this client for an AI-powered agent** selected on that
client (Google Auth Platform → Clients). Google's tool reference lists the `drive` scope among
those the server accepts, so a sign-in made before should need no redoing.

A google connection is refused for a coworker on a `machine` sandbox, which stores its commands
and their environment. On the `local` sandbox, which runs with Tahoma's own environment, the
client secret is visible to the coworker, so Google sign-in belongs on an isolated sandbox.
Revoke works as above: Tahoma asks Google to revoke the grant and says so when Google does
not confirm. Rotating the client secret needs no new sign-ins, as a grant does not hold it.

Tahoma's Google OAuth client is set with `GOOGLE_OAUTH_CLIENT_ID` and
`GOOGLE_OAUTH_CLIENT_SECRET`: create it in Google Cloud as a **Web application** with one
authorized redirect URI, `<TAHOMA_PUBLIC_URL>/oauth/callback`, and set its consent screen to
**Internal**, so only accounts in the company's Google Workspace can sign in and refresh tokens
do not expire after seven days. Without the two variables Tahoma still starts, and a Google
sign-in attempt is refused with a message naming them.

## Where a connection may point

An `mcp` (including connections with `kind` omitted) or `oauth` connection's URL must be
`https`, and may not point Tahoma at a private network: loopback, private (RFC 1918,
`fc00::/7`), link-local (`169.254.0.0/16`, `fe80::/10`, where cloud metadata lives), CGNAT
(`100.64.0.0/10`), NAT64 (`64:ff9b::/96`, `64:ff9b:1::/48`), unspecified, multicast, and
reserved addresses are refused, IPv4-mapped IPv6 included. `kind: pipedream` uses
Pipedream's fixed MCP server and takes no `url`. A URL is checked when a config is saved
(an address in it, or the addresses its name resolves to; a name that doesn't resolve then
passes) and again each time Tahoma connects: for OAuth discovery, registration, token and
revocation calls, the endpoints the service's metadata names, each redirect, and every call
through the `/mcp/c/` proxy, which connects to the address it checked. To reach an
internal MCP server, such as one on a tailnet, list its range or its host suffix in
`TAHOMA_CONNECTION_ALLOW` ([Configuration](configuration.md)).

A saved config with a URL the rule refuses is not changed: calls through it fail with an
error that names the address, and the config can't be saved again until the URL is fixed
or allowed. Every call goes over `https`, the endpoints a service's metadata names and
each redirect included. Connection calls use no HTTP proxy (`HTTPS_PROXY`), whose address
is all a check could see; a built-in provider's sign-in endpoints (Google's) do.

## Who asked

On a Tahoma with `TAHOMA_ASKER_KEY` set, a connection with `"asker": true` also sends the
service a header Tahoma signs, naming whose turn each call was made in: see [Who
asked](tahoma-asker.md). An `asker` connection is refused on `machine` and `rex` sandboxes,
where coworkers run as one OS user, and `local` sandboxes are refused when `TAHOMA_ASKER_KEY`
is set.
