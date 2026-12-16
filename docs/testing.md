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

### Session persistence benchmark

Run the [fixed-history benchmark](../internal/tahoma/session_bench_test.go) with Docker running.
Allow about ten minutes and a few GB of free space. The build tag keeps the replay out of normal tests.

```sh
env -u TAHOMA_TEST_DATABASE_URL go test -tags sessionbench -run '^TestSessionPersistenceBenchmark$' -v -count=1 -timeout 30m ./internal/tahoma
```

Each history uses a temporary local sandbox home and a separate conversation in the disposable Postgres rig.
Chat repeats a question and answer with changing timestamps, IDs and batch numbers.
Tools adds a shell call and 80 test results with seeded trace IDs and durations per turn.
These are synthetic JSONL records in the two CLI formats. No CLI, model or real transcript is needed.

**Measured against `0f2064a`** with Go 1.26.12, Apple M5 Max, Apple gzip 487.40.2 and Docker Postgres 18
(fsync, synchronous commit and full-page writes disabled). Times are medians in ms over five extra `saveSession` and `restoreSession` calls
at each checkpoint. Each restore starts with the file removed and must reproduce every byte.
Times include shell startup, compression or unpacking, masking on save, sealing or opening and SQL.
They exclude fixture setup, verification, the runner's model lookup and network latency to remote sandboxes.
The host also ran other tests during replay. Treat timings as local samples, especially across harnesses.
The gzip and base64 implementations can also affect sizes.

All sizes are bytes. **Out** counts captured gzip + base64 stdout, including newlines.
**In** counts the gzip upload on one missing-file restore. **Sealed** is the latest `octet_length(sessions.content)`.
The two totals sum actual out and sealed sizes after one save per turn, excluding extra timing samples.
These are logical payloads. Protocol overhead, WAL, indexes, dead tuples and physical I/O are outside the measurement.

| History | Turns | Raw | Out | In | Sealed | Total out | Total written | Save ms | Restore ms |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| Claude chat | 10 | 4,932 | 925 | 692 | 720 | 6,990 | 5,506 | 24.5 | 25.3 |
| Claude chat | 100 | 49,484 | 5,517 | 4,136 | 4,164 | 301,672 | 228,871 | 19.8 | 21.7 |
| Claude chat | 1,000 | 496,786 | 49,657 | 37,241 | 37,269 | 25,153,200 | 18,891,165 | 38.7 | 20.7 |
| Claude tools | 10 | 68,260 | 18,745 | 14,058 | 14,086 | 106,402 | 80,066 | 23.7 | 23.5 |
| Claude tools | 100 | 683,040 | 179,057 | 134,290 | 134,318 | 9,091,012 | 6,820,880 | 50.8 | 22.4 |
| Claude tools | 1,000 | 6,834,100 | 1,779,425 | 1,334,568 | 1,334,596 | 891,161,748 | 668,397,573 | 328.3 | 29.5 |
| Codex chat | 10 | 6,011 | 917 | 687 | 715 | 7,362 | 5,785 | 19.5 | 23.4 |
| Codex chat | 100 | 59,113 | 4,477 | 3,356 | 3,384 | 253,336 | 192,624 | 19.8 | 22.5 |
| Codex chat | 1,000 | 591,915 | 39,197 | 29,396 | 29,424 | 19,942,480 | 14,983,097 | 68.6 | 47.2 |
| Codex tools | 10 | 69,669 | 18,877 | 14,156 | 14,184 | 107,622 | 80,979 | 38.5 | 53.7 |
| Codex tools | 100 | 695,969 | 179,073 | 134,302 | 134,330 | 9,098,648 | 6,826,601 | 99.3 | 54.8 |
| Codex tools | 1,000 | 6,962,229 | 1,778,397 | 1,333,795 | 1,333,823 | 890,707,524 | 668,056,920 | 341.6 | 32.2 |

**Cap probes.** Both stores accepted 23 MiB of seeded random bytes encoded as base64 in JSONL
(32,477,585 bytes out for Claude, 32,477,621 for Codex). At 25 MiB the sandbox retained
33,554,432 bytes and returned truncated stdout. `saveSession` rejected it with `errSessionTooBig`.
The 32 MiB stdout limit leaves at most 24 MiB for gzip before line wrapping. Separately, 128 MiB of
repeated JSONL succeeded (176,381 and 176,417 bytes out). One extra byte hit `errArchiveTooBig`.
No replay reached either cap. On this revision a failed save can leave a previous copy behind.

**Decision.** At 1,000 turns the tool histories wrote about 500 times the final sealed size.
This matches the estimate of `(turns + 1) / 2` for snapshots growing by a fixed amount each turn.
Keep full snapshots for short chats. For frequent long tool runs, incremental backup merits a prototype.
Even writing the uncompressed additions once would take about 7 MB per 1,000-turn tool history
before metadata and encryption. This estimate assumes append-only files and no compaction.

The smallest design would keep the existing snapshot as a base and append ordered, independently
masked and sealed chunks ending on complete JSONL records. Verify the source prefix against a saved length and digest,
fall back to a fresh snapshot on rewrite, truncation or session change, and commit chunks and
the cursor atomically. Bind each chunk to its conversation, session, generation and sequence. Restore in order,
enforce the total size limit and periodically fold chunks into the base. Prefix verification
still reads the file and a missing sandbox still needs the full history. The frequency of long
threads, rewrites and restores in real workloads remains unknown.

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
