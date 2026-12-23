# Configuration

Tahoma reads its settings from these environment variables, once, when it starts. `tahoma serve` refuses to start on a value it can't use, and names every such variable in one error: a whole-number setting that isn't one or is below its minimum, a `TAHOMA_DATABASE_URL` or `TAHOMA_MIGRATION_DATABASE_URL` that isn't a valid Postgres URL or connection string, a `TAHOMA_PUBLIC_URL`, `NITRO_ENDPOINT`, `E2B_API_URL`, `DAYTONA_API_URL`, or `TAHOMA_OIDC_ISSUER` that isn't a clean `https://` URL (or `http://` for a loopback host), a `TAHOMA_ALB_ARN` that isn't an application load balancer ARN, a `TAHOMA_AWS_REGION` (or fallback `AWS_REGION` / `AWS_DEFAULT_REGION`) that isn't an AWS region, incomplete OIDC settings (or OIDC without `TAHOMA_ALLOWED_EMAIL_DOMAINS`), a `TAHOMA_DEV_USER` that isn't a plain email or is paired with a non-loopback `TAHOMA_ADDR` or `TAHOMA_PUBLIC_URL`, more than one dashboard sign-in mode (`TAHOMA_ALB_ARN`, OIDC, `TAHOMA_DEV_USER`) set together, an `TAHOMA_AWS_ACCOUNTS` entry that isn't `name=role ARN` or repeats a name, a `TAHOMA_ALERT_CHANNEL` that isn't a channel id, a `TAHOMA_REX_SERVERS` entry that isn't `host`, `host:port` or a Tailscale tag, or a tag without the Tailscale OAuth client, or only part of a group that is set together (the three Pipedream variables, the Tailscale pair, the Google pair). Its startup log has a `features` line that says which optional features the settings turn on.

