---
aliases:
  fast:
    - "{coworker} has a turn flagged with {flag}"
---

# Business action: Flag a coworker turn (setup only)

**Goal:** create a turn flagged by the leak scanner with a credential hit (`AKIA…`, etc.).

## Steps
1. Call the SUT's `POST /flag` for `<coworker>` with `<flag>`.

```yaml runspec=fast
version: 2
source:
  kind: action
  id: flag-a-turn
operations:
  - call:
      surface: sut
      module: control
      verb: flagTurn
    body:
      coworker: $COWORKER
      flag: $FLAG
    assert:
      - expr: ".data.flagged == true"
        check: the coworker has a flagged turn
      - expr: ".data.hitsOk == true"
        check: the flagged turn recorded at least one hit
    exports:
      FLAGGED_RUN: ".data.run"
      FLAGGED_COWORKER: ".data.coworker"
```
