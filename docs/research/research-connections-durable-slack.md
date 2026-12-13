# Tahoma research: connections, durable execution, Slack identity, language

Date: 2026-10-28. Sources are cited inline. Repo stats were pulled with `gh api` on this date. A claim marked *(secondary)* comes from a third-party write-up I could not confirm against a primary source.

---

## TL;DR

| Area | Recommendation |
|---|---|
| Connections | Every connection resolves to **a list of MCP server specs (URL + headers), env secrets, or both**. Build three things in: (1) raw remote MCP URL + static header/bearer (this covers GitHub's remote MCP with a PAT, plus Linear, Notion, Sentry and similar), (2) a Composio adapter, (3) a Pipedream adapter. GitHub PAT is also an env secret (`GH_TOKEN`, git credential). Add a thin **MCP credential-injecting proxy** in Tahoma, because the Composio/Pipedream credentials are *project-wide* and must not reach the sandbox. Defer the generic MCP OAuth 2.1 client (CIMD/DCR) to phase 2. |
| Durable execution | **Don't adopt Temporal/Restate/Hatchet/Inngest.** An agent run can't be replayed deterministically. Its real checkpoint is *(harness session ID + persistent workspace volume)*. Use one Postgres `runs` table (SQLite for single-node) with `FOR UPDATE SKIP LOCKED` claim, a **heartbeat lease** (e.g. 30 s heartbeat, 2 min expiry), attempt counter with backoff, and a `checkpoint` JSON column. Cron is a `schedules` table with `next_run_at` and a unique `(schedule_id, fire_at)` key. River (Go) is the closest off-the-shelf fit, but it has **no heartbeat**: a dead worker on a 2 h job is detected only after `JobTimeout + 1h`. |
| Slack | Default: **one Slack app per coworker** via `apps.manifest.create` (config token kept alive with `tooling.tokens.rotate`) → the creator agent posts the returned `oauth_authorize_url` as a one-click "Install" button → Events API (HTTP) at `/slack/events/{app_id}`. Fallback (no click, no ingress): a single Tahoma app in Socket Mode posting with `chat:write.customize` personas. Experimental zero-click: `apps.developerInstall` (undocumented; used by the open-source Slack CLI). New apps must use `features.agent_view`. |
| Language | **Go.** Each ecosystem piece Tahoma needs exists in both languages. Go's are the more mature or official ones for Slack, sandboxes (Daytona/Modal Go SDKs, Docker), and Postgres queues (River). Rust is viable (rmcp, the ACP reference SDK, slack-morphism, sqlx, bollard). The cost would be hand-written E2B/Daytona clients and reliance on a 1-maintainer Slack crate. |

---

## Part 1: Automatic connections

### How each provider gives an agent authenticated tool access

**Pipedream Connect** (acquired by Workday, announced 2025-11-19: [SiliconANGLE](https://siliconangle.com/2025/11/19/workday-acquire-pipedream-extend-ai-agent-integrations-across-enterprise-apps/), [Orrick](https://www.orrick.com/en/News/2025/11/Workday-to-Acquire-Pipedream))
- Remote MCP endpoint `https://remote.mcp.pipedream.net/v3` (streamable HTTP or SSE). Auth is `Authorization: Bearer <developer token>`, obtained with an OAuth client-credentials grant against `api.pipedream.com/v1/oauth/token`. **The token is project-wide.**
- Per-user scoping comes from headers: `x-pd-project-id`, `x-pd-environment`, `x-pd-external-user-id`, `x-pd-app-slug` (one MCP server per app), plus optional `x-pd-account-id` and `x-pd-oauth-app-id`.
- When the user hasn't connected the account, the tool result contains a `connect.html?...ctok_` link the user can open. No extra implementation is needed. Tool errors come back as `isError: true` results. ([docs](https://pipedream.com/docs/connect/mcp/developers.md))
- Pricing: credits (1 credit = 30 s of compute, consumed by MCP tool calls) plus unique external users. Development mode is free. Community/staff threads quote 100 included users, then $2 per additional *active* user per month. ([pricing docs](https://pipedream.com/docs/pricing.md), [community](https://pipedream.com/community/t/clarification-on-pricing-is-the-additional-2-for-an-extra-external-user-charged-monthly-or-is-it-a-one-time-fee/13692))
- Self-host: no. Official SDKs: TS and Python. **No Go or Rust SDK**, but none is needed: it's plain MCP over HTTP plus one token POST.
- Risk: the Workday acquisition puts the indie/startup pricing roadmap in question.

**Composio**
- `composio.create(user_id)` returns a long-lived "Tool Router" session. `session.mcp.url` and `session.mcp.headers` (an `x-api-key`) plug into any MCP client. ([docs](https://docs.composio.dev/tool-router/using-with-mcp-clients), [sessions](https://docs.composio.dev/kb/guide/mcp-tool-router-sessions.md))
- Managed OAuth apps for about 1,000 toolkits. Repo: [ComposioHQ/composio](https://github.com/ComposioHQ/composio) (30.8k★, MIT SDKs, but the platform is closed).
- Pricing changed in 2026 *(secondary)*: the $29/mo tier went to 50K calls, the mid tier is now $599/mo, and self-managed credentials sit behind $599. Self-hosting is Enterprise-only. ([Scalekit analysis](https://www.scalekit.com/blog/composio-pricing-change), [ecorpit](https://ecorpit.com/mcp-authentication-composio-vs-arcade-2026/))
- **Security incident, May 21 2026:** an attacker reached internal systems. About 5,001 GitHub OAuth tokens and 5,241 API keys were exposed, and Composio revoked all user GitHub tokens. ([Composio disclosure](https://composio.dev/blog/composio-may-2026-security-incident), [follow-up](https://composio.dev/content/how-composio-rebuilt-credential-security-after-may-2026), [Material Security](https://material.security/resources/the-composio-breach-one-token-10242-doors)). This is a strong argument for keeping high-value credentials such as the GitHub PAT **out** of third-party custody, and for making providers pluggable.
- SDKs: Python and TS only. Go/Rust use plain HTTP.

**Arcade.dev**
- Model: `tools.execute(tool, input, user_id)`. If the user isn't authorized, Arcade returns an authorization URL, and Arcade stores the tokens. ([auth tool calling](https://docs.arcade.dev/home/auth/auth-tool-calling))
- Also an MCP framework ([ArcadeAI/arcade-mcp](https://github.com/ArcadeAI/arcade-mcp), MIT, Python) that lets you write your own servers with auth.
- Pricing: free tier, then $25/mo Growth. Self-hosted *workers* (tool servers) are allowed. The Engine (auth broker) is self-hostable only on Enterprise via Helm. ([pricing blog](https://blog.arcade.dev/pricing-updates), [deployment](https://docs.arcade.dev/en/guides/deployment-hosting.md))
- SDKs: Python, JS. No Go/Rust.

**Nango**
- An OAuth plus API-proxy platform with 500+ APIs. The OSS repo ([NangoHQ/nango](https://github.com/NangoHQ/nango), 13k★, Elastic License per secondary sources) supports **free self-host limited to Auth + Proxy**. Its MCP server (`api.nango.dev/mcp`, per-connection tools) is Cloud or Enterprise-self-host only. Cloud MCP starts at the paid Starter tier, about $50/mo *(secondary)*. ([self-hosting docs](https://www.nango.dev/docs/guides/platform/self-hosting), [MCP](https://nango.dev/platform/mcp))
- It is the most realistic **self-hosted OAuth broker**: you could run free Nango for token custody and refresh, then have Tahoma mint the bearer headers for remote MCP servers.

**Klavis AI**
- Apache-2.0 ([Klavis-AI/klavis](https://github.com/Klavis-AI/klavis), 5.8k★, last push 2026-06). It ships Docker images of many MCP servers plus "Strata", a progressive tool-discovery MCP. The hosted version handles OAuth. ([augmentcode listing](https://www.augmentcode.com/mcp/klavis-mcp-platform), [rywalker](https://rywalker.com/research/klavis-ai))
- Useful as a source of self-hostable MCP server images. It is less useful as the auth layer.

**Smithery Connect**
- A managed service that maintains OAuth apps for popular servers, refreshes tokens, and sets status `auth_required` when refresh fails. Its auth layer is the OSS [agent.pw](https://smithery.ai/docs/use/connect). Managed only.

**Plain remote MCP servers with OAuth (vendor-hosted)**
- Remote MCP servers are OAuth 2.1 resource servers. The **2026-07-28 spec deprecates Dynamic Client Registration in favor of Client ID Metadata Documents (CIMD)**: `client_id` is an HTTPS URL to a JSON doc. Clients must send RFC 8707 `resource`, validate `iss`, and key stored credentials by issuer. Static pre-registered credentials remain supported. ([spec: client registration](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization/client-registration), [ssojet summary](https://ssojet.com/blog/mcp-authorization-spec-2026-07-28-what-changed))
- Many first-party vendors (GitHub, Linear, Notion, Sentry, Atlassian, Slack's own MCP server) now host these. GitHub's also accepts a PAT as a bearer token. So "URL + bearer header" covers a large share of real needs without any broker.
- Harnesses (Claude Code, Codex, opencode) can already do the interactive OAuth dance themselves. In a headless sandbox there's no browser, so Tahoma must hold the tokens and inject headers.

### Comparison

| | Per-user MCP endpoint | OAuth custody | Self-host | Go/Rust SDK | Pricing shape |
|---|---|---|---|---|---|
| Pipedream | yes, headers on one URL | Pipedream | no | none (HTTP) | credits + $/active user |
| Composio | yes, session URL | Composio | Enterprise | none (HTTP) | per tool call; 2026 hikes |
| Arcade | tool API + MCP | Arcade Engine | Enterprise (workers: yes) | none | free / $25 / ent |
| Nango | Cloud/Ent only | Nango | free (auth+proxy only) | none (HTTP) | per connection |
| Klavis | yes | Klavis (hosted) | OSS servers | none | hosted plans |
| Smithery | yes | Smithery | no | none | hosted |
| Raw remote MCP | the vendor URL | **Tahoma** | n/a | MCP SDK | free |

None of these has a Go or Rust SDK, and none needs one. Each provider's integration reduces to "an HTTP call to get a URL plus headers", followed by standard MCP.

### Recommended abstraction

A connection's only job is to produce what a harness consumes:

```go
// Resolved per run, for (coworker, connection).
type Resolved struct {
    MCP []MCPServer        // name, url, headers (streamable HTTP)
    Env map[string]string  // e.g. GH_TOKEN for git/gh
}
type Provider interface {
    Resolve(ctx context.Context, coworkerID string, cfg json.RawMessage) (Resolved, error)
}
```

Built-ins, in order. Stop when the real needs are met.

1. **`mcp`**: a URL plus static headers, with secrets from Tahoma' secret store. Covers GitHub remote MCP with a PAT and every vendor that accepts API keys.
2. **`github`**: a PAT exposed as `GH_TOKEN` plus a git credential helper, and optionally also as the `mcp` entry above. Needed for clone/push regardless of MCP.
3. **`composio`**: calls `POST /tool_router/session` with `user_id = coworker id`, then returns the URL and headers.
4. **`pipedream`**: mints and caches a client-credentials token and returns one MCP entry per app slug with `x-pd-*` headers.
5. Phase 2: **`mcp-oauth`**, where Tahoma itself is the OAuth client (CIMD document served by Tahoma, auth-code + PKCE via a link posted in Slack, refresh-token storage). Both the Go and Rust MCP SDKs ship client-side OAuth helpers.

**Where I'd break KISS, and why:** the Composio `x-api-key` and the Pipedream bearer are **project-wide** credentials. Anything inside the sandbox can read harness config. A coding agent running untrusted repo code could exfiltrate the key and act as *every* user. So Tahoma should expose each resolved MCP server to the sandbox as `https://tahoma/mcp/{run_token}/{conn}`. That is a small reverse proxy (`httputil.ReverseProxy` in Go, about 50 lines) that validates the per-run token and adds the real headers. A raw PAT or a vendor bearer scoped to one coworker may go straight into the sandbox if the operator accepts that. The proxy is still the default for uniformity. The cost: one more hop, and streamable-HTTP/SSE passthrough must not buffer.

Identity decision: use the **coworker ID as the provider's `user_id`/`external_user_id`**, so the coworker acts as itself. Per-human delegation (acting as whoever asked in Slack) is a later feature. It changes billing on Pipedream (per external user) and consent UX.

Connect-account UX: Pipedream returns a connect link inside the tool result, and Composio returns an auth link. The harness surfaces that text, and the Slack bridge posts it. No custom UI is needed.

---

## Part 2: Durable execution for long agent runs

### What "resume" actually means for an agent run

A 2-hour Claude Code/Codex run is one long nondeterministic process. Workflow engines resume by *replaying the code* and skipping journaled steps. That works only if the run is broken into steps whose results are recorded. An LLM loop driven by an external CLI harness isn't. The useful durable state is:
- the **workspace** (a persistent volume or sandbox snapshot holding repo checkout, notes, harness state dir), and
- the **harness session ID** (`claude --resume <id>`, `codex resume <id>`, opencode session ID). The transcript lives in the workspace, so the harness can continue the conversation with a "you were interrupted; continue" prompt.

So the scheduler has to guarantee:
1. at most one live executor per run (a lease),
2. fast detection of a dead executor (a heartbeat),
3. a bounded number of retries with backoff, and
4. the checkpoint (session ID, sandbox ID, last event offset) recorded *before* it's needed.

Every engine below provides these, but most bring a lot more with them.

### Comparison

| | Self-host footprint | Go | Rust | Worker dies mid 2 h run | Cron | License |
|---|---|---|---|---|---|---|
| **Temporal** | server (4 services) + Postgres/Cassandra (+ES optional); heavy | first-class SDK | official `temporalio-sdk` 1.1.0 (2026-10) | activity **heartbeat timeout** → retry; workflow code replays deterministically; activity must resume itself from heartbeat details | Schedules built in | MIT |
| **Restate** | single Rust binary with embedded log/storage | SDK (70★ repo) | SDK (89★) | journaled `ctx.run` steps replay; long handler gets inactivity/abort timeouts → retried from journal | no native cron; pattern via delayed self-send ([guide](https://docs.restate.dev/guides/cron.md)) | BSL server, MIT SDKs |
| **Hatchet** | Go engine + Postgres (RabbitMQ optional) | yes (engine is Go) | no | durable tasks checkpoint; heartbeats; reassign on worker loss | built in | MIT ([repo](https://github.com/hatchet-dev/hatchet) 8.2k★) |
| **Inngest** | Go single binary (SQLite/Postgres + Redis) | SDK | no | step functions replay completed steps; each step is a separate HTTP call | built in | **SSPL** with delayed Apache |
| **DBOS** | library only; Postgres | `dbos-transact-golang` (864★) | no | checkpointed steps; a restarted executor recovers **its own** workflows; recovering another dead executor's needs the admin API or (commercial) Conductor ([docs](https://docs.dbos.dev/production/self-hosting/workflow-recovery)) | scheduled workflows | MIT |
| **Absurd** | **one SQL file** of stored procs; Postgres only | experimental SDK | no (TS, Python) | claim-based leases; steps checkpointed; replay loads cached step results, so code between steps need not be deterministic | **none**: run your own loop with dedupe keys ([Armin, 2026-04](https://lucumr.pocoo.org/2026/4/4/absurd-in-production/)) | Apache-2.0 |
| **River** | library; Postgres **or SQLite** | native | **`riverqueue` 0.4** (same schema) | **no heartbeat**: job rescued after `RescueStuckJobsAfter` (default 1 h, or `JobTimeout+1h`), so a dead 2 h job is noticed up to 3 h later. New `ResumableStep`/cursor API persists step progress across retries | `PeriodicJob` built in | MPL-2.0 ([repo](https://github.com/riverqueue/river) 5.8k★, v0.50) |
| **Apalis** | library; Postgres/Redis/SQLite | no | v1.0.0 (2026-10) | worker heartbeats plus orphaned-job re-enqueue (behaviour varies by backend) | cron via `apalis-cron` | MIT |
| **DIY SKIP LOCKED** | one table | ~200 lines | ~250 lines | whatever you write: a heartbeat lease, then reclaim | `schedules` table | n/a |

River source check: `client.go` says *"RescueStuckJobsAfter must be greater than JobTimeout… Defaults to 1 hour, or… JobTimeout + 1 hour"*, and there's no heartbeat field. Stuck-job handling (`JobStuckHandler`) covers in-process hangs only ([client.go](https://github.com/riverqueue/river/blob/master/client.go), [stuck_job.go](https://github.com/riverqueue/river/blob/master/stuck_job.go)).

### Recommendation: a runs table with heartbeat leases

```sql
create table runs (
  id            uuid primary key,
  coworker_id   text not null,
  trigger       jsonb not null,          -- slack msg / cron / api
  state         text not null,           -- queued|running|waiting|succeeded|failed|canceled
  attempt       int  not null default 0,
  max_attempts  int  not null default 5,
  run_after     timestamptz not null default now(),
  lease_owner   text,
  lease_expires timestamptz,             -- heartbeat pushes this forward
  checkpoint    jsonb not null default '{}', -- {harness, session_id, sandbox_id, event_seq}
  error         text,
  created_at timestamptz default now(), updated_at timestamptz default now()
);
create index on runs (run_after) where state in ('queued','running');
```

- **Claim:** `update runs set state='running', lease_owner=$me, lease_expires=now()+'2 min', attempt=attempt+1 where id = (select id from runs where (state='queued' and run_after<=now()) or (state='running' and lease_expires<now()) order by run_after for update skip locked limit 1) returning *`.
- **Heartbeat:** every 30 s, `update … set lease_expires=now()+'2 min' where id=$1 and lease_owner=$me`. If 0 rows are updated, someone else stole the lease, so kill the local harness. That is the fencing.
- **Checkpoint:** written as soon as the harness reports its session ID, and again on sandbox creation.
- **Resume:** on reclaim with `checkpoint.session_id` set, reattach the same sandbox/volume and start the harness in resume mode with a continuation prompt. Otherwise start fresh. After `max_attempts`, set `failed` and post to Slack.
- **Cron:** `schedules(id, coworker_id, cron_expr, tz, next_run_at)`. A loop claims due rows with `SKIP LOCKED`, inserts a run keyed by a unique `(schedule_id, fire_at)`, and advances `next_run_at`. Use `robfig/cron/v3` (Go) or `croner`/`cron` (Rust) only to parse expressions.
- **Single node:** the same schema on SQLite (`BEGIN IMMEDIATE` replaces SKIP LOCKED, since there's one writer).

Why not River directly (if Go): it brings retries, periodic jobs, a UI (`riverui`) and a SQLite driver for free. The missing heartbeat is the dealbreaker for multi-hour runs. You could use River for short jobs (Slack event handling, cron fan-out) and keep long runs in the lease table, but that makes two systems. One table is less code than the River integration.
Why not Temporal/Restate/Hatchet: they add another stateful service to self-host, and the deterministic-replay or journaling they offer doesn't apply to an opaque CLI harness. Revisit if Tahoma ever drives the LLM loop itself (then Absurd- or DBOS-style per-tool-call checkpoints become valuable).

---

## Part 3: Slack, where each created coworker is its own bot

### The Manifest API

- `apps.manifest.create(token, manifest[, team_id])` is Tier 1 (about 1/min) and needs an **app configuration token**. It returns `app_id`, `credentials{client_id, client_secret, verification_token, signing_secret}` and **`oauth_authorize_url`**. Errors include `managed_app_limit_reached` (an undocumented cap on apps per config token) and `invalid_manifest` with JSON pointers. ([method](https://docs.slack.dev/reference/methods/apps.manifest.create))
- Also available: `apps.manifest.update/export/validate/delete`. Use `update` to change name or scopes. A scope change requires reinstall. ([manifests guide](https://docs.slack.dev/app-manifests/configuring-apps-with-app-manifests))
- **Config tokens:** created **only by a human** in app settings ("Your App Configuration Tokens → Generate Token"). They are scoped to user + workspace, not one app, and expire after **12 h**. Rotate them with `tooling.tokens.rotate(refresh_token)`. The refresh token is **single-use**, so persist the new pair atomically. The method is still beta. ([rotate](https://docs.slack.dev/reference/methods/tooling.tokens.rotate)) So Tahoma needs one-time operator setup: paste the config token *and* refresh token, then rotate every ~6 h forever. If a rotation is lost, a human has to regenerate.
- **Install still needs a click.** `oauth_authorize_url` is the standard OAuth v2 flow: someone with install rights clicks Allow, and admin approval applies if "app approval" is on (always on in Enterprise Grid). There is no documented install API.
- **Undocumented zero-click path:** the open-source Slack CLI calls **`apps.developerInstall`** `{app_id, bot_scopes, outgoing_domains, team_id}`, which returns `api_access_tokens{bot, app_level, user}` directly and handles `app_approval_*` errors with `apps.approvals.requests.create` ([slackapi/slack-cli internal/api/app.go](https://github.com/slackapi/slack-cli/blob/main/internal/api/app.go)). It uses the CLI's own login token (from `slack login`), not a documented config token. It is unsupported and could break, so offer it only as an opt-in "experimental" mode.
- **App-level tokens (`xapp-`, required for Socket Mode)** have no documented creation API. They're generated in the app settings UI. So **per-coworker apps can't use Socket Mode automatically**, except via `apps.developerInstall`, which returns `app_level`.

### Socket Mode vs Events API

- **Socket Mode:** a WebSocket via `apps.connections.open` with an xapp token. No public ingress, ideal for self-hosters. It needs one xapp per app, which is manual for each new app.
- **Events API:** an HTTP request URL. Per-coworker apps can share one endpoint, `https://tahoma.example/slack/events/{app_id}`, and verify with each app's `signing_secret`. It requires public HTTPS ingress (e.g. Cloudflare Tunnel for self-hosters).

### `chat:write.customize` persona fallback

A bot token with `chat:write` plus `chat:write.customize` can set `username` and `icon_url`/`icon_emoji` per `chat.postMessage` ([scope](https://docs.slack.dev/reference/scopes/chat.write.customize.md)). The message still shows as the Tahoma app, with an APP badge and the same bot user. You can't DM or @-mention the persona separately, it isn't in the member list, and per-persona presence or app home isn't possible. Overrides were reported ignored in `chat_stream` in the Python SDK ([bolt-python #1406](https://backiee.wasmer.app/http_github_com/slackapi/bolt-python/issues/1406)). Since April–June 2026 the Java SDK supports authorship args on `chat.startStream` and `assistant.threads.setStatus`, so the API presumably accepts them, but verify. ([changelog recap](https://slack.dev/slack-developer-changelog-recap-april-june-2026/))

### Agents & AI Apps features

- Manifest **`features.agent_view`**: the new agent messaging experience (agent chats in the normal Messages tab, replies in-thread). **New apps must use it.** `assistant_view` will be deprecated. Optional scopes (`bot_optional`) and `mcp_server` manifest fields are new as well. ([recap](https://slack.dev/slack-developer-changelog-recap-april-june-2026/))
- `assistant.threads.setStatus` shows "thinking…" status. Rotating `loading_messages` (up to 10) clear after 2 minutes unless a message is sent. `assistant.threads.setTitle` and suggested prompts are also available. ([setStatus](https://docs.slack.dev/reference/methods/assistant.threads.setStatus))
- Streaming: `chat.startStream` / `chat.appendStream` (≤12k chars of markdown per call) / `chat.stopStream`, added Oct 2025, now with block streaming. ([changelog](https://docs.slack.dev/changelog/2025/10/7/chat-streaming))
- Each app gets one agent entry point, which is a strong reason for **one app per coworker**: each coworker gets its own DM/agent pane.

### Rate limits

- `chat.postMessage` is about 1 msg/s per channel (special tier). `apps.manifest.*` is Tier 1.
- **Since 2025-05-29, non-Marketplace *distributed* apps get `conversations.history`/`replies` at 1 req/min and 15 objects.** Internal, customer-built apps are exempt. Existing installs were cut over 2026-03-03. ([changelog](https://docs.slack.dev/changelog/2025/05/29/rate-limit-changes-for-non-marketplace-apps), [FAQ](https://api.slack.com/changelog/2025-05-terms-rate-limit-update-and-faq)) Self-hosted Tahoma creating apps *in the customer's own workspace* produces internal apps, so it's exempt. A single SaaS-distributed "Tahoma" app installed into many workspaces would be throttled hard. That argues for per-workspace apps.

### Recommended flow (most automatic first)

1. **Bootstrap (one time, human):** install the "Tahoma" control app (the creator agent) from a manifest. Paste one config token plus refresh token into Tahoma, which rotates it every 6 h.
2. **Create coworker (from Slack):** the creator agent calls `apps.manifest.create` with name, description, avatar (set separately; icon upload isn't in the manifest), `agent_view`, bot scopes, and the event request URL `/slack/events/{app_id}`. It stores the credentials.
3. **Install:**
   - (a) *Default:* the creator posts an "Install <Name>" button linking `oauth_authorize_url`, with the `redirect_uri` set to Tahoma' OAuth callback. One click. The callback stores the `xoxb` token and the bot joins requested channels.
   - (b) *Experimental, zero-click:* if the operator provided a Slack CLI token, call `apps.developerInstall`. This also yields an xapp, so Socket Mode works without ingress.
   - (c) *Fallback with no ingress and no clicks allowed:* skip app creation. The coworker speaks through the control app with `chat:write.customize` persona, and routing is by thread ownership or `@tahoma <name> …`.
4. **Talk:** events go to Tahoma, which maps app_id to coworker, enqueues a run, streams the reply with `chat.startStream`, and sets status with `assistant.threads.setStatus`.

Libraries: **Go [slack-go/slack](https://github.com/slack-go/slack)** (5.0k★, BSD-2, v0.32.0 on 2026-10-28) has `manifests.go`, `tokens.go` (rotate), `assistant.go`, chat streaming, and Socket Mode. **Rust [slack-morphism](https://github.com/abdolence/slack-morphism-rust)** (232★, Apache-2, 2.31.1 on 2026-10-21) has `apps.manifest.*`, `chat_stream.rs`, `assistant.rs`, and Socket Mode. It is complete but effectively one maintainer.

---

## Part 4: Rust vs Go

| Need | Go | Rust |
|---|---|---|
| Slack | slack-go: 5.0k★, many contributors, manifests/rotate/assistant/stream | slack-morphism: 232★, ~1 maintainer, feature-complete |
| MCP | **official** [go-sdk](https://github.com/modelcontextprotocol/go-sdk) v1.8.0 (5.3k★, maintained with Google) | **official** [rmcp](https://github.com/modelcontextprotocol/rust-sdk) 3.8.0 (4.1k★, 41M downloads) |
| ACP | [coder/acp-go-sdk](https://github.com/coder/acp-go-sdk) (245★, Coder-maintained) | **reference** [agentclientprotocol/rust-sdk](https://github.com/agentclientprotocol/rust-sdk) (`agent-client-protocol` 3.6.0); the protocol repo itself is Rust |
| Sandboxes | Daytona **official `sdk-go`** ([daytona/clients](https://github.com/daytona/clients)); Modal **official Go** ([libmodal](https://github.com/modal-labs/libmodal)); Docker/moby native client; client-go for k8s; E2B: no official Go (community ports) | E2B/Daytona/Modal: no official Rust SDK (write REST/gRPC clients); `bollard` for Docker, `kube-rs` |
| Postgres / queue | pgx (14k★); River (native, plus SQLite) | sqlx (17.6k★); River-Rust 0.4; apalis 1.0 |
| Durable engines | every engine has a Go SDK | Temporal 1.1, Restate; few others |
| LLM SDKs | official Anthropic and OpenAI Go SDKs | community only |
| Harnesses | Claude Code (TS), opencode (TS/Go); spawned as subprocesses | Codex is Rust (codex-rs); spawned as subprocesses |

Daytona caveat: its main repo was archived June 2026 when core development went private ([daytonaio/daytona](https://github.com/daytonaio/daytona)). The SDKs live on in `daytona/clients`.

**Assessment from first principles.** Tahoma is an I/O orchestrator. It handles Slack events, HTTP/MCP proxying, DB leases, subprocess and sandbox lifecycle, and log streaming. Its hot paths are network-bound, so Rust's main advantages (no GC, zero-cost abstractions) buy nothing measurable here. Both languages are memory-safe for this code, and both produce single static binaries. Rust's stronger type system and `Result` discipline are real benefits. The deciding factor is the ecosystem around Slack, sandboxes, and the SageOx CLI, and there Go has the more mature or official option in each place that matters (slack-go, Daytona/Modal Go SDKs, River). Go also lets Tahoma reuse `ox` packages directly. Rust leads only on ACP (reference SDK). MCP is a tie.

**Recommendation: Go.** In Rust, Tahoma would hand-maintain sandbox API clients, depend on a single-maintainer Slack crate, and couldn't share code with `ox`, all for performance it doesn't need. Go also has faster builds and a lower barrier for contributors and coding agents. If the team still picks Rust, the stack is `tokio` + `axum` + `sqlx` + `rmcp` + `agent-client-protocol` + `slack-morphism` + `bollard`, plus hand-written E2B/Daytona REST clients. Nothing is blocked; it's just more to own.

Go stack: `net/http` + `pgx` (+ `modernc.org/sqlite`) + `modelcontextprotocol/go-sdk` + `coder/acp-go-sdk` + `slack-go/slack` + Docker client + Daytona/Modal SDKs + `robfig/cron/v3`. Write the runs table yourself (Part 2) rather than adding River.
