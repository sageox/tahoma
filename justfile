set shell := ["bash", "-euo", "pipefail", "-c"]

just_cmd := quote(just_executable()) + " --justfile " + quote(justfile())

# List available recipes
default:
    @just --list --unsorted

# --- Stack (Docker Compose) ---

# Run local setup (writes .env, builds sandbox image, starts Compose)
[group('stack')]
[positional-arguments]
setup *args:
    ./setup.sh "$@"

# Re-run setup prompts to update existing .env configuration
[group('stack')]
reconfigure:
    ./setup.sh --reconfigure

# Start the local stack with just up (PostgreSQL) or just up --temporal (Temporal)
[group('stack')]
[positional-arguments]
up option="":
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    ensure_curl
    case "$1" in
        "") [ -f .env ] || exec ./setup.sh ;;
        --temporal) [ -f .env ] || exec ./setup.sh --temporal ;;
        *) echo "usage: just up [--temporal]" >&2; exit 2 ;;
    esac
    # The database is bound to the scheduler selected on first startup.
    scheduler="$({{ just_cmd }} _env TAHOMA_SCHEDULER postgres)"
    case "$scheduler" in
        postgres) option="" ;;
        temporal) option="--temporal" ;;
        *) echo "TAHOMA_SCHEDULER must be postgres or temporal" >&2; exit 2 ;;
    esac
    if [ "$1" != "$option" ]; then
        echo "This installation uses $scheduler scheduling. Run 'just up${option:+ $option}'." >&2
        exit 2
    fi
    commit="$({{ just_cmd }} _commit)"
    ver="$({{ just_cmd }} _version)"
    if [ -n "$commit" ]; then
        export TAHOMA_COMMIT="$commit"
    fi
    if [ -n "$ver" ]; then
        export TAHOMA_VERSION="$ver"
    fi
    port="$({{ just_cmd }} _port)"
    sandbox="$({{ just_cmd }} _env TAHOMA_DEFAULT_SANDBOX docker)"
    img="$({{ just_cmd }} _env TAHOMA_DEFAULT_IMAGE tahoma-base:latest)"
    pub_url="$({{ just_cmd }} _env TAHOMA_PUBLIC_URL)"
    oidc_issuer="$({{ just_cmd }} _env TAHOMA_OIDC_ISSUER)"
    rm -f .oidc.env
    {{ just_cmd }} _ensure-sandbox-image "$sandbox" "$img"
    docker compose up -d --build --remove-orphans
    {{ just_cmd }} _wait-healthz "$port"
    {{ just_cmd }} _show-startup-log
    ./scripts/docker-sandboxes.sh record
    ./scripts/temporal-ready.sh
    ./scripts/dev-machine.sh start
    dash_url="http://127.0.0.1:${port}"
    if [ -n "$oidc_issuer" ] && [ -n "$pub_url" ]; then
        dash_url="$pub_url"
    fi
    healthz="$(curl -fsS --max-time 2 "http://127.0.0.1:${port}/healthz" | LC_ALL=C tr -cd ' -~')"
    echo "Tahoma is ready!"
    printf '  Dashboard: %s\n' "$dash_url"
    printf '  Healthz:   %s\n' "$healthz"

# Start the optional Temporal OSS stack and wait for namespace setup
[group('stack')]
temporal-up:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    services="$(docker compose config --services)"
    grep -qx temporal <<<"$services" || { echo "Configure COMPOSE_FILE as in docs/temporal.md" >&2; exit 1; }
    docker compose run --rm -T temporal-namespace
    workers=(temporal-worker)
    if grep -qx dream-worker <<<"$services"; then
        workers+=(dream-worker)
    fi
    docker compose up -d --build temporal-ui "${workers[@]}"
    docker compose run --rm --no-deps --entrypoint temporal temporal-namespace operator namespace describe

# Stop only the optional Temporal services. Keep both databases and their volume.
[group('stack')]
temporal-down:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    docker compose --profile dreams stop dream-worker temporal-worker temporal-ui temporal-namespace temporal temporal-schema temporal-db

# Verify Workflow commands, a timer and a delivery receipt
[group('stack')]
temporal-smoke:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    docker compose exec -T tahoma /usr/local/bin/tahoma-entrypoint.sh scheduler smoke

# Start the local Compose stack with an ephemeral CNCF Dex OIDC test provider (compose.oidc.yaml)
[group('stack')]
oidc-up:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    ensure_curl
    ./scripts/dev-machine.sh stop
    if [ ! -f .env ]; then
        echo "Bootstrapping .env in local script mode (run 'just reconfigure' later for model API keys and Docker sandboxes)..."
        TAHOMA_SETUP_NONINTERACTIVE=1 \
        TAHOMA_DEFAULT_HARNESS=script \
        TAHOMA_DEFAULT_SANDBOX=local \
        TAHOMA_SKIP_SANDBOX_IMAGE=1 \
        TAHOMA_SETUP_NO_START=1 \
            ./setup.sh
    fi
    commit="$({{ just_cmd }} _commit)"
    ver="$({{ just_cmd }} _version)"
    if [ -n "$commit" ]; then
        export TAHOMA_COMMIT="$commit"
    fi
    if [ -n "$ver" ]; then
        export TAHOMA_VERSION="$ver"
    fi
    port="$({{ just_cmd }} _port)"
    oidc_port="${TAHOMA_OIDC_DEV_PORT:-5556}"
    {{ just_cmd }} _validate-port "$oidc_port"
    oidc_domains="${TAHOMA_OIDC_DEV_DOMAINS:-example.com}"
    sandbox="$({{ just_cmd }} _env TAHOMA_DEFAULT_SANDBOX docker)"
    img="$({{ just_cmd }} _env TAHOMA_DEFAULT_IMAGE tahoma-base:latest)"
    {{ just_cmd }} _ensure-sandbox-image "$sandbox" "$img"
    pub_url="${TAHOMA_OIDC_DEV_PUBLIC_URL:-}"
    if [ -z "$pub_url" ]; then
        env_pub="$({{ just_cmd }} _env TAHOMA_PUBLIC_URL)"
        if printf '%s' "$env_pub" | grep -Eq '^http://(localhost|127\.0\.0\.1|\[::1\])(:[0-9]+)?$'; then
            pub_url="$env_pub"
        else
            pub_url="http://127.0.0.1:${port}"
        fi
    fi
    if [ -z "${TAHOMA_OIDC_DEV_SECRET:-}" ]; then
        if command -v openssl >/dev/null 2>&1; then
            TAHOMA_OIDC_DEV_SECRET="$(openssl rand -hex 32)"
        else
            TAHOMA_OIDC_DEV_SECRET="$(od -An -tx1 -N 32 /dev/urandom | tr -d ' \n')"
        fi
    fi
    oidc_pw=""
    if [ -z "${TAHOMA_OIDC_DEV_PASSWORD_HASH:-}" ]; then
        if command -v openssl >/dev/null 2>&1; then
            oidc_pw="$(openssl rand -hex 12)"
        else
            oidc_pw="$(od -An -tx1 -N 12 /dev/urandom | tr -d ' \n')"
        fi
        TAHOMA_OIDC_DEV_PASSWORD_HASH="$(printf '%s\n' "$oidc_pw" | {{ just_cmd }} _bcrypt-hash)"
    fi
    for kv in \
        "TAHOMA_OIDC_DEV_PORT:$oidc_port" \
        "TAHOMA_OIDC_DEV_PUBLIC_URL:$pub_url" \
        "TAHOMA_OIDC_DEV_SECRET:$TAHOMA_OIDC_DEV_SECRET" \
        "TAHOMA_OIDC_DEV_PASSWORD_HASH:$TAHOMA_OIDC_DEV_PASSWORD_HASH" \
        "TAHOMA_OIDC_DEV_DOMAINS:$oidc_domains"; do
        k="${kv%%:*}"
        v="${kv#*:}"
        case "$v" in
            *"'"*|*$'\n'*|*$'\r'*)
                echo "error: ${k} must not contain single quotes or newlines" >&2
                exit 1
                ;;
        esac
    done
    oidc_tmp="$(mktemp .oidc.env.tmp.XXXXXX)"
    chmod 600 "$oidc_tmp"
    {
        printf '# Generated by just oidc-up (mode 600). Removed by just up/down/reset.\n'
        printf "TAHOMA_OIDC_DEV_PORT='%s'\n" "$oidc_port"
        printf "TAHOMA_OIDC_DEV_PUBLIC_URL='%s'\n" "$pub_url"
        printf "TAHOMA_OIDC_DEV_SECRET='%s'\n" "$TAHOMA_OIDC_DEV_SECRET"
        printf "TAHOMA_OIDC_DEV_PASSWORD_HASH='%s'\n" "$TAHOMA_OIDC_DEV_PASSWORD_HASH"
        printf "TAHOMA_OIDC_DEV_DOMAINS='%s'\n" "$oidc_domains"
    } > "$oidc_tmp"
    mv -f "$oidc_tmp" .oidc.env
    chmod 600 .oidc.env
    export TAHOMA_OIDC_DEV_PORT="$oidc_port"
    export TAHOMA_OIDC_DEV_PUBLIC_URL="$pub_url"
    export TAHOMA_OIDC_DEV_SECRET
    export TAHOMA_OIDC_DEV_PASSWORD_HASH
    export TAHOMA_OIDC_DEV_DOMAINS="$oidc_domains"
    export COMPOSE_FILE="${COMPOSE_FILE:-compose.yaml:compose.oidc.yaml}"
    docker compose up -d --build --remove-orphans
    {{ just_cmd }} _wait-healthz "$port"
    {{ just_cmd }} _show-startup-log
    ./scripts/docker-sandboxes.sh record
    {{ just_cmd }} _wait-oidc "$oidc_port"
    healthz="$(curl -fsS --max-time 2 "http://127.0.0.1:${port}/healthz" | LC_ALL=C tr -cd ' -~')"
    echo "tahoma + local OIDC (Dex) are ready!"
    printf '  Dashboard:        %s\n' "$pub_url"
    printf '  OIDC issuer:      http://127.0.0.1:%s/dex\n' "$oidc_port"
    printf '  Allowed login:    dev@example.com\n'
    printf '  Blocked domain:   outsider@other.test\n'
    if [ -n "$oidc_pw" ]; then
        printf '  Password (run):   %s\n' "$oidc_pw"
    else
        echo "  Password:         (from TAHOMA_OIDC_DEV_PASSWORD_HASH)"
    fi
    printf '  Healthz:          %s\n' "$healthz"
    echo "  Stop with:        just down"

