---
aliases:
  verification:
    - "{coworker} should not exist for {persona}"
    - "the coworker {coworker} should be gone for {persona}"
---

# Verification: Coworker does not exist for Tom

## Observe (as Tom)
- `GET /api/overview` does not include the coworker ID in `coworkers`.
- A freshly loaded sidebar (`#cwnav`) does not list the coworker.

## Turns red when
- Creating the coworker succeeded after cancelling `confirm()`, or deleting the coworker left it visible in Tom's API or sidebar.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: coworker-absent-for-tom
operations:
  - call:
      surface: api
      module: tahoma
      verb: coworkerState
    body:
      persona: $PERSONA
      coworker: $COWORKER
    assert:
      - expr: ".data.exists == false"
        check: tahoma API reports the coworker does not exist for Tom
  - call:
      surface: web
      module: dashboard
      verb: coworkerInSidebar
    body:
      coworker: $COWORKER
    assert:
      - expr: ".data.listed == false"
        check: Tom's fresh sidebar does not list the coworker
```