| Variable | Default | |
|---|---|---|
| `TAHOMA_ADDR` | `127.0.0.1:8080` | listen address |
| `TAHOMA_PUBLIC_URL` | `http://$TAHOMA_ADDR` | how Slack and remote sandboxes reach Tahoma |
| `SLACK_APP_ID`, `SLACK_BOT_TOKEN`, `SLACK_SIGNING_SECRET` | — | Tahoma's own Slack app ([Slack](slack.md)) |
| `SLACK_CONFIG_TOKEN`, `SLACK_CONFIG_REFRESH_TOKEN` | — | an app configuration token pair, so Tahoma can make each coworker a Slack app; read only into a database that holds no pair yet ([Slack](slack.md)) |
| `TAHOMA_DATABASE_URL` | required | Postgres with the pg_trgm extension available (the official images and RDS have it); every Tahoma process sharing it works the same queue. When `TAHOMA_MIGRATION_DATABASE_URL` is unset, startup also migrates with this URL using [lib/pq](https://pkg.go.dev/github.com/lib/pq) (bridging host, database, user, and TLS from Tahoma's connection), migrating the schema `search_path` resolves to (`public` by default) and refusing `require_auth`, `channel_binding=require`, `target_session_attrs`, `min_protocol_version` above `3.0`, `service`, multi-host lists, or private CA/client certs not given in a `postgres://` URL or `PGSSL*` variables ([Database](database.md)) |
| `TAHOMA_MIGRATION_DATABASE_URL` | `TAHOMA_DATABASE_URL` | optional privileged Postgres URL used only during startup to run pgroll migrations and closed immediately once migrations finish, allowing `TAHOMA_DATABASE_URL` to use a least-privilege serving role without superuser, DDL, or event-trigger rights; subject to the same pgroll URL/TLS rules above ([Database](database.md#separating-migration-and-serving-credentials)) |
| `TAHOMA_SCHEDULER` | `postgres` | `postgres` polls the database. `temporal` requires a separate `tahoma temporal-worker` process for all Workflows and Activities on one Task Queue. Choose the [scheduler](temporal.md) on first startup and use the same settings on all replicas. |
| `TAHOMA_POLL_SYSTEM` | `true` with `temporal`, otherwise off | Enables [GitHub Actions watches](temporal.md#background-status-checks) only with `TAHOMA_SCHEDULER=temporal`. Use `drain` to finish or cancel existing watches while refusing new ones. Use `false` to disable polling. Set the same value on the control plane and Worker. |
| `TAHOMA_POLL_READS_PER_MINUTE` | `30` | Positive sustained GitHub read budget per credential per Temporal Worker, with a burst of four. |
| `TAHOMA_TURN_WAIT` | `true` when the Temporal address, namespace and deployment are set, otherwise off | Enables [`wait` and `callback`](tools.md#choosing-when-to-resume) with either scheduler. Requires a separate [`tahoma temporal-worker` process](temporal.md#delayed-activities), Temporal connection settings and a target or pin file. Set the same value on the control plane and Worker. |
| `TAHOMA_TEMPORAL_ADDRESS` | unset | Temporal gRPC address including port. The OSS overlay sets `temporal:7233`. |
| `TAHOMA_TEMPORAL_NAMESPACE` | unset | Temporal namespace. The overlay defaults to `tahoma`. |
| `TAHOMA_TEMPORAL_DEPLOYMENT` | unset | Unique, stable label per installation, 1 to 64 letters, digits, underscores or hyphens. Replicas share it. Choose a fresh label for each new installation. `./setup.sh --temporal` generates one when omitted. |
| `TAHOMA_TEMPORAL_TARGET` | unset | Expected Temporal `cluster-ID/namespace-ID` on every replica. Required for external deployments without a pin file. |
| `TAHOMA_TEMPORAL_TARGET_FILE` | unset | Path to the same identity on disk. The Compose overlay stores it on a dedicated volume. With Temporal scheduling, Tahoma also binds the target in PostgreSQL. When both settings are present they must agree. |
| `TAHOMA_TEMPORAL_CA`, `TAHOMA_TEMPORAL_CERT`, `TAHOMA_TEMPORAL_KEY` | unset | Paths to PEM CA, client certificate and client key. Set all three for mutual TLS. Use plaintext only on a trusted private network. |
| `TEMPORAL_POSTGRES_PASSWORD` | required | Compose overlay only. `./setup.sh --temporal` generates a separate password for Temporal persistence when omitted. |
| `TAHOMA_TEMPORAL_UI_PORT` | `8233` | The local Compose overlay starts the [Temporal UI](temporal.md#temporal-ui) on `127.0.0.1` without sign-in. It sets `TEMPORAL_DISABLE_WRITE_ACTIONS=true` on the UI container. See [shared deployments](temporal.md#shared-deployments) before giving others access. |
| `TAHOMA_DATA` | `./data` | local sandboxes; the generated dev secret key (set `TAHOMA_SECRET_KEY` when running several processes) |
| `TAHOMA_SECRET_KEY` | generated | 64 hex chars: seals every stored secret, service sign-in, session copy, memory file, and OIDC session cookie, so set one, the same for every process, and never change it ([Running in production](deploy.md#running-in-production)). Required by `tahoma temporal-worker`. |
| `TAHOMA_ASKER_KEY` | — | 64 hex chars: the Ed25519 seed that signs `Tahoma-Asker` stamps ([Who asked](tahoma-asker.md)). Unset, no stamps are signed. Set, no sandbox may be `local` |
| `TAHOMA_ASKER_KEY_PREVIOUS` | — | the public key `TAHOMA_ASKER_KEY` had before a rotation, as the key list's `x`: published beside the current key, never used to sign ([Who asked](tahoma-asker.md)) |
| `TAHOMA_DEFAULT_ACP_COMMAND` | — | command when the default harness is `acp`, e.g. `agy acp` or `gemini --acp`. Words are split on whitespace without shell expansion. A coworker's explicit `args` take precedence. |
| `TAHOMA_DEFAULT_HARNESS` / `_SANDBOX` / `_IMAGE` | `claude` / `local` / — | for new coworkers, and the root coworker's (applied when Tahoma starts) |
| `TAHOMA_INSTRUCTIONS` | — | extra lines added to every coworker's `# How you work` instructions block (non-secret: sent to the harness and written to sandbox launch scripts; use [`request_secret`](tools.md) / [Secrets](secrets.md) for credentials) |
| `TAHOMA_ROOT_NAME` | `Tahoma` | the main bot's name in the dashboard, instructions and generated Slack manifest. Restart all replicas with the same name. The internal ID stays `tahoma`, preserving permissions and conversations. For an installed Slack app, update its name and handle in Slack separately. |
| `TAHOMA_ROOT_INSTRUCTIONS` | — | extra lines added to the root `tahoma` coworker's instructions (non-secret, like `TAHOMA_INSTRUCTIONS`) |
| `TAHOMA_SANDBOX_ENV` | — | host env vars copied into every sandbox, e.g. `ANTHROPIC_API_KEY` |
| `TAHOMA_PROXY_KEYS` | — | model keys kept out of sandboxes, of `ANTHROPIC_API_KEY` and `CODEX_API_KEY`: the turn's harness reaches its API through Tahoma, which adds the key. The value comes from the variable of that name, a global secret or the coworker's own ([Secrets](secrets.md#model-keys-tahoma-keeps)) |
| `TAHOMA_ALERT_CHANNEL` | — | the id (C…) of the Slack channel where Tahoma tells of the problems it finds in failed turns ([Problems and alerts](problems.md)); unset, it sends the people whose move each problem is DMs |
| `TAHOMA_MANAGERS` | nobody | Slack user ids allowed to manage coworkers from Slack, or `*` for every member of the workspace (dashboard users always can). When `TAHOMA_LAB_ADMINS` is unset, an email here is read as a `TAHOMA_LAB_ADMINS` entry, with a startup warning to move it |
| `TAHOMA_LAB_ADMINS` | nobody | dashboard sign-in emails, comma-separated, that may change a coworker's lab grant ([Lab jobs](lab-jobs.md)) |
| `TAHOMA_WORKERS` / `TAHOMA_PER_COWORKER` | 4 / 2 | concurrent turns overall / per coworker; each at least 1 |
| `TAHOMA_MAX_APP_TURNS` | `10` | default app-started turns allowed per Slack thread before a person writes again; at least 1 (`max_app_turns` overrides per coworker) |
| `TAHOMA_EVENT_RETENTION` | `30d` | how long `events` rows stay after a turn ends (`30d`, `720h`, etc.); `0` disables pruning. Turn prompts, answers, and costs in `runs` are kept forever |
| `TAHOMA_AUDIT_RETENTION` | off (keep forever) | optional retention for `audit` rows (e.g. `90d`); `create` and `delete` entries are always kept |
| `TAHOMA_AWS_ACCOUNTS` | — | `name=role ARN` pairs, comma-separated: the role Tahoma assumes in each AWS account for coworkers' `aws` grants ([AWS access](aws.md)) |
| `TAHOMA_AWS_REGION` | `AWS_REGION` / `AWS_DEFAULT_REGION` | AWS region for turns' `AWS_REGION`, STS `AssumeRole`, and Nitro EKS tokens; when unset, STS uses the AWS SDK's default chain and turns get no `AWS_REGION` ([AWS access](aws.md)) |
| `TAHOMA_ALB_ARN` | — | the ARN (`arn:aws:elasticloadbalancing:REGION:ACCOUNT:loadbalancer/…`) of the AWS load balancer whose sign-in the dashboard trusts ([The dashboard's sign-in](deploy.md#the-dashboards-sign-in)); mutually exclusive with OIDC and `TAHOMA_DEV_USER` |
| `TAHOMA_OIDC_ISSUER`, `TAHOMA_OIDC_CLIENT_ID`, `TAHOMA_OIDC_CLIENT_SECRET` | — | all three or none: OpenID Connect sign-in for the dashboard ([OpenID Connect (OIDC)](deploy.md#openid-connect-oidc)); callback URL `<TAHOMA_PUBLIC_URL>/auth/callback`; requires `TAHOMA_ALLOWED_EMAIL_DOMAINS`; mutually exclusive with `TAHOMA_ALB_ARN` and `TAHOMA_DEV_USER` |
| `TAHOMA_DEV_USER` | — | local-only dev login email (e.g. `dev@localhost`): signs loopback requests to the dashboard port in as that email with no cookie ([Dev login (local only)](deploy.md#dev-login-local-only)); refuses non-loopback `TAHOMA_ADDR` or `TAHOMA_PUBLIC_URL` unless `TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE=true`; mutually exclusive with `TAHOMA_ALB_ARN` and OIDC |
| `TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE` | `false` | set automatically by `compose.yaml` when `TAHOMA_DEV_USER` is active so Tahoma can bind `0.0.0.0:8080` behind a `127.0.0.1`-published container port and accept private Docker bridge/VM gateway peer IPs (still requires a loopback `TAHOMA_PUBLIC_URL`, loopback `Host` header, and no proxy `Forwarded`/`X-Forwarded-*` headers); refused if `TAHOMA_DEV_USER` is unset |
| `TAHOMA_SCOPE_CONVERSATIONS` | `false` | when `true`, scope Slack dashboard conversations (DMs, private channels, group DMs, and `ask_coworker` descendants) to Slack channel members and DM participants, exempting Slack managers (`TAHOMA_MANAGERS`); requests `users:read.email`, `groups:read`, and `mpim:read` on coworker Slack apps ([Dashboard](dashboard.md)) |
| `TAHOMA_DOCKER_NETWORK` | — | Docker network passed via `--network` when creating `docker` coworker sandboxes ([Docker](sandboxes.md#docker)); `compose.yaml` sets it so sandboxes share Tahoma's Compose network |
| `TAHOMA_DOCKER_MCP_URL` | `http://host.docker.internal:<port>` | `http://` or `https://` base URL (no userinfo, query, or fragment) that `docker` sandboxes use to reach Tahoma's `/mcp` endpoints ([Docker](sandboxes.md#docker)); `compose.yaml` sets `http://tahoma:8080` |
| `TAHOMA_ALLOWED_EMAIL_DOMAINS` | nobody | email domains whose ALB or OIDC sign-ins count, e.g. `example.com` (required for OIDC) |
| `TAHOMA_PRESENCE_TOKENS` | — | sha256 hex hashes of the bearer tokens `GET /api/presence` accepts, comma-separated ([Presence feed](presence.md)); unset, the route is a 404 |
| `TAHOMA_STUDIO_ASSETS_DIR` | `./.context/studio-assets` or `./studio-assets` if present | local directory of 3D Studio assets (`manifest.json`, `.glb` avatars/props, PBR textures, HDRIs) served at `/studio-assets/` ([Studio](dashboard.md)) |
| `TAHOMA_STUDIO_ASSETS_URL` | `/studio-assets` | base URL the 3D Studio (`/studio`) loads its 3D models, textures, and HDRIs from (such as a bucket or CDN URL in production) |
| `E2B_API_KEY`, `DAYTONA_API_KEY` | — | remote sandboxes |
| `E2B_API_URL`, `E2B_DOMAIN`, `DAYTONA_API_URL` | E2B's and Daytona's own | another E2B or Daytona deployment, such as one you host |
| `NITRO_NAMESPACE` | `tahoma` | Kubernetes namespace for Nitro pods, home claims and events. Use a lowercase DNS label (up to 63 characters). |
| `NITRO_STORAGE_CLASS` | `tahoma-home` | StorageClass for new home claims. Use a lowercase DNS subdomain (up to 253 characters). Existing claims keep their class. |
| `NITRO_BASE_IMAGE_NAME` | `tahoma-base` | Nitro `image` alias for 2 vCPU and 4 GiB. An empty coworker `image` also selects this size. |
| `NITRO_LARGE_IMAGE_NAME` | `tahoma-base-large` | Nitro `image` alias for 4 vCPU and 8 GiB. Both aliases run `NITRO_IMAGE`. Use distinct lowercase DNS labels (up to 63 characters). The built-in names always select their original sizes. |
| `NITRO_NODE_POOL` | `NITRO_CLUSTER` | Karpenter node pool for sandbox pods |
| `NITRO_DOMAIN` | hostname of `TAHOMA_PUBLIC_URL` | prefix of the sandbox taint and image annotation. Set this explicitly before changing the public hostname to keep the same keys. |
| `NITRO_ENDPOINT`, `NITRO_CA`, `NITRO_CLUSTER`, `NITRO_IMAGE`, `NITRO_DNS` | — | nitro sandboxes ([Nitro sandboxes](sandboxes.md#nitro)) |
| `TAHOMA_REX_SERVERS` | — | the Rex machines `rex` coworkers may run on, comma-separated: `host` or `host:port`, such as `mac.example.ts.net`, which Tahoma reaches over https, or `tag:<name>`, every tailnet device with that Tailscale tag, which Tahoma reads from Tailscale's API with `TAILSCALE_OAUTH_CLIENT_ID` and `_SECRET`; a `rex` coworker's `image` must be one of them, and `list_machines` lists them ([Machines](sandboxes.md#machines)) |
| `TAHOMA_REX_PROXY` | — | an HTTP proxy, `http://host:port`, that Tahoma reaches Rex servers through, such as a Tailscale sidecar's (`tailscaled --outbound-http-proxy-listen`); nothing else of Tahoma's uses it ([Rex](sandboxes.md#rex)) |
| `GOOGLE_OAUTH_CLIENT_ID`, `GOOGLE_OAUTH_CLIENT_SECRET` | — | Tahoma's Google OAuth client (Web application, Internal consent screen, redirect URI `<TAHOMA_PUBLIC_URL>/oauth/callback`, **Use this client for an AI-powered agent** selected, in a Google Cloud project with the Google Drive API and the Drive MCP API enabled), for `kind: google` connections ([Connections](connections.md)) |
| `OPENAI_API_KEY` | — | voice calls from the dashboard ([Voice calls](dashboard.md#voice-calls)); unset, it has no Call button |
| `TAILSCALE_OAUTH_CLIENT_ID`, `TAILSCALE_OAUTH_CLIENT_SECRET` | — | Tahoma's Tailscale OAuth client, for coworkers on the tailnet ([Tailnet](tailnet.md)) |
| `TAHOMA_TAILNET_PREFIX` | `tahoma` | prefix for [tailnet tags and hostnames](tailnet.md#tags-and-hostnames), independent of `TAHOMA_ROOT_NAME`. Unset or empty uses the default. Use 1–40 lowercase ASCII letters, digits or hyphens, starting with a letter and ending with a letter or digit. |
| `TAHOMA_TAILNET_DM_BOTS` | — | installed Slack bot user ids, comma-separated, whose coworkers may get standing tailnet access in one DM ([Standing access](tailnet.md#standing-access-in-one-private-conversation)) |
| `TAHOMA_CONNECTION_ALLOW` | — | CIDRs, addresses and host suffixes (e.g. `10.20.0.0/16,.ts.net`), comma-separated, that a coworker's `mcp` or `oauth` connection may reach though private ([Where a connection may point](connections.md#where-a-connection-may-point)); unset, none |
| `PIPEDREAM_CLIENT_ID`, `PIPEDREAM_CLIENT_SECRET`, `PIPEDREAM_PROJECT_ID` | — | all three or none: for `kind: pipedream` connections ([Connections](connections.md)) |
| `PIPEDREAM_ENVIRONMENT` | `development` | the Pipedream Connect environment those connections use |
| `SAGEOX_ENDPOINT` | `https://sageox.ai` | the SageOx server Tahoma checks coworkers' `SAGEOX_TOKEN`s with ([SageOx](sageox.md)) |
| `TAHOMA_LOCAL_SAGEOX_LOGIN` | `false` | when `true`, lets `local` and `machine` sandboxes inherit the host user's local SageOx (`ox`) login and daemon instead of isolating `ox` ([SageOx](sageox.md)) |
| `TAHOMA_URL`, `TAHOMA_MACHINE_TOKEN`, `TAHOMA_MACHINE_ROOT` | —, —, `~/tahoma-machine` | for `tahoma machine` on a coworker machine ([Run a coworker on your own machine](sandboxes.md#run-a-coworker-on-your-own-machine)) |

## Coworker settings

A coworker's own settings are in its config, the JSON on its dashboard page's Config tab, and
each is documented with its feature. For example, `"skill_versions": {"triage": 2}`
pins version 2 of the [shared skill](coworkers.md#skill-library) named `triage`.
Omit the setting for a coworker without library skills.

| Setting | Default | |
|---|---|---|
| `call_people` | off | end the coworker's answer in a Slack thread with a line that mentions the people its status card waits on, each once per conversation ([Calling the people a card waits on](slack.md#calling-the-people-a-card-waits-on)) |
| `keep_thread_root` | off | keep a long thread's first message in the history the coworker gets when first mentioned in it ([Thread and message settings](slack.md#thread-and-message-settings)) |
| `no_broadcast_pings` | off | turn `<!here>`, `<!channel>` and `<!everyone>` in the coworker's messages into plain words ([Thread and message settings](slack.md#thread-and-message-settings)) |
| `max_app_turns` | `TAHOMA_MAX_APP_TURNS` | app-started turns allowed per Slack thread before a person writes again ([Thread and message settings](slack.md#thread-and-message-settings)) |
| `daily_usd_alert` | off | DM `TAHOMA_MANAGERS` once per UTC day when UTC daily spend reaches this USD amount ([Spend and thread limits](coworkers.md#spend-and-thread-limits)) |
| `daily_usd_pause` | off | pause the coworker and DM `TAHOMA_MANAGERS` once per UTC day when UTC daily spend reaches this USD amount ([Spend and thread limits](coworkers.md#spend-and-thread-limits)) |
| `daily_tokens_alert` | off | DM `TAHOMA_MANAGERS` once per UTC day when UTC daily total tokens (`tokens_in + tokens_out`) reach this count ([Spend and thread limits](coworkers.md#spend-and-thread-limits)) |
| `daily_tokens_pause` | off | pause the coworker and DM `TAHOMA_MANAGERS` once per UTC day when UTC daily total tokens (`tokens_in + tokens_out`) reach this count ([Spend and thread limits](coworkers.md#spend-and-thread-limits)) |
| `place` | derived | studio zone in the 3D Studio (`loft`, `cafe`, `conservatory`, or `ops`); unset, assigned by group and id ([Dashboard](dashboard.md)) |
| `avatar` | derived | character model key from the studio asset manifest (`engineer`, `designer`, `ops`, `strategist`, …); unset, chosen deterministically ([Dashboard](dashboard.md)) |