# Stop and remove Compose containers, Docker coworker sandboxes, and networks (keeps volumes and .env)
[group('stack')]
down:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    ./scripts/dev-machine.sh stop
    {{ just_cmd }} _compose-tahoma stop
    ./scripts/docker-sandboxes.sh
    docker compose down --remove-orphans
    rm -f .oidc.env

# Rebuild and recreate tahoma (and local OIDC if active) and wait for readiness
[group('stack')]
restart:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    ensure_curl
    port="$({{ just_cmd }} _port)"
    commit="$({{ just_cmd }} _commit)"
    ver="$({{ just_cmd }} _version)"
    if [ -n "$commit" ]; then
        export TAHOMA_COMMIT="$commit"
    fi
    if [ -n "$ver" ]; then
        export TAHOMA_VERSION="$ver"
    fi
    if [ -f .oidc.env ]; then
        oidc_port="$({{ just_cmd }} _oidc-env TAHOMA_OIDC_DEV_PORT 5556)"
        {{ just_cmd }} _validate-port "$oidc_port"
        oidc_sec="$({{ just_cmd }} _oidc-env TAHOMA_OIDC_DEV_SECRET)"
        oidc_hash="$({{ just_cmd }} _oidc-env TAHOMA_OIDC_DEV_PASSWORD_HASH)"
        if [ -z "$oidc_sec" ] || [ -z "$oidc_hash" ]; then
            echo "error: .oidc.env is incomplete; run 'just oidc-up' to refresh the local OIDC overlay or 'just down' first" >&2
            exit 1
        fi
        {{ just_cmd }} _with-oidc-env {{ just_cmd }} _compose-tahoma up -d --build --force-recreate oidc
        {{ just_cmd }} _wait-healthz "$port"
        {{ just_cmd }} _show-startup-log
        ./scripts/docker-sandboxes.sh record
        {{ just_cmd }} _wait-oidc "$oidc_port"
        healthz="$(curl -fsS --max-time 2 "http://127.0.0.1:${port}/healthz" | LC_ALL=C tr -cd ' -~')"
        printf 'Tahoma restarted! Healthz: %s\n' "$healthz"
        exit 0
    fi
    if docker compose ps --status running --services 2>/dev/null | grep -qx oidc; then
        echo "error: local OIDC service (oidc) is running without .oidc.env; run 'just oidc-up' to restart with OIDC or 'just down' first" >&2
        exit 1
    fi
    {{ just_cmd }} _compose-tahoma up -d --build --force-recreate
    {{ just_cmd }} _wait-healthz "$port"
    {{ just_cmd }} _show-startup-log
    ./scripts/docker-sandboxes.sh record
    ./scripts/dev-machine.sh restart
    healthz="$(curl -fsS --max-time 2 "http://127.0.0.1:${port}/healthz" | LC_ALL=C tr -cd ' -~')"
    printf 'Tahoma restarted! Healthz: %s\n' "$healthz"

# Stop Compose, remove Docker coworker sandboxes, and wipe local Postgres, /data, and sandbox home volumes (keeps .env)
[group('stack')]
reset:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    ./scripts/dev-machine.sh stop
    {{ just_cmd }} _compose-tahoma stop
    ./scripts/docker-sandboxes.sh --volumes
    docker compose down -v --remove-orphans
    rm -f .oidc.env

# Show Compose service status and probe /healthz
[group('stack')]
status:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    ensure_curl
    {{ just_cmd }} _with-oidc-env docker compose ps
    port="$({{ just_cmd }} _port)"
    url="http://127.0.0.1:${port}/healthz"
    if [ -z "$({{ just_cmd }} _with-oidc-env docker compose ps --status running -q tahoma 2>/dev/null || true)" ]; then
        printf 'healthz (%s): not running\n' "$url"
    elif body="$(curl -fsS --max-time 2 "$url" 2>/dev/null | LC_ALL=C tr -cd ' -~')"; then
        printf 'healthz (%s): %s\n' "$url" "$body"
    else
        printf 'healthz (%s): unreachable\n' "$url"
    fi

alias ps := status

# Follow logs from all Compose services or one named service
[group('stack')]
[positional-arguments]
logs service="":
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    if [ -n "${1:-}" ]; then
        exec {{ just_cmd }} _with-oidc-env docker compose logs -f "$1"
    else
        exec {{ just_cmd }} _with-oidc-env docker compose logs -f
    fi

# Open a psql shell (or run psql arguments) against Compose Postgres
[group('stack')]
[positional-arguments]
psql *args:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    if [ -t 0 ] && [ -t 1 ]; then
        exec docker compose exec postgres psql -U postgres -d tahoma "$@"
    else
        exec docker compose exec -T postgres psql -U postgres -d tahoma "$@"
    fi

# Ensure local prerequisites (Docker, Go, Node 22+) are available, installing missing toolchains
[group('stack')]
deps:
    ./scripts/ensure-deps.sh docker go node

