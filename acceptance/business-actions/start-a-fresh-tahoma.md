---
aliases:
  fast:
    - "{persona} is signed in to a fresh tahoma with the coworkers {coworkers}"
---

# Business action: Start a fresh tahoma (setup only)

**Goal:** the scenario shares nothing with any other: a tahoma of its own, with a new data
directory and database, and the coworkers Finch, Wren and Robin (the `script` harness on the
`local` sandbox, as the Go tests use). Olivia and Tom are signed in through their own origins.

## Steps
1. Ask the SUT's control API for a reset (`POST /reset`). It stops the current tahoma, starts
   a fresh one and creates the three coworkers.

The persona is named only so that every scenario's first step has an actor; the reset is the
same whoever asks.

```yaml runspec=fast
version: 2
source:
  kind: action
  id: start-a-fresh-tahoma
operations:
  - call:
      surface: sut
      module: control
      verb: reset
    body:
      coworkers: $COWORKERS
    assert:
      - expr: ".data.fresh == true"
        check: the SUT started a fresh tahoma with the scenario's coworkers
```
