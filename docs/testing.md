# Testing

How Tahoma verifies correctness across Go logic, Postgres concurrency, parsers, sandbox images, protocol clients, browsers, and model instructions.

## Quick reference

| Layer | Command | Where it runs in CI |
|---|---|---|
| Go unit & integration suite (`-race`) | `just test` (`go test -race -count=1 -timeout 20m ./...`) | Every PR (`ci.yml` `test`) |
| Vet across all build tags + script/BDD/AG-UI checks | `just vet`, `just test-scripts`, `just agui-conformance`, `just bdd-check`, `just check-setup` | Every PR (`ci.yml` `pr-checks`) |
| All standard local checks together | `just check` | `ci.yml` (`test` + `pr-checks`) |
| Go fuzzers & markdown property tests | `just fuzz` (optional fuzztime, e.g. `just fuzz 10s`) | Local / on demand |
| Seeded multi-server chaos ("Tahoma Gremlin") | `just chaos` (`just chaos <seed> <steps>`) | `TestTahomaChaos` in `just test` (20 steps default, 10 under `-short`; 60 via `just chaos`) |
| Real-adapter ACP handshakes (zero API calls) | `sh scripts/ci/acp-handshake.sh` (inside built image) + `just test-scripts` | E2B template builds (`images/e2b/build.mjs`) |
| Attest customer-intent BDD | `just bdd` / `just bdd-docker` | Nightly & manual dispatch (`bdd.yml`) |
| Instruction & prompt evals (`//go:build eval`) | `just eval` | PRs touching prompts/tools/voice/evals + weekly (`eval.yml`) |

## Go tests and isolated rigs

All standard tests run against real Postgres (`TAHOMA_TEST_DATABASE_URL`, or one throwaway Postgres 18 Docker container started by `TestMain` in [`internal/tahoma/main_test.go`](../internal/tahoma/main_test.go)). External network calls are blocked by `loopbackOnlyProxy` on `http.DefaultTransport` and `testHTTPClient`.

Tests in `internal/tahoma` run in parallel across three rig tiers using `CREATE DATABASE ... TEMPLATE`:

- `newStoreRig`: Postgres `Store` only.
- `newServerRig`: HTTP handlers and MCP tools with `Workers: 0`.
- `newRig`: full worker, scheduler, fake Slack, and sandbox loop.

Harness output parsers in [`internal/harness`](../internal/harness) are tested against captured transcripts in `internal/harness/testdata`.

## Fuzzing and property tests

[`just fuzz`](../justfile) runs four Go fuzz targets plus the dashboard markdown property test without starting Docker or Postgres (`TestMain` skips database setup when `-test.fuzzworker` is active or `-test.fuzz` is paired with `-run='^$'`):

- [`internal/harness/fuzz_test.go`](../internal/harness/fuzz_test.go):
  - `FuzzParsers`: Claude `stream-json` and ACP relay line parsers against arbitrary byte splits, partial lines, and malformed JSON.
- [`internal/tahoma/fuzz_test.go`](../internal/tahoma/fuzz_test.go):
  - `FuzzScannerMaskText`: secret scanner redaction invariants (`maskText`, multi-chunk `dropScanner` differential checks, `EXAMPLE` exemptions).
  - `FuzzMaskStoredGzip`: `maskStoredGzip` and `maskStoredTgz` on arbitrary/corrupt/high-ratio gzip bytes for bounded decompression and panic freedom.
  - `FuzzRedactAuditConfigJSON`: secret-key redaction in audit JSON diffs, `redactAuditURL`/`redactAuditRepo` URL credential redaction, and `redactAuditDetail`.
- [`internal/tahoma/testdata/markdown_test.mjs`](../internal/tahoma/testdata/markdown_test.mjs): seeded property tests on [`web/src/dashboard/markdown.ts`](../web/src/dashboard/markdown.ts) (`md` / `mdPlain` tag/attribute allowlists, recursive fixed-point URL scheme safety, sentinel isolation, and regex match bounds).

## State-machine chaos and credential lifetimes

[`internal/tahoma/chaos_test.go`](../internal/tahoma/chaos_test.go) (`TestTahomaChaos`, "Tahoma Gremlin") drives two `Server` instances sharing one Postgres database and workspace directory through randomized concurrent operations while injecting deterministic faults via `chaosSandboxProvider` and `chaosSlackProxy`. After settling and shutting down both servers, it checks five invariants:

1. No stuck runs remain in `queued`/`running`, and terminal runs have cleared `mcp_token`.
2. Each unique Slack prompt tag is posted at most once (`<= 1`), terminal runs leave `reply_state` non-pending, and posted Slack runs record `reply_ts` and `reply_parts`.
3. Deleted coworkers leave no dangling rows in Postgres coworker/conversation/run/event/slack_events tables or `kv coworker.instance.*` keys.
4. `AppTurns` per Slack thread stays bounded by `maxAppTurns`, and run `attempts` / `takeovers` respect `maxAttempts` / `maxTakeovers`.
5. Zero leaked `github.com/sageox/tahoma` goroutines after server teardown and DB pool close (ignoring parked `t.Parallel()` test runners).

