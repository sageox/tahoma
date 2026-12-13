---
aliases:
  fast:
    - "{coworker} has a turn running"
---

# Business action: Give a coworker a long task (setup only)

**Goal:** the coworker has a turn running while the scenario's When happens

## Steps
1. Send the coworker a message it takes long enough to answer: the SUT's `POST /turns` sends
   one whose `script` turn sleeps for ten minutes (as `pause_test.go`'s `SLOW` does).
2. The SUT answers once tahoma reports the turn running
   (`GET /api/runs?state=running&coworker=<id>` lists it).

```yaml runspec=fast
version: 2
source:
  kind: action
  id: give-a-coworker-a-long-task
operations:
  - call:
      surface: sut
      module: control
      verb: startLongTurn
    body:
      coworker: $COWORKER
    assert:
      - expr: ".data.running == true"
        check: tahoma reports the coworker's turn running
```