# Check local prerequisites, .env config, sandbox image, and live stack health
[group('stack')]
doctor:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    _deps_activate_docker_paths
    ok=0
    check() {
        local label="$1" status="$2" detail="$3"
        printf '  %-18s %-8s %s\n' "$label" "$status" "$detail"
        if [ "$status" = "MISSING" ]; then ok=1; fi
    }
    echo "Tahoma local doctor:"
    if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
        if docker compose version >/dev/null 2>&1; then
            check "Docker" "OK" "$(docker --version | head -n1)"
        else
            check "Docker" "MISSING" "docker compose v2 plugin is required"
        fi
    else
        check "Docker" "MISSING" "Docker daemon not running or CLI missing ('just up' can start or install Docker on macOS)"
    fi
    if _deps_go_ok; then
        check "Go" "OK" "$(go version)"
    elif _deps_go_bin_ok "$(_deps_managed_go_dir)/bin"; then
        check "Go" "OK" "$(GOROOT= "$(_deps_managed_go_dir)/bin/go" version) (managed in $(_deps_managed_go_dir))"
    elif _deps_activate_mise_tool go 0; then
        check "Go" "OK" "$(go version) (via mise)"
    elif command -v go >/dev/null 2>&1; then
        check "Go" "WARN" "$(go version) (Go ${TAHOMA_GO_VERSION}+ needed; 'just up' or 'just deps' will install it)"
    else
        check "Go" "INFO" "not installed locally ('just up' or 'just deps' will install Go ${TAHOMA_GO_VERSION})"
    fi
    if _deps_node_ok; then
        check "Node" "OK" "$(node -v)"
    elif _deps_node_bin_ok "$(_deps_managed_node_dir)/bin"; then
        check "Node" "OK" "$("$(_deps_managed_node_dir)/bin/node" -v) (managed in $(_deps_managed_node_dir))"
    elif _deps_activate_mise_tool node 0; then
        check "Node" "OK" "$(node -v) (via mise)"
    elif command -v node >/dev/null 2>&1; then
        check "Node" "WARN" "$(node -v) (Node ${TAHOMA_NODE_MIN_VERSION}+ needed; 'just up' or 'just deps' will install v${TAHOMA_NODE_VERSION})"
    else
        check "Node" "INFO" "not installed locally ('just up' or 'just deps' will install Node v${TAHOMA_NODE_VERSION})"
    fi
    check "just" "OK" "$(just --version)"
    if [ -f .env ]; then
        port="$({{ just_cmd }} _port 2>/dev/null || echo 8080)"
        harness="$({{ just_cmd }} _env TAHOMA_DEFAULT_HARNESS)"
        sandbox="$({{ just_cmd }} _env TAHOMA_DEFAULT_SANDBOX docker)"
        img="$({{ just_cmd }} _env TAHOMA_DEFAULT_IMAGE tahoma-base:latest)"
        issuer="$({{ just_cmd }} _env TAHOMA_OIDC_ISSUER)"
        devu="$({{ just_cmd }} _env TAHOMA_DEV_USER)"
        alb="$({{ just_cmd }} _env TAHOMA_ALB_ARN)"
        mode="disabled"
        [ -n "$alb" ] && mode="ALB"
        [ -n "$issuer" ] && mode="OIDC (${issuer})"
        [ -n "$devu" ] && mode="dev (${devu})"
        if [ -f .oidc.env ]; then
            mode="OIDC (local Dex overlay; .env=${mode})"
        elif command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1 && docker compose ps --status running --services 2>/dev/null | grep -qx oidc; then
            mode="OIDC (local Dex overlay running without .oidc.env; run 'just oidc-up')"
        fi
        check ".env" "OK" "port=${port} harness=${harness:-unset} sandbox=${sandbox} auth=${mode}"
        if [ "$sandbox" = "docker" ]; then
            if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
                if docker image inspect "$img" >/dev/null 2>&1; then
                    check "Sandbox image" "OK" "$img present"
                else
                    check "Sandbox image" "INFO" "$img not built yet ('just up' / 'just sandbox-image' will build it)"
                fi
            fi
        elif [ "$sandbox" = "machine" ]; then
            if [ -s data/dev-machine/name ] && [ "$(cat data/dev-machine/name)" = "$img" ]; then
                mpid=""
                if [ -f data/dev-machine/pid ]; then
                    read -r mpid _ <data/dev-machine/pid || true
                fi
                if [[ "$mpid" =~ ^[1-9][0-9]*$ ]] && [ "$(ps -ww -p "$mpid" -o command= 2>/dev/null || true)" = "$PWD/data/dev-machine/tahoma machine" ]; then
                    check "Local machine" "OK" "${img} running (PID ${mpid})"
                else
                    check "Local machine" "INFO" "${img} paired (not running; start with 'just up')"
                fi
            elif [[ "$img" =~ ^dev-[0-9a-f]{16}$ ]]; then
                check "Local machine" "WARN" "${img} is not paired with this checkout (missing data/dev-machine/name; run 'just reconfigure')"
            else
                check "Local machine" "INFO" "external machine '${img}'"
            fi
        fi
        if { [ "$sandbox" = "machine" ] || [ "$sandbox" = "local" ]; } && { [ "$harness" = "claude" ] || [ "$harness" = "codex" ]; }; then
            adapter=claude-agent-acp
            [ "$harness" = claude ] || adapter=codex-acp
            pkg="@agentclientprotocol/${adapter}"
            ver=""
            if [ -f images/e2b/tools/package.json ]; then
                ver="$(sed -nE "s|.*\"${pkg}\"[[:space:]]*:[[:space:]]*\"([^\"]+)\".*|\1|p" images/e2b/tools/package.json | head -n1)"
            fi
            spec="${pkg}${ver:+@$ver}"
            if [ "$sandbox" = "machine" ]; then
                if [ -s data/dev-machine/name ] && [ "$(cat data/dev-machine/name)" = "$img" ]; then
                    if command -v "$adapter" >/dev/null 2>&1; then
                        check "ACP adapter" "OK" "${adapter} ($(command -v "$adapter"))"
                    elif [ -x "data/dev-machine/${harness}/node_modules/.bin/${adapter}" ]; then
                        if [ ! -f images/e2b/tools/package-lock.json ] || cmp -s images/e2b/tools/package-lock.json "data/dev-machine/${harness}/package-lock.json"; then
                            check "ACP adapter" "OK" "${adapter} (data/dev-machine/${harness})"
                        else
                            check "ACP adapter" "WARN" "${adapter} in data/dev-machine/${harness} is out of date with images/e2b/tools/package-lock.json (run './setup.sh' or 'just up')"
                        fi
                    else
                        check "ACP adapter" "WARN" "${adapter} not installed yet (run './setup.sh', 'just up', or 'npm i -g ${spec}')"
                    fi
                elif [[ "$img" =~ ^dev-[0-9a-f]{16}$ ]]; then
                    if command -v "$adapter" >/dev/null 2>&1; then
                        check "ACP adapter" "OK" "${adapter} ($(command -v "$adapter"))"
                    else
                        check "ACP adapter" "WARN" "${adapter} not installed yet (pair with 'just reconfigure' or run 'npm i -g ${spec}')"
                    fi
                else
                    check "ACP adapter" "INFO" "install ${adapter} on machine '${img}' (npm i -g ${spec})"
                fi
            elif command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1 && [ -n "$(docker compose ps --status running -q tahoma 2>/dev/null || true)" ]; then
                check "ACP adapter" "WARN" "sandbox=local under Compose runs inside the tahoma container (no ${adapter}); use 'docker' or a paired local 'machine' sandbox, or native './tahoma serve'"
            elif command -v "$adapter" >/dev/null 2>&1; then
                check "ACP adapter" "OK" "${adapter} ($(command -v "$adapter")) (for native './tahoma serve')"
            else
                check "ACP adapter" "MISSING" "${adapter} not installed on PATH for native './tahoma serve' (run './setup.sh --no-start' or 'npm i -g ${spec}')"
            fi
        fi
        if command -v curl >/dev/null 2>&1 && hz="$(curl -fsS --max-time 2 "http://127.0.0.1:${port}/healthz" 2>/dev/null | LC_ALL=C tr -cd ' -~')"; then
            check "Healthz" "OK" "http://127.0.0.1:${port}/healthz -> ${hz}"
        else
            check "Healthz" "INFO" "not running on 127.0.0.1:${port} (start with 'just up' or 'just oidc-up')"
        fi
    else
        check ".env" "INFO" "not present yet (run './setup.sh', 'just up', or 'just oidc-up')"
    fi
    exit "$ok"

# Open the local dashboard URL in a browser
[group('stack')]
open:
    #!/usr/bin/env bash
    set -euo pipefail
    port="$({{ just_cmd }} _port)"
    pub_url="$({{ just_cmd }} _env TAHOMA_PUBLIC_URL)"
    oidc_issuer="$({{ just_cmd }} _env TAHOMA_OIDC_ISSUER)"
    oidc_active=0
    [ -n "$oidc_issuer" ] && oidc_active=1
    if [ -f .oidc.env ]; then
        oidc_pub="$({{ just_cmd }} _oidc-env TAHOMA_OIDC_DEV_PUBLIC_URL)"
        if [ -n "$oidc_pub" ]; then
            pub_url="$oidc_pub"
        fi
        oidc_active=1
    fi
    dash_url="http://127.0.0.1:${port}"
    if [ "$oidc_active" = "1" ] && [ -n "$pub_url" ]; then
        case "$pub_url" in
            *[[:space:]\?#]*|*://*@*|https://|https:///*)
                echo "error: invalid TAHOMA_PUBLIC_URL (must be clean https:// or loopback http:// without credentials, query, or fragment)" >&2
                exit 1
                ;;
            https://*)
                dash_url="$pub_url"
                ;;
            http://127.0.0.1|http://127.0.0.1:*|http://127.0.0.1/*|http://localhost|http://localhost:*|http://localhost/*|"http://[::1]"|"http://[::1]:"*|"http://[::1]/"*)
                dash_url="$pub_url"
                ;;
            *)
                echo "error: TAHOMA_PUBLIC_URL must use https:// or loopback http:// (got: $pub_url)" >&2
                exit 1
                ;;
        esac
    fi
    if command -v open >/dev/null 2>&1; then
        open "$dash_url"
    elif command -v xdg-open >/dev/null 2>&1; then
        xdg-open "$dash_url"
    else
        echo "Dashboard URL: ${dash_url}"
    fi

# --- Local Development ---

# Build the local tahoma binary with the current git commit and tag embedded
[group('dev')]
build:
    #!/usr/bin/env bash
    set -euo pipefail
    commit="$({{ just_cmd }} _commit)"
    ver="$({{ just_cmd }} _version)"
    ldflags="-X github.com/sageox/tahoma/internal/tahoma.commit=${commit:-dev}"
    if [ -n "$ver" ]; then
        ldflags="${ldflags} -X github.com/sageox/tahoma/internal/tahoma.version=${ver}"
    fi
    go build -ldflags="$ldflags" -o tahoma ./cmd/tahoma

# Build the TypeScript dashboard and 3D Studio frontends into internal/tahoma/web
[group('dev')]
web-build:
    cd web && npm run build

# Run the TypeScript dashboard dev server with hot reload (proxies /api to 127.0.0.1:8080)
[group('dev')]
web-dev:
    cd web && npm run dev:dashboard

# Build the TypeScript dashboard and 3D Studio frontends into internal/tahoma/web
[group('dev')]
studio-build:
    cd web && npm run build

# Run the 3D Studio frontend dev server with hot reload (proxies /api to 127.0.0.1:8080)
[group('dev')]
studio-dev:
    cd web && npm run dev

