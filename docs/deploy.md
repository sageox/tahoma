# Deploy

To try Tahoma on your own computer first, follow the [quick start](../README.md#quick-start).

## What Tahoma needs

| | |
|---|---|
| **Postgres** | One database for every Tahoma process, with the `pg_trgm` extension available (the official images and RDS have it). Tahoma migrates it when it starts, and its user must be able to create event triggers ([Database](database.md)). |
| **Temporal** | One [Temporal namespace](temporal.md) shared by every replica. Each replica runs a clock Worker and a conversation Worker. Local setup provisions Temporal and separate persistence automatically. |
| **A public HTTPS address** | `TAHOMA_PUBLIC_URL`. Slack sends events there, people open the private links Tahoma sends them there, and sandboxes on other hosts (E2B, Nitro, Daytona, machines) call Tahoma's MCP server there. Docker and local sandboxes reach Tahoma directly. |
| **Slack** | Tahoma's own app, and an app configuration token to make one per coworker ([Slack](slack.md)). |
| **Sandboxes** | One or more providers ([Sandboxes](sandboxes.md)). |
| **Model access** | API keys passed into sandboxes (`TAHOMA_SANDBOX_ENV`, or a coworker's own secret) or kept in Tahoma, which adds them to the harness's requests (`TAHOMA_PROXY_KEYS`), or, on `local` and `machine` sandboxes, that computer's own CLI logins. |
| **Dashboard sign-in** | OIDC (`TAHOMA_OIDC_*`), an AWS Application Load Balancer (`TAHOMA_ALB_ARN`), or local dev login (`TAHOMA_DEV_USER`) (next section). |

## The dashboard's sign-in

Every page of the dashboard, its API, the sandbox Terminal WebSocket, streams, voice calls, and AG-UI require a signed-in person. Everyone it lets in can create coworkers and change any of them but Tahoma, whose config is in code. Pick at most one of these modes (setting more than one refuses to start; with none set, the dashboard answers `401` and Slack works as before):

### OpenID Connect (OIDC)

Use any OIDC provider (Google, Okta, Microsoft Entra ID, Keycloak, …) without an AWS load balancer:

1. Use a dedicated HTTPS hostname for Tahoma that does not serve untrusted applications, even on other ports (browsers do not isolate cookies by port). Use loopback HTTP only for testing when all services on the same hostname are trusted. Register a web OAuth/OIDC client with your provider and set its redirect (callback) URI to `<TAHOMA_PUBLIC_URL>/auth/callback`.
2. Set:
   - `TAHOMA_OIDC_ISSUER` to the provider's `https://` issuer URL (Tahoma fetches `<TAHOMA_OIDC_ISSUER>/.well-known/openid-configuration`);
   - `TAHOMA_OIDC_CLIENT_ID` and `TAHOMA_OIDC_CLIENT_SECRET`;
   - `TAHOMA_ALLOWED_EMAIL_DOMAINS` to the comma-separated email domains allowed to sign in.

Provider issuer examples:

| Provider | `TAHOMA_OIDC_ISSUER` |
|---|---|
| Google | `https://accounts.google.com` (set the OAuth consent screen to **Internal** when limiting to one Google Workspace) |
| Okta | `https://<your-org>.okta.com/oauth2/default` |
| Microsoft Entra ID | `https://login.microsoftonline.com/<tenant-id>/v2.0` |
| Keycloak | `https://<host>/realms/<realm>` |

Tahoma uses authorization code flow with PKCE (`S256`), single-use `state`, and `nonce`, requests the `openid email profile` scopes, verifies the ID token's signature (`RS256`/`ES256`) against the provider's JWKS, and requires `email_verified: true` with an email domain (and, for Google issuers, Workspace `hd` claim) in `TAHOMA_ALLOWED_EMAIL_DOMAINS`. Signed-in sessions live in an `HttpOnly`, `SameSite=Lax` cookie (`__Host-tahoma_session` over `https://`, `tahoma_session` on local `http://`, 8-hour TTL) sealed with a key derived from `TAHOMA_SECRET_KEY`, and `POST /auth/logout` revokes the session ID server-side and redirects to `/auth/logged-out` so signing out never silently restarts SSO. When `TAHOMA_PUBLIC_URL` is a loopback URL and the request arrives directly without forwarding headers, `/auth/login` canonicalizes local aliases (such as `localhost` vs `127.0.0.1`, including local Vite dev proxies) onto `TAHOMA_PUBLIC_URL` so the state cookie matches the OAuth callback origin. Set the same `TAHOMA_SECRET_KEY` on every Tahoma process. Both `TAHOMA_OIDC_CLIENT_SECRET` and `TAHOMA_SECRET_KEY` are withheld from sandbox environments, and production OIDC deployments must use isolated sandboxes (`docker`, `e2b`, `daytona`, or `nitro`, not `local` — which shares Tahoma's OS user and `secret.key`); if serving behind a reverse proxy, enforce per-client-IP rate limiting on `/auth/login` and `/auth/callback` at the proxy (Tahoma's built-in callback limit keys on the TCP peer rather than trusting `X-Forwarded-For`).

To test OIDC end-to-end on your own machine without registering an external app first, run `just oidc-up` (which overlays [`compose.oidc.yaml`](../compose.oidc.yaml) with an ephemeral CNCF Dex provider and prints a generated per-run password kept out of `.env` and sandboxes for `dev@example.com` and disallowed-domain `outsider@other.test`) or `just smoke-oidc` to run the automated login, domain-rejection, logout, and cookie-revocation smoke suite. `./setup.sh` can also configure OIDC interactively for `https://` providers in Compose (or loopback `http://` host providers when `--no-start` is passed).

### AWS Application Load Balancer

Put Tahoma behind an AWS Application Load Balancer whose HTTPS listener authenticates people with OpenID Connect (`openid email profile`), and set `TAHOMA_ALB_ARN` to the balancer's ARN and `TAHOMA_ALLOWED_EMAIL_DOMAINS` to the email domains whose people may use the dashboard. Tahoma checks the balancer's signature on the `X-Amzn-Oidc-Data` header with the balancer's public key, so a request that reaches Tahoma another way can't claim to be anyone. In ALB mode, `/auth/*` routes return `404` and session cookies are ignored.

Slack, sandboxes, machines and webhook callers can't sign in. Tahoma checks their requests itself (Slack's signature, a turn's token, a machine's token, a webhook's key). So an authenticating balancer must forward these paths without sign-in: `/slack/events`, `/slack/interactions`, `/mcp`, `/mcp/*`, `/machine/*`, `/hooks/*` ([Webhooks](webhooks.md)), `/healthz`, `/.well-known/tahoma-keys` with `TAHOMA_ASKER_KEY` ([Who asked](tahoma-asker.md)), and exactly `GET /api/presence` with `TAHOMA_PRESENCE_TOKENS` ([Presence feed](presence.md)). Everything else, the links Tahoma sends people included, can require sign-in. The link pages don't check the email domain themselves: their token and the sign-in guard them. With Google, make the OAuth client's consent screen **Internal**, so only your Workspace's accounts can sign in at all.

### Dev login (local only)

To try the dashboard on one machine without configuring OIDC or an ALB, set `TAHOMA_DEV_USER` to an email address (for example `dev@localhost` or `you@example.com`). Every request to the dashboard port is signed in as that email, with no password or cookie (standing Tailnet DM/lab/AWS grant changes, AWS credentials, and tailnet approvals still require a verified ALB, OIDC, or Slack sign-in).

Because dev login trusts anyone who can reach the port, Tahoma logs a startup warning, displays a non-dismissible warning banner across every dashboard page, **refuses to start unless both `TAHOMA_ADDR` and `TAHOMA_PUBLIC_URL` are loopback hosts** (`localhost`, `127.0.0.1`, or `[::1]`), and rejects requests with non-loopback `Host` or proxy forwarding headers. In Docker Compose (`compose.yaml`), where the container port is published on `127.0.0.1` only while Tahoma binds `0.0.0.0:8080` inside the container, `TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE=true` allows wildcard bind addresses and private container-bridge peer IPs while still enforcing a loopback `TAHOMA_PUBLIC_URL`, loopback `Host` header, and no `Forwarded`/`X-Forwarded-*` headers. Never put dev login behind a public tunnel or reverse proxy: use OIDC sign-in once a public address is configured.

## Running in production

Each [stable release](https://github.com/sageox/tahoma/releases) provides the control
plane image `ghcr.io/sageox/tahoma:vX.Y.Z` for Linux amd64 and arm64. Replace `vX.Y.Z`
with the release tag. You can also build the distroless image from source with the
[`Dockerfile`](../Dockerfile).

```bash
docker build --build-arg COMMIT=$(git rev-parse HEAD) --build-arg VERSION=$(git describe --tags --exact-match HEAD 2>/dev/null || true) -t tahoma .
```

Run replicas against the same application database and Temporal deployment.
The relay uses Postgres `LISTEN`/`NOTIFY` to wake the [conversation Workflow](temporal.md#always-on-conversations).
Temporal retries interrupted work. The relay also checks for unfinished turns
when it reconnects. All replicas need the following [settings](configuration.md).

- `TAHOMA_TEMPORAL_ADDRESS`, `TAHOMA_TEMPORAL_NAMESPACE`, `TAHOMA_TEMPORAL_DEPLOYMENT`
  and the same `TAHOMA_TEMPORAL_TARGET` or persistent `TAHOMA_TEMPORAL_TARGET_FILE`.
  Remove the retired `TAHOMA_SCHEDULER` setting. Start this version with a fresh
  application database and Temporal deployment.
- `TAHOMA_DATABASE_URL` and `TAHOMA_PUBLIC_URL`;
- `TAHOMA_ADDR=0.0.0.0:8080`: the default, `127.0.0.1:8080`, can't be reached from outside
  the container;
- `TAHOMA_SECRET_KEY`, 64 hex characters (`openssl rand -hex 32`), the same for every process
  and never changed: it seals every stored secret and sign-in. Without it each process makes a
  key of its own in `TAHOMA_DATA`, which a new container doesn't have.

Tahoma logs to stderr, one `key=value` line per event. These lines tell what happened
without the dashboard:

- `msg=audit` is the [audit log](dashboard.md): who created, changed, paused, connected or
  deleted a coworker, and more. A config change names the fields and skills it changed, as in
  `detail="r5: lock it (changed skills/triage, args)"`. A create or delete leaves out the
  config snapshot in stderr logs; the dashboard's audit log keeps a copy with literal
  connection headers, connection URL paths/credentials, and repo URL credentials redacted.
  On upgrade, rotate any literal credentials that appeared in older audit entries and keep
  pre-upgrade backups and exports restricted; the backfill only redacts live audit rows.
- `msg="tool call"` is each call a turn made to Tahoma's tools, and `refused=` what a refused
  one was told.
- `msg="run finished"` is each turn's end: its coworker, conversation, revision, what started
  it (`trigger`, `by`) and its state. Tahoma tells people of the problems behind failed
  turns itself, in `TAHOMA_ALERT_CHANNEL` or in DMs ([Problems and alerts](problems.md)).
- `msg=bootstrap` warns of a problem setting up a sandbox, such as a repository that couldn't
  be cloned, with git's reason.

In `refused=` and `msg=bootstrap` text, the coworker's secrets and token-shaped strings are
masked, as in run output, and each URL is cut to its host.

`GET /healthz` answers `ok <commit>` (or `ok <version> <commit>` when built with a release
tag `VERSION`). The same build info is logged on startup in `msg="tahoma listening"` (`commit=`
and, for tagged builds, `version=`) and shown in the dashboard sidebar (displaying the release
tag when set, otherwise the commit). Tahoma can't
report its own outage, so watch it from a monitor outside tahoma. On SIGTERM a
process releases the turns it holds, and another process reattaches to their harnesses, which
keep running in their sandboxes. A released turn survives any number of deploys: only a process
that dies holding a turn counts toward the 3 takeovers after which the turn is failed. The image has no Docker CLI, so a Tahoma in a container runs
coworkers in remote sandboxes (E2B, Nitro, Daytona) or on machines; for `docker` sandboxes, run
Tahoma on the Docker host. [Configuration](configuration.md) lists every setting.
