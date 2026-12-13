# Acceptance specs

Customer-intent scenarios that [Attest](https://github.com/sageox/attest) runs against a
real tahoma: each person in a real Chromium, every step with a screenshot.

`.github/workflows/bdd.yml` runs them nightly. With `SAGEOX_TOKEN` set in the `sageox-publish` environment (which only `main` may use), it
publishes each full run to SageOx Attest.

```bash
cd acceptance
npm ci
node scripts/run.mjs exec      # starts tahoma, runs every scenario, stops it; exit 0 pass, 4 fail, 2 harness
npm run report                 # the newest run's HTML report
node scripts/run.mjs check     # compile --strict and verify only: no tahoma, no browser
```

Arguments after `exec` go to `attest exec` (a feature path, `--tag`, `--scenario`).

| Layer | Where | Holds |
|---|---|---|
| Business rules | `features/*.feature` | What a person can do and what must then be true |
| Business actions | `business-actions/*.md` | How a person does it (the dashboard), and the API shortcut for setup |
| Verifications | `verifications/*.md` | How to observe the outcome in tahoma's own state, and what turns it red |
| Drivers | `drivers/` | The dashboard (`web/`), tahoma's API (`api/`), and the system under test's controls (`sut/`) |

## The system under test

`internal/tahoma/bdd_sut_test.go`, behind the `bdd` build tag so `go test ./...` never builds
it. `scripts/run.mjs` starts it with `go test -tags bdd -run '^TestBDDServe$'`.

It is the Go tests' own rig: Postgres in Docker, fake Slack, the `script` harness on the
`local` sandbox.

- **Signing in:** one origin per person. Each origin is a proxy that signs every request as
  that person, the way the load balancer's Google sign-in does, so tahoma's sign-in code is
  the one production runs.
- **Isolation:** every scenario's Background resets tahoma. The reset gives it a new data
  directory and database, with the coworkers Finch, Wren and Robin.
- **Controls:** `/turns` starts a turn that keeps running, and `/hold` delays a person's next
  matching request, like a slow network.

## Personas and contexts

- **Olivia the operator** and **Tom her teammate** (`personas.md`): two people signed in to
  the same tahoma, each in their own session (no shared storage).
- **Finch, Wren, Robin**: coworkers that answer a message.
- **On a phone**: a viewport ≤760px wide, where the sidebar is behind Menu and nothing drags
  (`executors/viewport.ts`; it reaches into Attest internals, so check it on an Attest upgrade).

## Sessions

| Where | Backend | How |
|---|---|---|
| Your Mac (Apple Silicon) | Shuru microVM | the default (`just bdd`) |
| CI (hosted Ubuntu x86-64 with `/dev/kvm`) | Shuru microVM | `.github/workflows/bdd.yml` installs Shuru on `ubuntu-24.04` |
| Local Docker stand-in (macOS or Linux with `/dev/kvm`) | Docker container | `ATTEST_SESSION_BACKEND=docker` (`just bdd-docker`): `docker/bin/shuru` stands in for Shuru (`scripts/docker-shuru.mjs`), built from Attest's own session recipe |
| A lab Mac on a schedule | Shuru microVM | `scripts/attest-lab.sh --out <dir>` (below) |

Both backends give the same verdicts.

## Running on a lab Mac

`scripts/attest-lab.sh --out <dir>` runs the whole corpus in Shuru microVMs and freezes the run
for `ox attest publish --from`. It never publishes and needs no SageOx token.

- **Writes:** `<dir>/result.json` (each suite passed, failed, skipped or error, with a reason),
  `<dir>/exports/<suite>/` for a run that finished, and `<dir>/logs/`.
- **Refuses to export:** a run holding a credential, the lab's own secrets, or a symlink.
- **Needs:** node 22+, go, docker with its daemon running (the SUT's Postgres), shuru and git.
  A missing tool makes the suite an error named after it.
- **Exit code:** 0 whenever it ran, whatever the tests said; 2 for bad arguments or an unknown
  `ATTEST_LAB_SUITES` name.

## Rules for executing

- A **When** goes through the dashboard, as Olivia would. A **Given** may use the API shortcut.
- A **Then** is checked against tahoma's state from a fresh session (Tom's, or Olivia's after
  a reload), never against the page that just made the change: that page shows a move before
  tahoma saves it.
- Before trusting a green run, break the behavior a scenario names (not the markup) and watch
  it go red. Each verification lists what should turn it red.

## Not covered

- **Dragging.** Attest has no deterministic drag, so sorting goes through the coworker page's
  Group field. The sidebar's drag handlers are tested by nothing here.