# Download CC0 Poly Haven PBR textures, HDRI, and props into .context/studio-assets
[group('dev')]
studio-assets:
    node scripts/studio/fetch-polyhaven.mjs

# Build and run ./tahoma serve from an isolated temp directory (so Docker sandboxes never mount the repo checkout)
[group('dev')]
serve: build
    #!/usr/bin/env bash
    set -euo pipefail
    serve_dir="$(mktemp -d)"
    trap 'rm -rf "$serve_dir"' EXIT
    chmod 755 "$serve_dir"
    cp tahoma "$serve_dir/tahoma"
    chmod 755 "$serve_dir/tahoma"
    "$serve_dir/tahoma" serve

# Start or unpause a standalone Postgres 17 container on 127.0.0.1:5432 for non-Compose dev
[group('dev')]
pg:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    status="$(docker inspect --format '{{{{.State.Status}}' tahoma-pg 2>/dev/null || true)"
    if [ -z "$status" ]; then
        if command -v openssl >/dev/null 2>&1; then
            pw="$(openssl rand -hex 16)"
        else
            pw="$(od -An -tx1 -N 16 /dev/urandom | tr -d ' \n')"
        fi
        POSTGRES_PASSWORD="$pw" docker run -d --name tahoma-pg \
            --label tahoma.pg.managed=1 \
            -p 127.0.0.1:5432:5432 \
            -e POSTGRES_PASSWORD \
            -e POSTGRES_HOST_AUTH_METHOD=scram-sha-256 \
            -e POSTGRES_INITDB_ARGS=--auth=scram-sha-256 \
            -e POSTGRES_DB=tahoma \
            postgres:17@sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9 >/dev/null
        pw_checked="$pw"
    else
        pw_checked="$({{ just_cmd }} _pg-verify)"
        case "$status" in
            running)
                echo "tahoma-pg is already running."
                ;;
            paused)
                docker unpause tahoma-pg >/dev/null
                ;;
            exited|created)
                docker start tahoma-pg >/dev/null
                ;;
            *)
                echo "error: tahoma-pg is in unexpected state: ${status}" >&2
                exit 1
                ;;
        esac
    fi
    i=0
    while [ "$i" -lt 30 ]; do
        if docker exec tahoma-pg pg_isready -U postgres -d tahoma >/dev/null 2>&1; then
            printf '%s\n' "$pw_checked" | {{ just_cmd }} _pg-verify-hba
            echo 'Postgres ready at 127.0.0.1:5432 (database: tahoma). Run: export TAHOMA_DATABASE_URL="$(just pg-url)"'
            exit 0
        fi
        sleep 1
        i=$((i + 1))
    done
    echo "error: tahoma-pg did not become ready within 30s" >&2
    exit 1

# Print TAHOMA_DATABASE_URL for a running standalone tahoma-pg container
[group('dev')]
pg-url:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    pw="$({{ just_cmd }} _pg-verify)"
    state="$(docker inspect --format '{{{{.State.Status}}' tahoma-pg)"
    if [ "$state" != "running" ]; then
        echo "error: tahoma-pg is not running (status: ${state}); run 'just pg' first" >&2
        exit 1
    fi
    live_ports="$(docker port tahoma-pg 5432/tcp || true)"
    if [ -z "$live_ports" ]; then
        echo "error: tahoma-pg has no live 5432/tcp port mapping" >&2
        exit 1
    fi
    host_addr=""
    while IFS= read -r mapping; do
        [ -n "$mapping" ] || continue
        case "$mapping" in
            127.0.0.1:5432) host_addr="127.0.0.1" ;;
            "[::1]:5432") [ -n "$host_addr" ] || host_addr="[::1]" ;;
            *)
                echo "error: unexpected live 5432/tcp mapping on tahoma-pg: ${mapping}" >&2
                exit 1
                ;;
        esac
    done <<< "$live_ports"
    if [ -z "$host_addr" ]; then
        echo "error: tahoma-pg is not listening on loopback port 5432" >&2
        exit 1
    fi
    printf '%s\n' "$pw" | {{ just_cmd }} _pg-verify-hba
    printf 'postgres://postgres:%s@%s:5432/tahoma?sslmode=disable\n' "$pw" "$host_addr"

# Start a Cloudflare quick tunnel to local tahoma
[group('dev')]
[positional-arguments]
tunnel port="":
    #!/usr/bin/env bash
    set -euo pipefail
    command -v cloudflared >/dev/null 2>&1 || { echo "error: missing required command: cloudflared" >&2; exit 1; }
    port="${1:-}"
    if [ -n "$port" ]; then
        {{ just_cmd }} _validate-port "$port"
    else
        port="$({{ just_cmd }} _port)"
    fi
    target="http://127.0.0.1:${port}"
    echo "Opening Cloudflare quick tunnel to ${target}..."
    exec cloudflared tunnel --url "$target"

# Print the root Slack app manifest JSON (from running Compose container or go run)
[group('dev')]
manifest:
    #!/usr/bin/env bash
    set -euo pipefail
    if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1 && [ -n "$(docker compose ps --status running -q tahoma 2>/dev/null || true)" ]; then
        exec docker compose exec -T tahoma /usr/local/libexec/tahoma/tahoma slack-manifest
    fi
    pub_url="$({{ just_cmd }} _env TAHOMA_PUBLIC_URL)"
    if [ -n "$pub_url" ]; then
        export TAHOMA_PUBLIC_URL="$pub_url"
    fi
    exec go run ./cmd/tahoma slack-manifest

# Run a tahoma CLI subcommand via go run
[group('dev')]
[positional-arguments]
cli *args:
    go run ./cmd/tahoma "$@"

# --- Container Images ---

# Build the local Docker coworker sandbox image from images/e2b/build.mjs
[group('images')]
[positional-arguments]
sandbox-image tag="tahoma-base:latest":
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker_buildx
    ensure_go
    TAHOMA_NODE_MIN_VERSION="$TAHOMA_IMAGE_NODE_MIN_VERSION" ensure_node
    img_dir="$(mktemp -d)"
    trap 'rm -rf "$img_dir"' EXIT
    (cd images/e2b && npm ci && node build.mjs --dockerfile "$img_dir")
    docker buildx build --load --platform linux/amd64 -t "$1" "$img_dir"

# Build the production Dockerfile control-plane image with COMMIT and VERSION build args
[group('images')]
[positional-arguments]
docker-build tag="tahoma:local":
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    commit="$({{ just_cmd }} _commit)"
    ver="$({{ just_cmd }} _version)"
    docker build -f Dockerfile --build-arg "COMMIT=${commit:-dev}" --build-arg "VERSION=${ver}" -t "$1" .

# --- Testing & Verification ---

# Format all Go source files with gofmt
[group('test')]
fmt:
    gofmt -w .

# Fail if any Go source files are not gofmt-formatted
[group('test')]
fmt-check:
    #!/usr/bin/env bash
    set -euo pipefail
    out="$(gofmt -l .)"
    if [ -n "$out" ]; then
        printf 'Unformatted Go files:\n%s\n' "$out" >&2
        exit 1
    fi

# Run go vet across all packages and build-tagged test harnesses
[group('test')]
vet:
    go vet ./...
    go vet -tags bdd ./internal/tahoma
    go vet -tags eval ./internal/tahoma
    go vet -tags agui ./internal/tahoma

# Run Go tests with -race (full suite by default, or pass go test flags/packages)
[group('test')]
[positional-arguments]
test *args:
    #!/usr/bin/env bash
    set -euo pipefail
    if [ "$#" -eq 0 ]; then
        exec go test -race -count=1 -timeout 20m ./...
    else
        exec go test -race -count=1 "$@"
    fi

# Run matching tests in ./internal/tahoma/ with -v -race
[group('test')]
[positional-arguments]
test-run pattern:
    go test -v -race -count=1 -run "$1" ./internal/tahoma/

# Run pgroll migration and baseline tests
[group('test')]
test-migrations:
    go test -count=1 -run 'TestMigration|TestBaseline' ./internal/tahoma/

