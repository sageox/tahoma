# Testing

How Tahoma verifies correctness across Go logic, Postgres concurrency, parsers, sandbox images, protocol clients, browsers, and model instructions.

## Quick reference

| Layer | Command | Where it runs in CI |
|---|---|---|
| Go unit & integration suite (`-race`) | `just test` (`go test -race -count=1 -timeout 20m ./...`) | Every PR (`ci.yml` `test`) |
| Temporal workflows against a disposable server | `TAHOMA_TEST_TEMPORAL=1 go test -race -count=1 -timeout 5m ./internal/tahoma -run '^TestV2.*OSS$'` | Temporal changes (`temporal.yml`) |
| Vet across all build tags + script/BDD/AG-UI checks | `just vet`, `just test-scripts`, `just agui-conformance`, `just bdd-check`, `just check-setup` | Every PR (`ci.yml` `pr-checks`) |
| All standard local checks together | `just check` | `ci.yml` (`test` + `pr-checks`) |
| Go fuzzers & markdown property tests | `just fuzz` (optional fuzztime, e.g. `just fuzz 10s`) | Local / on demand |
| Seeded multi-server chaos ("Tahoma Gremlin") | `just chaos` (`just chaos <seed> <steps>`) | `TestTahomaChaos` in `just test` (20 steps default, 10 under `-short`; 60 via `just chaos`) |
| Real-adapter ACP handshakes (zero API calls) | `sh scripts/ci/acp-handshake.sh` (inside built image) + `just test-scripts` | E2B template builds (`images/e2b/build.mjs`) |
| Attest customer-intent BDD | `just bdd` / `just bdd-docker` | Nightly & manual dispatch (`bdd.yml`) |
| Instruction & prompt evals (`//go:build eval`) | `just eval` | PRs touching prompts/tools/voice/evals + weekly (`eval.yml`) |

## Go tests and isolated rigs

Run the Temporal integration suite against a disposable server with namespace
`tahoma`. The tests default to `127.0.0.1:7233`. Use
`TAHOMA_TEST_TEMPORAL_ADDRESS` for a different loopback port. The CI job
bootstraps and restarts the server before the tests. To check local startup
without creating any user work, run `just temporal-smoke` in a running stack.

All standard tests run against real Postgres (`TAHOMA_TEST_DATABASE_URL`, or one throwaway Postgres 18 Docker container started by `TestMain` in [`internal/tahoma/main_test.go`](../internal/tahoma/main_test.go)). External network calls are blocked by `loopbackOnlyProxy` on `http.DefaultTransport` and `testHTTPClient`.

Tests in `internal/tahoma` run in parallel across three rig tiers using `CREATE DATABASE ... TEMPLATE`:

- `newStoreRig`: Postgres `Store` only.
- `newServerRig`: HTTP handlers and MCP tools with `Workers: 0`.
- `newRig`: full worker, scheduler, fake Slack, and sandbox loop.

Harness output parsers in [`internal/harness`](../internal/harness) are tested against captured transcripts in `internal/harness/testdata`.

### Session persistence benchmark

Run the [fixed-history benchmark](../internal/tahoma/session_bench_test.go) with Docker running.
Allow about 15 minutes and a few GB of free space. The build tag keeps the replay out of normal tests.

```sh
env -u TAHOMA_TEST_DATABASE_URL go test -tags sessionbench -run '^TestSessionPersistenceBenchmark$' -v -count=1 -timeout 30m ./internal/tahoma
```

