---
aliases:
  primary:
    - "{persona} sorts {coworker} into {first} and, before that is saved, into {second}"
---

# Business action: Change a coworker's group before the first move is saved

**Actor:** Olivia · **Goal:** the coworker ends up in the second group · **Pre:** both groups exist

## Steps
1. Hold her next move on its way to tahoma for ten seconds, as a slow network would: the
   SUT's `POST /hold` delays the next `POST /api/coworkers/{id}/group` through her origin.
2. On the coworker's page, pick the first group in its Group field, and at once the second.
   Both moves are made from the dashboard, the second while the first is still held.

The step checks tahoma had not saved the first move when she made the second (else the
scenario never happened), then waits until tahoma has handled both, so the Then sees where
they left the coworker.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: change-a-coworkers-group-before-it-is-saved
operations:
  - call:
      surface: sut
      module: control
      verb: holdNextMove
    body:
      persona: $PERSONA
      ms: 10000
    assert:
      - expr: ".data.armed == true"
        check: the SUT holds Olivia's next move for ten seconds
  - call:
      surface: web
      module: dashboard
      verb: sortTwice
    body:
      persona: $PERSONA
      coworker: $COWORKER
      first: $FIRST
      second: $SECOND
    assert:
      - expr: ".data.chosen == true"
        check: Olivia picked the first group and then the second in the Group field
      - expr: ".data.beforeSaved == true"
        check: tahoma had not yet saved the first move when she made the second
```