# Run Node.js tests for CI helper scripts
[group('test')]
test-scripts:
    node --test scripts/ci/*.test.mjs acceptance/scripts/docker-shuru.test.mjs

# Run Go fuzzers and dashboard markdown property tests (no Docker required)
[group('test')]
[positional-arguments]
fuzz fuzztime="3s":
    #!/usr/bin/env bash
    set -euo pipefail
    fuzztime="${1:-3s}"
    echo "=== fuzz ./internal/harness FuzzParsers (${fuzztime}) ==="
    go test -fuzz='^FuzzParsers$' -fuzztime="${fuzztime}" -run='^$' ./internal/harness
    for target in FuzzScannerMaskText FuzzMaskStoredGzip FuzzRedactAuditConfigJSON; do
        echo "=== fuzz ./internal/tahoma ${target} (${fuzztime}) ==="
        go test -fuzz="^${target}$" -fuzztime="${fuzztime}" -run='^$' ./internal/tahoma
    done
    echo "=== property markdown_test.mjs ==="
    node --test internal/tahoma/testdata/markdown_test.mjs

# Run the seeded state-machine chaos harness with -race
[group('test')]
[positional-arguments]
chaos seed="" steps="60":
    #!/usr/bin/env bash
    set -euo pipefail
    if [ -n "${1:-}" ]; then
        export TAHOMA_CHAOS_SEED="$1"
    fi
    export TAHOMA_CHAOS_STEPS="${2:-60}"
    exec go test -race -count=1 -v -run '^TestTahomaChaos$' ./internal/tahoma

# Run instruction evals (offline smoke + grader checks always; live LLM runs when an API key is set)
[group('test')]
[positional-arguments]
eval *args:
    #!/usr/bin/env bash
    set -euo pipefail
    has_run=0
    for a in ${@+"$@"}; do
        case "$a" in
            -run|-run=*) has_run=1 ;;
        esac
    done
    if [ "$has_run" -eq 0 ]; then
        exec go test -tags eval -race -count=1 -timeout 20m -v -run '^TestEval|^TestInstructionEvalsLive$' ./internal/tahoma ${@+"$@"}
    else
        exec go test -tags eval -race -count=1 -timeout 20m -v ./internal/tahoma ${@+"$@"}
    fi

# Run @ag-ui/client conformance tests against TestAGUIServe
[group('test')]
agui-conformance:
    cd scripts/agui-conformance && ([ -d node_modules ] || npm ci) && node --test conformance.test.mjs

# Validate setup scripts syntax, compose configs, and justfile syntax
[group('test')]
check-setup:
    bash -n setup.sh && bash -n scripts/ensure-deps.sh && bash -n scripts/dev-machine.sh && bash -n scripts/docker-sandboxes.sh && bash -n scripts/temporal-ready.sh && docker compose -f compose.yaml config -q && TAHOMA_OIDC_DEV_SECRET=check TAHOMA_OIDC_DEV_PASSWORD_HASH='$2a$10$00000000000000000000000000000000000000000000000000000' docker compose -f compose.yaml -f compose.oidc.yaml config -q && {{ just_cmd }} --summary >/dev/null

# Run an isolated non-interactive Docker Compose smoke test (fails if .env or .oidc.env exists)
[group('test')]
smoke:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    if [ -e .env ] || [ -e .oidc.env ]; then
        echo "error: .env or .oidc.env already exists; remove or move it before running 'just smoke' so existing configuration is not overwritten" >&2
        exit 1
    fi
    command -v curl >/dev/null 2>&1 || { echo "error: missing required command: curl" >&2; exit 1; }
    command -v python3 >/dev/null 2>&1 || { echo "error: missing required command: python3" >&2; exit 1; }
    for v in $(compgen -e); do
        case "$v" in
            PATH|HOME|TMPDIR|USER|LOGNAME|TERM|LANG|LC_ALL|LC_CTYPE|XDG_RUNTIME_DIR|XDG_CONFIG_HOME|XDG_CACHE_HOME|DOCKER_HOST|DOCKER_CONTEXT|DOCKER_CONFIG|DOCKER_CERT_PATH|DOCKER_TLS_VERIFY|SSL_CERT_FILE|SSL_CERT_DIR|TAHOMA_POSTGRES_IMAGE|TAHOMA_ALPINE_IMAGE)
                ;;
            *)
                unset "$v" 2>/dev/null || true
                ;;
        esac
    done
    smoke_id="tahoma-smoke-$$-$(date +%s)"
    export COMPOSE_PROJECT_NAME="$smoke_id"
    export TAHOMA_DOCKER_NETWORK="$smoke_id"
    export TAHOMA_PORT="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()')"
    export TAHOMA_SETUP_NONINTERACTIVE="1"
    export TAHOMA_DEFAULT_HARNESS="script"
    export TAHOMA_DEFAULT_SANDBOX="local"
    export TAHOMA_SKIP_SANDBOX_IMAGE="1"
    smoke_compose="$(mktemp)"
    cat > "$smoke_compose" <<'EOF'
    services:
      tahoma:
        volumes: !override
          - tahoma_data:/data
    EOF
    export COMPOSE_FILE="compose.yaml:${smoke_compose}"
    cleanup() {
        docker compose down -v --remove-orphans >/dev/null 2>&1 || true
        if [ -f .env ] && grep -qxF "TAHOMA_DOCKER_NETWORK='${TAHOMA_DOCKER_NETWORK}'" .env 2>/dev/null; then
            rm -f .env
        fi
        rm -f "$smoke_compose" "data/docker-sandboxes/${smoke_id}.deployment"
        rmdir data/docker-sandboxes 2>/dev/null || true
    }
    trap cleanup EXIT

    start_ts="$(date +%s)"
    {{ just_cmd }} up

    base="http://127.0.0.1:${TAHOMA_PORT}"
    curl -fsS "${base}/healthz" >/dev/null
    curl -fsS "${base}/api/overview" | python3 -c '
    import json, sys
    ov = json.load(sys.stdin)
    assert ov.get("auth") == "dev", ov
    '
    curl -fsS -X POST "${base}/api/coworkers" \
        -H 'Content-Type: application/json' \
        -d '{"name":"Smoke","harness":"script","sandbox":"local"}' \
        | python3 -c '
    import json, sys
    cw = json.load(sys.stdin)
    assert cw.get("ID") == "smoke", cw
    '
    conv_id="$(curl -fsS -X POST "${base}/api/chat" \
        -H 'Content-Type: application/json' \
        -d '{"coworker":"smoke","text":"hello smoke"}' \
        | python3 -c 'import json, sys; print(json.load(sys.stdin)["conversation"])')"

    deadline=$(( $(date +%s) + 60 ))
    while true; do
        state="$(curl -fsS "${base}/api/conversations/${conv_id}" | python3 -c '
    import json, sys
    data = json.load(sys.stdin)
    runs = data.get("runs") or []
    if not runs:
        print("pending")
        sys.exit(0)
    r = runs[0]
    st = r.get("State", "")
    if st == "succeeded":
        res = r.get("Result", "")
        assert "hello smoke" in res, f"unexpected result: {res!r}"
        print("ok")
    elif st == "failed":
        print("failed:" + r.get("Error", ""), file=sys.stderr)
        print("failed")
    else:
        print("pending")
    ')"
        case "$state" in
            ok) break ;;
            failed)
                docker compose logs --tail=50 tahoma >&2 || true
                exit 1
                ;;
        esac
        if [ "$(date +%s)" -ge "$deadline" ]; then
            echo "Timed out waiting for script turn to finish" >&2
            docker compose logs --tail=50 tahoma >&2 || true
            exit 1
        fi
        sleep 1
    done

    elapsed=$(( $(date +%s) - start_ts ))
    echo "Smoke test succeeded in ${elapsed}s"

# Run an isolated non-interactive Compose + Dex OIDC smoke test (fails if .env or .oidc.env exists)
[group('test')]
smoke-oidc:
    #!/usr/bin/env bash
    set -euo pipefail
    source ./scripts/ensure-deps.sh
    ensure_docker
    if [ -e .env ] || [ -e .oidc.env ]; then
        echo "error: .env or .oidc.env already exists; remove or move it before running 'just smoke-oidc' so existing configuration is not overwritten" >&2
        exit 1
    fi
    command -v curl >/dev/null 2>&1 || { echo "error: missing required command: curl" >&2; exit 1; }
    command -v python3 >/dev/null 2>&1 || { echo "error: missing required command: python3" >&2; exit 1; }
    for v in $(compgen -e); do
        case "$v" in
            PATH|HOME|TMPDIR|USER|LOGNAME|TERM|LANG|LC_ALL|LC_CTYPE|XDG_RUNTIME_DIR|XDG_CONFIG_HOME|XDG_CACHE_HOME|DOCKER_HOST|DOCKER_CONTEXT|DOCKER_CONFIG|DOCKER_CERT_PATH|DOCKER_TLS_VERIFY|SSL_CERT_FILE|SSL_CERT_DIR|TAHOMA_POSTGRES_IMAGE|TAHOMA_ALPINE_IMAGE)
                ;;
            *)
                unset "$v" 2>/dev/null || true
                ;;
        esac
    done
    read -r TAHOMA_PORT TAHOMA_OIDC_DEV_PORT TAHOMA_OIDC_DEV_SECRET smoke_oidc_pw <<<"$(python3 -c '
    import secrets, socket
    s1 = socket.socket()
    s1.bind(("127.0.0.1", 0))
    s2 = socket.socket()
    s2.bind(("127.0.0.1", 0))
    print(s1.getsockname()[1], s2.getsockname()[1], secrets.token_hex(32), secrets.token_hex(12))
    s1.close()
    s2.close()
    ')"
    smoke_id="tahoma-oidc-smoke-$$-$(date +%s)"
    export COMPOSE_PROJECT_NAME="$smoke_id"
    export TAHOMA_DOCKER_NETWORK="$smoke_id"
    export TAHOMA_PORT TAHOMA_OIDC_DEV_PORT TAHOMA_OIDC_DEV_SECRET
    export TAHOMA_COMMIT="$(git rev-parse --short HEAD 2>/dev/null || true)"
    smoke_compose="$(mktemp)"
    cleanup() {
        docker compose down -v --remove-orphans >/dev/null 2>&1 || true
        if [ -f .env ] && grep -qxF "TAHOMA_DOCKER_NETWORK='${TAHOMA_DOCKER_NETWORK}'" .env 2>/dev/null; then
            rm -f .env
        fi
        rm -f "$smoke_compose" "data/docker-sandboxes/${smoke_id}.deployment"
        rmdir data/docker-sandboxes 2>/dev/null || true
    }
    trap cleanup EXIT

    start_ts="$(date +%s)"
    TAHOMA_SETUP_NONINTERACTIVE=1 \
    TAHOMA_DEFAULT_HARNESS=script \
    TAHOMA_DEFAULT_SANDBOX=local \
    TAHOMA_SKIP_SANDBOX_IMAGE=1 \
    TAHOMA_SETUP_NO_START=1 \
        ./setup.sh

    TAHOMA_OIDC_DEV_PASSWORD_HASH="$(printf '%s\n' "$smoke_oidc_pw" | {{ just_cmd }} _bcrypt-hash)"
    export TAHOMA_OIDC_DEV_PASSWORD_HASH
    cat > "$smoke_compose" <<'EOF'
    services:
      tahoma:
        volumes: !override
          - tahoma_data:/data
    EOF
    export COMPOSE_FILE="compose.yaml:compose.oidc.yaml:${smoke_compose}"

    docker compose up -d --build --remove-orphans
    {{ just_cmd }} _wait-healthz "$TAHOMA_PORT"
    {{ just_cmd }} _wait-oidc "$TAHOMA_OIDC_DEV_PORT"

    if ! SMOKE_OIDC_PASSWORD="$smoke_oidc_pw" python3 - "$TAHOMA_PORT" "$TAHOMA_OIDC_DEV_PORT" <<'PY'
    import html.parser
    import http.client
    import http.cookiejar
    import json
    import os
    import sys
    import time
    import urllib.error
    import urllib.parse
    import urllib.request

    h_port = int(sys.argv[1])
    d_port = int(sys.argv[2])
    oidc_password = os.environ["SMOKE_OIDC_PASSWORD"]
    base = f"http://127.0.0.1:{h_port}"

    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, req, fp, code, msg, headers, newurl):
            return None

    class FormParser(html.parser.HTMLParser):
        def __init__(self):
            super().__init__()
            self.action = None
            self.inputs = {}
        def handle_starttag(self, tag, attrs):
            a = dict(attrs)
            if tag == "form" and self.action is None:
                self.action = a.get("action", "")
            elif tag == "input":
                name = a.get("name")
                if name:
                    self.inputs[name] = a.get("value", "")

    def make_opener(jar):
        return urllib.request.build_opener(NoRedirect(), urllib.request.HTTPCookieProcessor(jar))

    def request_once(opener, method, target, data=None, headers=None):
        req = urllib.request.Request(target, data=data, method=method, headers=headers or {})
        try:
            with opener.open(req, timeout=15) as r:
                return r.status, r.headers, r.read().decode("utf-8", errors="replace"), r.geturl()
        except urllib.error.HTTPError as e:
            return e.code, e.headers, e.read().decode("utf-8", errors="replace"), e.geturl()

    def follow_local(opener, start_url):
        cur = start_url
        hops = []
        for _ in range(12):
            st, hdrs, body, final_url = request_once(opener, "GET", cur)
            hops.append((st, hdrs, body, final_url))
            if st in (301, 302, 303, 307, 308):
                loc = hdrs.get("Location")
                assert loc, f"redirect {st} missing Location at {cur}"
                nxt = urllib.parse.urljoin(cur, loc)
                u = urllib.parse.urlparse(nxt)
                assert u.hostname == "127.0.0.1" and u.port in (h_port, d_port), f"unexpected redirect {nxt}"
                cur = nxt
                continue
            return st, hdrs, body, cur, hops
        raise AssertionError(f"too many redirects from {start_url}")

    def dex_submit(jar, email, password, start_path="/"):
        opener = make_opener(jar)
        st, hdrs, body, login_url, _ = follow_local(opener, base + start_path)
        assert st == 200, f"expected Dex login form, got {st} at {login_url}: {body}"
        parser = FormParser()
        parser.feed(body)
        assert parser.action, f"missing Dex form action in {body}"
        post_url = urllib.parse.urljoin(login_url, parser.action)
        fields = dict(parser.inputs)
        fields["login"] = email
        fields["password"] = password
        encoded = urllib.parse.urlencode(fields).encode()
        return opener, request_once(
            opener, "POST", post_url, data=encoded,
            headers={"Content-Type": "application/x-www-form-urlencoded", "Origin": f"http://127.0.0.1:{d_port}"},
        )

    def dex_login(jar, email, password, start_path="/"):
        opener, (st, hdrs, body, cur) = dex_submit(jar, email, password, start_path)
        assert st in (301, 302, 303), f"expected redirect from Dex login post, got {st}: {body}"
        nxt = urllib.parse.urljoin(cur, hdrs.get("Location"))
        return follow_local(opener, nxt)

    # 1. Unauthenticated pages redirect to /auth/login?next=...
    anon = make_opener(http.cookiejar.CookieJar())
    for p in ("/", "/studio"):
        st, hdrs, _, _ = request_once(anon, "GET", base + p)
        want = "/auth/login?next=" + urllib.parse.quote(p, safe="")
        assert st == 302 and hdrs.get("Location") == want, f"GET {p}: {st} {hdrs.get('Location')!r}"

    # 2. Unauthenticated API calls return 401 with X-Tahoma-Auth: oidc.
    for p in ("/api/overview", "/api/stage"):
        st, hdrs, _, _ = request_once(anon, "GET", base + p)
        assert st == 401 and hdrs.get("X-Tahoma-Auth") == "oidc", f"GET {p}: {st} auth_hdr={hdrs.get('X-Tahoma-Auth')!r}"

    # 3. Loopback canonicalization: localhost:<port> and localhost:5173 redirect cleanly to 127.0.0.1:<port> without Set-Cookie.
    for req_host in (f"localhost:{h_port}", "localhost:5173"):
        conn = http.client.HTTPConnection("127.0.0.1", h_port, timeout=10)
        conn.request("GET", "/auth/login?next=%2Fstudio", headers={"Host": req_host})
        r = conn.getresponse()
        r.read()
        assert r.status == 302 and r.getheader("Location") == f"{base}/auth/login?next=%2Fstudio", (req_host, r.status, r.getheader("Location"))
        assert r.getheader("Set-Cookie") is None, f"unexpected Set-Cookie on loopback redirect for {req_host}: {r.getheader('Set-Cookie')}"
        conn.close()

    # 4. Full browser OIDC login with Dex as allowed user -> /studio.
    jar = http.cookiejar.CookieJar()
    st, hdrs, body, final_url, hops = dex_login(jar, "dev@example.com", oidc_password, "/studio")
    assert st == 200 and final_url == f"{base}/studio", f"OIDC login ended at {st} {final_url}"
    assert any(c.name == "tahoma_session" and c.value for c in jar), "missing tahoma_session cookie"
    saved_cookie = next(c.value for c in jar if c.name == "tahoma_session")

    # 5 & 6. Overview and Studio /api/stage both report auth=oidc and signed-in email.
    authed = make_opener(jar)
    st, _, ov_raw, _ = request_once(authed, "GET", f"{base}/api/overview")
    assert st == 200, f"/api/overview status={st}"
    ov = json.loads(ov_raw)
    assert ov.get("auth") == "oidc" and ov.get("me", {}).get("email") == "dev@example.com", ov

    st, _, stage_raw, _ = request_once(authed, "GET", f"{base}/api/stage")
    assert st == 200, f"/api/stage status={st}"
    stage = json.loads(stage_raw)
    assert stage.get("auth") == "oidc" and stage.get("me", {}).get("email") == "dev@example.com", stage

    # 7. Create coworker and complete a turn while signed in via OIDC.
    st, _, cw_raw, _ = request_once(
        authed, "POST", f"{base}/api/coworkers",
        data=json.dumps({"name": "OidcSmoke", "harness": "script", "sandbox": "local"}).encode(),
        headers={"Content-Type": "application/json", "Origin": base},
    )
    assert st == 200 and json.loads(cw_raw).get("ID") == "oidcsmoke", (st, cw_raw)
    st, _, chat_raw, _ = request_once(
        authed, "POST", f"{base}/api/chat",
        data=json.dumps({"coworker": "oidcsmoke", "text": "hello oidc"}).encode(),
        headers={"Content-Type": "application/json", "Origin": base},
    )
    assert st == 200, (st, chat_raw)
    conv_id = json.loads(chat_raw)["conversation"]

    deadline = time.time() + 60
    while True:
        st, _, conv_raw, _ = request_once(authed, "GET", f"{base}/api/conversations/{conv_id}")
        assert st == 200, (st, conv_raw)
        runs = json.loads(conv_raw).get("runs") or []
        if runs and runs[0].get("State") == "succeeded":
            assert "hello oidc" in runs[0].get("Result", ""), runs[0]
            break
        if runs and runs[0].get("State") == "failed":
            raise AssertionError(f"turn failed: {runs[0].get('Error')}")
        if time.time() >= deadline:
            raise AssertionError("timed out waiting for OIDC turn")
        time.sleep(1)

    # 8. Disallowed domain receives styled 401 HTML page without leaking allowed domains.
    bad_jar = http.cookiejar.CookieJar()
    st, hdrs, body, final_url, _ = dex_login(bad_jar, "outsider@other.test", oidc_password, "/")
    assert st == 401, f"blocked domain status={st} url={final_url} body={body}"
    assert "text/html" in hdrs.get("Content-Type", ""), hdrs.get("Content-Type")
    assert 'href="/auth/login"' in body and "Access not allowed" in body and "example.com" not in body, body
    assert not any(c.name == "tahoma_session" for c in bad_jar), "blocked user received session cookie"

    # 8b. Old static demo password is rejected (per-run generated password only).
    rej_jar = http.cookiejar.CookieJar()
    opener_rej, (st_rej, hdrs_rej, body_rej, cur_rej) = dex_submit(rej_jar, "dev@example.com", "password", "/")
    if st_rej in (301, 302, 303) and hdrs_rej.get("Location"):
        st_rej, hdrs_rej, body_rej, cur_rej, _ = follow_local(opener_rej, urllib.parse.urljoin(cur_rej, hdrs_rej["Location"]))
    assert cur_rej.startswith(f"http://127.0.0.1:{d_port}/"), f"static password unexpectedly left Dex: {st_rej} {cur_rej}"
    assert not any(c.name == "tahoma_session" for c in rej_jar), "static password obtained session cookie"

    # 9. Logout revokes session server-side and redirects to /auth/logged-out.
    st, hdrs, body, _ = request_once(authed, "POST", f"{base}/auth/logout", data=b"", headers={"Origin": base})
    assert st == 303 and hdrs.get("Location") == "/auth/logged-out", (st, hdrs.get("Location"), body)
    st, hdrs, body, _ = request_once(authed, "GET", f"{base}/auth/logged-out")
    assert st == 200 and 'href="/auth/login"' in body, (st, body)

    # 10. Replaying the pre-logout cookie fails closed with 401.
    for p in ("/api/overview", "/api/stage"):
        st, hdrs, _, _ = request_once(anon, "GET", base + p, headers={"Cookie": f"tahoma_session={saved_cookie}"})
        assert st == 401 and hdrs.get("X-Tahoma-Auth") == "oidc", f"replayed cookie on {p}: {st}"
    PY
    then
        docker compose logs --tail=80 tahoma oidc >&2 || true
        exit 1
    fi

    elapsed=$(( $(date +%s) - start_ts ))
    echo "OIDC Compose smoke test succeeded in ${elapsed}s"

# Run standard local checks (vet, Go tests, script tests, AG-UI conformance, BDD check, setup check)
[group('test')]
check: vet test test-scripts agui-conformance bdd-check check-setup

# --- Acceptance BDD ---

# Install Node dependencies for the acceptance BDD suite
[group('bdd')]
bdd-install:
    cd acceptance && npm ci

# Compile/verify BDD features and TypeScript drivers (no tahoma or browser)
[group('bdd')]
bdd-check:
    cd acceptance && npm run check && npm run typecheck

# Run acceptance BDD scenarios with the default session backend (Shuru on Apple Silicon)
[group('bdd')]
[positional-arguments]
bdd *selectors:
    node acceptance/scripts/run.mjs exec "$@"

# Run acceptance BDD scenarios with Docker-backed sessions
[group('bdd')]
[positional-arguments]
bdd-docker *selectors:
    ATTEST_SESSION_BACKEND=docker node acceptance/scripts/run.mjs exec "$@"

# Inspect the newest acceptance BDD HTML run report
[group('bdd')]
bdd-report:
    cd acceptance && npm run report

# --- Cleanup ---

# Remove local build artifacts
[group('clean')]
clean:
    rm -f tahoma

# --- Internal Helpers ---

[private]
_pg-verify:
    #!/usr/bin/env bash
    set -euo pipefail
    if ! docker inspect tahoma-pg >/dev/null 2>&1; then
        echo "error: tahoma-pg container does not exist; run 'just pg' first" >&2
        exit 1
    fi
    managed="$(docker inspect --format '{{{{index .Config.Labels "tahoma.pg.managed"}}' tahoma-pg)"
    if [ "$managed" != "1" ]; then
        echo "error: existing tahoma-pg container is not managed by 'just pg'; remove with 'docker rm -f tahoma-pg' and re-run 'just pg'" >&2
        exit 1
    fi
    bind_specs="$(docker inspect --format '{{{{range $p, $bs := .HostConfig.PortBindings}}{{{{range $bs}}{{{{printf "%s=%s:%s\n" $p .HostIp .HostPort}}{{{{end}}{{{{end}}' tahoma-pg)"
    if [ -z "$bind_specs" ]; then
        echo "error: existing tahoma-pg container has no 5432/tcp port binding; remove with 'docker rm -f tahoma-pg' and re-run 'just pg'" >&2
        exit 1
    fi
    has_5432=0
    while IFS= read -r spec; do
        [ -n "$spec" ] || continue
        case "$spec" in
            "5432/tcp=127.0.0.1:5432"|"5432/tcp=::1:5432")
                has_5432=1
                ;;
            *=127.0.0.1:*|*=::1:*)
                ;;
            *)
                echo "error: existing tahoma-pg container has unexpected port binding '${spec}'; remove with 'docker rm -f tahoma-pg' and re-run 'just pg'" >&2
                exit 1
                ;;
        esac
    done <<< "$bind_specs"
    if [ "$has_5432" -ne 1 ]; then
        echo "error: existing tahoma-pg container is not mapped to host port 5432 on loopback; remove with 'docker rm -f tahoma-pg' and re-run 'just pg'" >&2
        exit 1
    fi
    env_dump="$(docker inspect --format '{{{{range .Config.Env}}{{{{println .}}{{{{end}}' tahoma-pg)"
    auth_method="$(printf '%s\n' "$env_dump" | awk -F= '$1 == "POSTGRES_HOST_AUTH_METHOD" { sub(/^POSTGRES_HOST_AUTH_METHOD=/, ""); val = $0 } END { print val }')"
    if [ "$auth_method" != "scram-sha-256" ]; then
        echo "error: existing tahoma-pg container does not enforce scram-sha-256 auth; remove with 'docker rm -f tahoma-pg' and re-run 'just pg'" >&2
        exit 1
    fi
    pw="$(printf '%s\n' "$env_dump" | awk -F= '$1 == "POSTGRES_PASSWORD" { sub(/^POSTGRES_PASSWORD=/, ""); pw = $0 } END { print pw }')"
    if [ -z "$pw" ] || [ "$pw" = "tahoma" ] || [ "${#pw}" -lt 16 ]; then
        echo "error: existing tahoma-pg container uses a missing or weak password; remove with 'docker rm -f tahoma-pg' and re-run 'just pg'" >&2
        exit 1
    fi
    printf '%s' "$pw"

[private]
_pg-verify-hba:
    #!/usr/bin/env bash
    set -euo pipefail
    IFS= read -r pw
    bad_rules="$(PGPASSWORD="$pw" docker exec -e PGPASSWORD tahoma-pg psql -U postgres -d tahoma -tAc "SELECT count(*) FROM pg_hba_file_rules WHERE (error IS NOT NULL AND error <> '') OR (type IN ('host','hostssl','hostnossl') AND auth_method NOT IN ('scram-sha-256','md5'));" </dev/null)"
    if [ "${bad_rules:-1}" != "0" ]; then
        echo "error: tahoma-pg pg_hba.conf allows non-password host access or contains errors; remove with 'docker rm -f tahoma-pg' and re-run 'just pg'" >&2
        exit 1
    fi

[positional-arguments]
[private]
_env-file file key default="":
    #!/usr/bin/env bash
    set -euo pipefail
    file="$1"
    key="$2"
    def="${3:-}"
    case "$key" in
        [A-Za-z_][A-Za-z0-9_]*) ;;
        *) echo "error: invalid env key: $key" >&2; exit 1 ;;
    esac
    if [ "${!key+x}" = "x" ]; then
        val="${!key}"
        if [ -n "$val" ]; then
            printf '%s' "$val"
        else
            printf '%s' "$def"
        fi
        exit 0
    fi
    if [ -f "$file" ]; then
        val="$(awk -v k="$key" '
            BEGIN { found = 0; out_val = ""; sq = sprintf("%c", 39) }
            {
                sub(/\r$/, "")
                line = $0
                sub(/^[ \t]+/, "", line)
                if (line == "" || substr(line, 1, 1) == "#") next
                eq = index(line, "=")
                if (eq == 0) next
                name = substr(line, 1, eq - 1)
                sub(/[ \t]+$/, "", name)
                if (name ~ /^export[ \t]+/) {
                    sub(/^export[ \t]+/, "", name)
                    sub(/^[ \t]+/, "", name)
                }
                if (name != k) next
                v = substr(line, eq + 1)
                sub(/^[ \t]+/, "", v)
                sub(/[ \t]+$/, "", v)
                n = length(v)
                if (n >= 2 && substr(v, 1, 1) == sq && substr(v, n, 1) == sq) {
                    v = substr(v, 2, n - 2)
                } else if (n >= 2 && substr(v, 1, 1) == "\"" && substr(v, n, 1) == "\"") {
                    v = substr(v, 2, n - 2)
                    buf = ""
                    i = 1
                    while (i <= length(v)) {
                        c = substr(v, i, 1)
                        if (c == "\\" && i < length(v)) {
                            nxt = substr(v, i + 1, 1)
                            if (nxt == "\\" || nxt == "\"" || nxt == "$") {
                                buf = buf nxt
                                i += 2
                                continue
                            }
                        }
                        buf = buf c
                        i++
                    }
                    v = buf
                }
                out_val = v
                found = 1
            }
            END { if (found) printf "%s", out_val }
        ' "$file")"
        if [ -n "$val" ]; then
            printf '%s' "$val"
            exit 0
        fi
    fi
    printf '%s' "$def"

[positional-arguments]
[private]
_env key default="":
    @{{ just_cmd }} _env-file .env "$@"

[positional-arguments]
[private]
_oidc-env key default="":
    @{{ just_cmd }} _env-file .oidc.env "$@"

[positional-arguments]
[private]
_compose-tahoma *args:
    #!/usr/bin/env bash
    set -euo pipefail
    services=(tahoma)
    configured="$(docker compose config --services)"
    if grep -qx temporal-worker <<<"$configured"; then
        services+=(temporal-worker)
    fi
    if grep -qx dream-worker <<<"$configured"; then
        services+=(dream-worker)
    fi
    exec docker compose "$@" "${services[@]}"

[positional-arguments]
[private]
_with-oidc-env *args:
    #!/usr/bin/env bash
    set -euo pipefail
    if [ -f .oidc.env ]; then
        port="$({{ just_cmd }} _port)"
        oidc_port="$({{ just_cmd }} _oidc-env TAHOMA_OIDC_DEV_PORT 5556)"
        oidc_pub="$({{ just_cmd }} _oidc-env TAHOMA_OIDC_DEV_PUBLIC_URL "http://127.0.0.1:${port}")"
        oidc_sec="$({{ just_cmd }} _oidc-env TAHOMA_OIDC_DEV_SECRET)"
        oidc_hash="$({{ just_cmd }} _oidc-env TAHOMA_OIDC_DEV_PASSWORD_HASH)"
        oidc_doms="$({{ just_cmd }} _oidc-env TAHOMA_OIDC_DEV_DOMAINS example.com)"
        if [ -n "$oidc_sec" ] && [ -n "$oidc_hash" ]; then
            {{ just_cmd }} _validate-port "$oidc_port"
            export TAHOMA_OIDC_DEV_PORT="$oidc_port"
            export TAHOMA_OIDC_DEV_PUBLIC_URL="$oidc_pub"
            export TAHOMA_OIDC_DEV_SECRET="$oidc_sec"
            export TAHOMA_OIDC_DEV_PASSWORD_HASH="$oidc_hash"
            export TAHOMA_OIDC_DEV_DOMAINS="$oidc_doms"
            export COMPOSE_FILE="${COMPOSE_FILE:-compose.yaml:compose.oidc.yaml}"
        fi
    fi
    exec "$@"

[private]
_bcrypt-hash:
    #!/usr/bin/env bash
    set -euo pipefail
    IFS= read -r pw || true
    pw="${pw%$'\r'}"
    if [ -z "$pw" ]; then
        echo "error: empty password for bcrypt hash" >&2
        exit 1
    fi
    raw=""
    if command -v htpasswd >/dev/null 2>&1; then
        raw="$(printf '%s' "$pw" | htpasswd -niBC 10 u 2>/dev/null || true)"
    fi
    if [ -z "$raw" ]; then
        source ./scripts/ensure-deps.sh
        ensure_docker
        docker compose -f compose.yaml build tahoma >&2
        raw="$(printf '%s' "$pw" | docker compose -f compose.yaml run --rm --no-deps -T --entrypoint htpasswd tahoma -niBC 10 u)"
    fi
    raw="$(printf '%s' "$raw" | tr -d '\r\n')"
    hash="${raw#u:}"
    case "$hash" in
        '$2y$'*) hash="\$2a\$${hash#\$2y\$}" ;;
    esac
    if ! printf '%s' "$hash" | grep -Eq '^\$2[ab]\$[0-9]{2}\$[./A-Za-z0-9]{53}$'; then
        echo "error: failed to generate valid bcrypt hash" >&2
        exit 1
    fi
    printf '%s' "$hash"

[positional-arguments]
[private]
_validate-port port:
    #!/usr/bin/env bash
    set -euo pipefail
    port="$1"
    case "$port" in
        ''|*[!0-9]*) echo "error: TAHOMA_PORT must be a port number (got: $port)" >&2; exit 1 ;;
    esac
    if [ "$port" -lt 1 ] || [ "$port" -gt 65535 ]; then
        echo "error: TAHOMA_PORT must be between 1 and 65535 (got: $port)" >&2
        exit 1
    fi

[private]
_port:
    #!/usr/bin/env bash
    set -euo pipefail
    port="$({{ just_cmd }} _env TAHOMA_PORT 8080)"
    {{ just_cmd }} _validate-port "$port"
    printf '%s' "$port"

[private]
_commit:
    #!/usr/bin/env bash
    set -euo pipefail
    commit="$({{ just_cmd }} _env TAHOMA_COMMIT)"
    if [ -z "$commit" ] && command -v git >/dev/null 2>&1; then
        commit="$(git rev-parse --short HEAD 2>/dev/null || true)"
    fi
    printf '%s' "$commit"

[private]
_version:
    #!/usr/bin/env bash
    set -euo pipefail
    ver="$({{ just_cmd }} _env TAHOMA_VERSION)"
    if [ -z "$ver" ] && [ -z "$({{ just_cmd }} _env TAHOMA_COMMIT)" ] && command -v git >/dev/null 2>&1; then
        ver="$(git describe --tags --exact-match HEAD 2>/dev/null || true)"
    fi
    printf '%s' "$ver"

[private]
_show-startup-log:
    #!/usr/bin/env bash
    set -euo pipefail
    line="$({{ just_cmd }} _with-oidc-env docker compose logs --no-log-prefix tahoma 2>/dev/null | grep 'msg="tahoma listening"' | tail -n1 || true)"
    if [ -n "$line" ]; then
        printf '%s\n' "$line"
    fi

[positional-arguments]
[private]
_ensure-sandbox-image sandbox="docker" img="tahoma-base:latest":
    #!/usr/bin/env bash
    set -euo pipefail
    sandbox="$1"
    img="$2"
    if [ "${TAHOMA_SKIP_SANDBOX_IMAGE:-0}" != "1" ] && [ "$sandbox" = "docker" ]; then
        if ! docker image inspect "$img" >/dev/null 2>&1; then
            case "$img" in
                tahoma-base|tahoma-base:latest)
                    {{ just_cmd }} sandbox-image "$img"
                    ;;
                *)
                    echo "Pulling custom sandbox image ${img}..."
                    docker pull "$img" || { echo "error: custom TAHOMA_DEFAULT_IMAGE '${img}' is not present locally and could not be pulled" >&2; exit 1; }
                    ;;
            esac
        fi
    fi

[positional-arguments]
[private]
_wait-oidc port="5556":
    #!/usr/bin/env bash
    set -euo pipefail
    command -v curl >/dev/null 2>&1 || { echo "error: missing required command: curl" >&2; exit 1; }
    port="$1"
    {{ just_cmd }} _validate-port "$port"
    url="http://127.0.0.1:${port}/dex/.well-known/openid-configuration"
    echo "Waiting for local OIDC provider (Dex) at ${url}..."
    i=0
    while [ "$i" -lt 60 ]; do
        if curl -fsS --max-time 2 "$url" >/dev/null 2>&1; then
            exit 0
        fi
        sleep 1
        i=$((i + 1))
    done
    echo "error: local OIDC provider (Dex) did not become ready within 60s; recent logs:" >&2
    docker compose logs --tail=50 oidc tahoma >&2 || true
    exit 1

[positional-arguments]
[private]
_wait-healthz port="8080":
    #!/usr/bin/env bash
    set -euo pipefail
    command -v curl >/dev/null 2>&1 || { echo "error: missing required command: curl" >&2; exit 1; }
    port="$1"
    {{ just_cmd }} _validate-port "$port"
    url="http://127.0.0.1:${port}/healthz"
    echo "Waiting for tahoma at ${url}..."
    i=0
    while [ "$i" -lt 60 ]; do
        if curl -fsS --max-time 2 "$url" >/dev/null 2>&1; then
            exit 0
        fi
        sleep 1
        i=$((i + 1))
    done
    echo "error: tahoma did not become healthy within 60s; recent logs:" >&2
    docker compose logs --tail=50 tahoma >&2 || true
    exit 1