Each history uses a temporary local home and a separate conversation in the disposable Postgres rig.
Chat repeats a question and answer with changing timestamps, IDs and batch numbers.
Tools adds a shell call and 80 test results with seeded trace IDs and durations per turn.
The fixtures need no agent CLI, model or real transcript. Install `sha256sum` or `shasum`
for JSONL, Python 3 for mutable exports and the `sqlite3` CLI to generate the synthetic
Antigravity database. To select one [backup format](sandboxes.md#session-backups)
and workload, use e.g. `-run '^TestSessionPersistenceBenchmark$/agy/tools'`.

**Claude Code and Codex JSONL.** The [full-snapshot baseline](https://github.com/sageox/tahoma/blob/a7a1663/docs/testing.md#session-persistence-benchmark)
and incremental replay used Go 1.26.12, Apple M5 Max, Apple gzip 487.40.2 and Docker Postgres 18
with fsync, synchronous commit and full-page writes disabled. All sizes are bytes.

- **Output** sums captured sandbox stdout, including headers and base64 line breaks. **Writes** sums
  sealed payloads written each turn, including indexes, chunks and full replacements. A new chunk
  has the same Postgres `xmin` as the session row. The totals exclude the packing script (logged
  separately as `totalCommand`), protocol overhead, WAL and physical I/O.
- **Retained** counts the sealed index and all live chunks or the single sealed snapshot.
  **Upload** counts the gzip payload sent to restore a missing file.
- The last four columns show the incremental replay. Save time is the median of the five real saves
  ending at each checkpoint. The baseline timed extra saves of an unchanged file, which now skip
  the upload. Restore time is the median of five missing-file restores, each verified byte for byte.
  These local calls exclude fixture setup, model lookup by the runner and remote sandbox latency.
  Timing varies with host load and a median can hide the cost of compaction.

| History | Turns | Output before → after | Writes before → after | Retained | Upload | Save ms | Restore ms |
|---|---:|---:|---:|---:|---:|---:|---:|
| Claude chat | 10 | 6,990 → 6,418 | 5,506 → 5,076 | 677 | 649 | 25.6 | 26.1 |
| Claude chat | 100 | 301,672 → 295,908 | 228,871 → 224,571 | 4,121 | 4,093 | 29.5 | 25.6 |
| Claude chat | 1,000 | 25,153,200 → 1,084,944 | 18,891,165 → 995,126 | 66,511 | 63,482 | 44.6 | 25.7 |
| Claude tools | 10 | 106,402 → 105,896 | 80,066 → 79,862 | 14,269 | 14,015 | 28.0 | 24.4 |
| Claude tools | 100 | 9,091,012 → 328,802 | 6,820,880 → 265,511 | 179,356 | 176,579 | 43.9 | 25.6 |
| Claude tools | 1,000 | 891,161,748 → 9,048,382 | 668,397,573 → 6,991,806 | 1,381,972 | 1,379,081 | 55.6 | 34.0 |
| Codex chat | 10 | 7,362 → 6,418 | 5,785 → 5,075 | 644 | 616 | 27.8 | 28.2 |
| Codex chat | 100 | 253,336 → 243,876 | 192,624 → 185,524 | 3,313 | 3,285 | 30.0 | 26.5 |
| Codex chat | 1,000 | 19,942,480 → 838,444 | 14,983,097 → 813,075 | 65,494 | 61,850 | 40.7 | 26.1 |
| Codex tools | 10 | 107,622 → 106,740 | 80,979 → 80,494 | 14,338 | 14,085 | 27.7 | 26.3 |
| Codex tools | 100 | 9,098,648 → 331,466 | 6,826,601 → 267,419 | 180,791 | 178,015 | 44.1 | 31.0 |
| Codex tools | 1,000 | 890,707,524 → 9,065,234 | 668,056,920 → 7,003,494 | 1,382,680 | 1,379,790 | 58.4 | 34.7 |

At 1,000 tool turns, cumulative writes fell by about 99% for both formats. Separate gzip members
cost more space on restore, especially for repetitive chat. The sandbox still reads the history
to check the prefix and periodically sends a full copy. These results do not imply constant work per turn.

**Cap probes.** Both formats accepted 23 MiB of seeded random bytes encoded as base64 in JSONL.
At 25 MiB, the new suffix alone fit but the accumulated output exceeded 32 MiB
(`errSessionTooBig`). Repeated JSONL reached 128 MiB uncompressed. One extra byte hit
`errArchiveTooBig`. No chat or tool history reached either cap.

**Antigravity CLI and OpenCode.** The same replay adds a row to a temporary SQLite
database for each Antigravity turn. This changes the file header and database pages.
The OpenCode fixture changes an update timestamp and adds a message to a JSON export.
The benchmark uses a synthetic SQLite schema and a stand-in for OpenCode's import
and export commands. It checks restored database or JSON bytes at 10, 100 and
1,000 turns. Agent startup, real export latency and live tool state are outside the test.

For these stores, `totalWritten` measures cumulative sealed writes. Subtract it from
`totalRetained` (the sum of live payload sizes after every save) to count the bytes
in reused rows. Treat `totalRetained` as an estimate of writes if all the same blocks
and indexes were rewritten every turn. A single gzip stream would compress differently.
Expect little reuse if every block changes, as when an export spans only two blocks
and the first and last records both change. Tahoma also reads the unchanged blocks
from Postgres for validation, so a smaller write volume can still mean a longer save.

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
