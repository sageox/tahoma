# Contributing to Tahoma

Thanks for contributing to Tahoma! Please read [`AGENTS.md`](AGENTS.md) and this guide before opening a pull request.

## Prerequisites

- **Go** matching [`go.mod`](go.mod) (`1.26.12` or newer).
- **Docker** (running daemon) — Go tests start a throwaway Postgres 18 container automatically unless `TAHOMA_TEST_DATABASE_URL` is set. Docker is also used when running the acceptance suite with `ATTEST_SESSION_BACKEND=docker` or testing `docker` sandboxes.
- **Node.js 22+ with npm** — required to build the embedded web UI and run the `acceptance/` BDD suite (via public `@sageox/attest`). Building sandbox images under [`images/e2b/`](images/e2b/) requires Node 22.19.0 or newer.
- **[`just`](https://just.systems)** *(optional)* — [`justfile`](justfile) wraps the stack, dev, image, test, BDD, and cleanup commands below (run `just --list` to inspect all recipes, or `just check` to run the standard local checks).
- **[mise](https://mise.jdx.dev)** *(optional)* — [`mise.toml`](mise.toml) pins the Go, Node.js and `just` versions CI uses; run `mise install` once in the checkout. It needs no `mise trust`: if mise says it isn't trusted, the branch you checked out added something that needs trust, such as `[env]` or `[hooks]`, so read it before you trust it.

## Running Tests Locally

### Go checks and tests

From the repository root, `just build`, `just vet` and `just test` build the web UI automatically.
For direct Go commands, run `./scripts/build-web.sh` on a fresh checkout and after frontend edits.
It installs the locked dependencies as needed and builds both Vite frontends.
Commit the sources in `web/`. Git ignores the generated bundles under `internal/tahoma/web/`.

```bash
./scripts/build-web.sh
go build -o tahoma ./cmd/tahoma    # or: just build
go vet ./...                          # or: just vet
go test -race -count=1 -timeout 20m ./...   # or: just test
```

Notes on the Go test suite:
- **Postgres:** By default, tests in `internal/tahoma` launch a temporary Postgres 18 Docker container, run migrations once into a template database, and clone it per parallel test. Only set `TAHOMA_TEST_DATABASE_URL` for a dedicated, disposable Postgres 18 instance: the suite creates and force-drops databases and migration tests create and drop cluster-wide roles. Never point it at a shared or production server.
- **Offline isolation:** Tests block non-loopback HTTP requests at `http.DefaultTransport` and use fake Slack, sandbox, harness, and service APIs.
- **Migration tests:** If you add or touch database migrations, verify them directly:

  ```bash
  go test -count=1 -run 'TestMigration|TestBaseline' ./internal/tahoma/   # or: just test-migrations
  ```

- **CI scripts & setup checks:**

  ```bash
  node --test scripts/ci/*.test.mjs acceptance/scripts/docker-shuru.test.mjs   # or: just test-scripts
  bash -n setup.sh && bash -n scripts/ensure-deps.sh && bash -n scripts/dev-machine.sh && docker compose -f compose.yaml config -q   # or: just check-setup
  ```

### Acceptance BDD suite (`acceptance/`)

The acceptance suite uses [`@sageox/attest`](https://github.com/sageox/attest) against the `bdd`-tagged system under test ([`internal/tahoma/bdd_sut_test.go`](internal/tahoma/bdd_sut_test.go), which `go test ./...` skips by default). See [`acceptance/README.md`](acceptance/README.md) for full details.

```bash
cd acceptance
npm ci              # or: just bdd-install
npm run check       # compile --strict and verify features/steps (no Tahoma, no browser)
npm run typecheck   # TypeScript type check (tsc --noEmit) — `just bdd-check` runs both
npm run exec        # start SUT, run scenarios in Chromium, stop SUT (or: just bdd)
npm run report      # inspect the newest HTML run report (or: just bdd-report)
```

On hosts without Apple Silicon Shuru microVMs (for example Linux), run `exec` with Docker-backed sessions:

```bash
ATTEST_SESSION_BACKEND=docker node scripts/run.mjs exec   # or: just bdd-docker
```

## Repository Conventions

### Keep Tahoma coworker-agnostic and deployment-agnostic

As documented in [`AGENTS.md`](AGENTS.md):
- **Coworker-agnostic:** Tahoma runs every coworker the same way; differences belong in a coworker's own config (`AGENTS.md`, `SOUL.md`, skills, `setup.sh`), connections, or external services — not in Tahoma's Go code, routes, database tables, or coworker-specific environment variables (`TAHOMA_<COWORKER>_*`). The built-in root `tahoma` coworker (`internal/tahoma/root/`) is the only exception because it is part of Tahoma itself.
- **Deployment-agnostic:** Do not hardcode deployment-specific hostnames, AWS account IDs, cluster/repository names, secrets, or infrastructure details in code, tests, coworker prompts, `README.md`, or `docs/`. Use generic examples such as `tahoma.example.com` in documentation.
- **Documentation structure:** [`README.md`](README.md) is the front page; feature guides live under `docs/`, and environment variables belong in [`docs/configuration.md`](docs/configuration.md).

### Database migrations (`pgroll`)

Tahoma embeds [`pgroll`](https://github.com/xataio/pgroll) and applies migrations at startup (`internal/tahoma/migrate.go`) with version schemas disabled. Follow [`docs/database.md`](docs/database.md):
- Place migrations in `internal/tahoma/migrations/NNNN_lower_snake_name.json` (`<= 30` characters before `.json`, sequentially numbered with no gaps).
- **Never write DDL outside a migration file** (no `CREATE`/`ALTER`/`DROP` in Go code).
- **Keep `sql` operations alone in their file** (pgroll rejects mixing `sql` with structured operations).
- **Put indexes and constraints on populated tables in their own `create_index` file** (setting `"nulls": "NULLS FIRST"` or `"NULLS LAST"` on index columns) so writes are not blocked.
- **Stay backward-compatible across rolling deploys:** add nullable or defaulted columns first; rename or drop in a later release. Ensure `sql` operations are idempotent (`IF NOT EXISTS`, guarded updates).
- **Never edit a merged migration file** — add a new forward migration (and renumber if another PR merged the same number on `main`).
- **Name every column in SQL queries** — avoid `SELECT *`.

## Pull Request Process

1. Fork the repository (or create a branch if you have write access) from `main`. Never push directly to `main`.
2. Keep changes focused and include tests for new behavior or bug fixes.
3. Run `go vet ./...` and `go test -race -count=1 -timeout 20m ./...` locally (plus migration and `acceptance/` checks when relevant), and ensure all PR CI checks pass cleanly.
4. Open a pull request against `main` describing what changed and why.
5. Wait for a maintainer to review the PR. When ready to merge, a maintainer comments `/trunk merge` on the PR to submit it to the [Trunk merge queue](https://app.trunk.io/sageox/merge-queue/3b42047a-e8de-4152-908f-296f34eefa44/queue).

Both `test` and `pr-checks` must pass on the PR. Trunk runs them again on a temporary draft PR that includes changes ahead of yours in the queue, then squash-merges the original PR into `main`. If the queue fails, check the Trunk comment on the original PR and resolve the failure before resubmitting. Do not merge directly through GitHub.

For security vulnerabilities, do **not** open a public issue or PR — follow [`SECURITY.md`](SECURITY.md).

## Tagged releases (maintainers)

Keep an active `v*` tag ruleset with **Restrict updates** and **Restrict deletions**,
no exclusions or bypass actors, and creation allowed. Verify bypasses in Settings
since GitHub can hide them from the workflow. Allow the repository's `GITHUB_TOKEN`
to read Actions and write contents and packages. If the GHCR package already exists,
grant this repository write access under **Manage Actions access**.

With write access, pick a stable `vX.Y.Z` unused in both Git and GHCR. Fetch and review
`origin/main`, then wait for its **CI** push run to succeed. This example dispatches
[Release](.github/workflows/release.yml) for `v0.1.0` from the public repository.

```sh
gh workflow run release.yml --ref main -f version=v0.1.0 -f sha="$(git rev-parse origin/main)"
```

The workflow verifies the dispatch SHA, CI and tag protection, builds the root
`Dockerfile` with that full `COMMIT`, creates the Git tag, pushes
`ghcr.io/sageox/tahoma:vX.Y.Z` for Linux amd64 and arm64, then publishes a stable
GitHub Release with generated notes. It never deploys.

**First push.** GHCR defaults to private even for a public repository. A package
admin must [set visibility to Public](https://docs.github.com/en/packages/learn-github-packages/configuring-a-packages-access-control-and-visibility)
and verify an unauthenticated pull before announcing the release.

**Recovery.** Never move or delete an existing tag. Check the run, Git tag, image
and Releases (including drafts). If this run created the tag and pushed both platforms,
verify the tag SHA and both images' `org.opencontainers.image.revision` match the run.
Only then, if the release alone is missing, use
`gh release create v0.1.0 --verify-tag --generate-notes --title v0.1.0` with the actual
version. For an incomplete push or a mismatch, investigate and use a fresh version.