Re-run a chaos seed (replays the driver's operation and fault sequence; background worker timing remains concurrent):

```bash
just chaos <seed> <steps>   # sets TAHOMA_CHAOS_SEED and TAHOMA_CHAOS_STEPS
```

Targeted expiration, replay, renewal, and 401 invalidation paths for short-lived credentials, cookies, stamps, action links, and leases are pinned in [`internal/tahoma/lease_expiry_test.go`](../internal/tahoma/lease_expiry_test.go), [`internal/tahoma/lease_test.go`](../internal/tahoma/lease_test.go), [`internal/tahoma/tailnet_test.go`](../internal/tahoma/tailnet_test.go), and [`internal/sandbox/kube/kube_test.go`](../internal/sandbox/kube/kube_test.go), cataloged in [`docs/lifetimes.md`](lifetimes.md).

## Real-adapter ACP handshakes and AG-UI conformance

- **ACP adapter handshakes ([`scripts/ci/acp-handshake.sh`](../scripts/ci/acp-handshake.sh)):** Verifies inside the built sandbox image (with API keys unset — use `--network=none` for Docker, or run inside the built E2B sandbox in [`images/e2b/build.mjs`](../images/e2b/build.mjs)) that `tahoma acp-turn` launches each pinned ACP adapter (`codex-acp`, `agy acp`, `claude-agent-acp`, `opencode acp`) and completes initial protocol/model/auth negotiation cleanly rather than failing with launch errors. Tested offline (alongside drift pins against [`internal/acp/relay.go`](../internal/acp/relay.go)) by [`scripts/ci/acp-handshake.test.mjs`](../scripts/ci/acp-handshake.test.mjs) (`just test-scripts`).
- **`@ag-ui/client` conformance (`just agui-conformance`):** Runs the real TypeScript [`@ag-ui/client`](../scripts/agui-conformance/package.json) `HttpAgent` against Tahoma's AG-UI SSE endpoint served by [`internal/tahoma/agui_sut_test.go`](../internal/tahoma/agui_sut_test.go) (`//go:build agui`, `TestAGUIServe`) in [`scripts/agui-conformance/conformance.test.mjs`](../scripts/agui-conformance/conformance.test.mjs), verifying `@ag-ui/core` event schemas and `verifyEvents` state transitions across sequential turns, streamed text with an empty final `Result` (ensuring no spurious second message is emitted), and failed runs (`RUN_ERROR`).

## Attest acceptance BDD

Customer-intent browser and API scenarios live in [`acceptance/features/`](../acceptance/features/) (`coworker-groups`, `status-cards-and-reply`, `config-tab`, `coworker-lifecycle`, `flagged-turns-and-live-turns`) and run against a real `Tahoma` SUT built with `//go:build bdd` ([`internal/tahoma/bdd_sut_test.go`](../internal/tahoma/bdd_sut_test.go)) using real Chromium sessions and two personas (`Olivia` and `Tom`).

```bash
just bdd-check   # compile & typecheck features, business actions, verifications, and drivers (no browsers)
just bdd         # run all scenarios in Shuru microVMs (default on Apple Silicon)
just bdd-docker  # run all scenarios in Docker-backed sessions (Linux / CI)
```

See [`acceptance/README.md`](../acceptance/README.md) for the suite architecture, SUT endpoints, and writing guidelines.

## Instruction evals

System prompts, root coworker instructions, and voice instructions are evaluated with the `//go:build eval` harness in [`internal/tahoma/eval_harness_test.go`](../internal/tahoma/eval_harness_test.go) and 19 coworker-agnostic, code-graded cases in [`internal/tahoma/eval_cases_test.go`](../internal/tahoma/eval_cases_test.go) (13 platform, 4 root, 2 voice).

- **Offline gate (`TestEvalCasesSetupSmoke` + `TestEvalGraderHelpers`):** Always runs on `just eval` and in [`.github/workflows/eval.yml`](../.github/workflows/eval.yml) (`eval-offline`) with zero external network calls, validating case setup, prompt assembly, live `s.tools()` schemas, and regex/policy graders.
- **Advisory live LLM evals (`TestInstructionEvalsLive`):** Runs automatically when an API key is configured; skips cleanly otherwise. Uses multi-trial majority pass and writes an optional JSONL scorecard.

Supported environment variables for live evals:

| Variable | Purpose |
|---|---|
| `TAHOMA_EVAL_ANTHROPIC_API_KEY` (or `ANTHROPIC_API_KEY`) | Anthropic Messages API key for live evals |
| `TAHOMA_EVAL_OPENAI_API_KEY` (or `OPENAI_API_KEY`) | OpenAI Chat Completions API key for live evals |
| `TAHOMA_EVAL_PROVIDER` | Force `anthropic` or `openai` (auto-inferred from `TAHOMA_EVAL_MODEL` or set key when omitted) |
| `TAHOMA_EVAL_MODEL` | Override model name |
| `TAHOMA_EVAL_ANTHROPIC_BASE_URL` / `TAHOMA_EVAL_OPENAI_BASE_URL` | Override upstream API base URL |
| `TAHOMA_EVAL_TRIALS` | Trials per case (default `3`; passes by majority) |
| `TAHOMA_EVAL_OUT` | Write per-case pass rates and failure reasons as JSONL |
