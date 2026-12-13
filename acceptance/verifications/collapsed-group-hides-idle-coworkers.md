---
aliases:
  verification:
    - "{persona} should not see {coworker} under {group}"
---

# Verification: A collapsed group hides its idle coworkers

## Observe
- In Olivia's sidebar, as it is after the collapse, the coworker's row is not under the group
  (it has no turn running, and Olivia is not on its page).

## Turns red when
- Collapsing leaves the row of a coworker with no turn running.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: collapsed-group-hides-idle-coworkers
operations:
  - call:
      surface: web
      module: dashboard
      verb: shownUnder
    body:
      coworker: $COWORKER
      group: $GROUP
    assert:
      - expr: ".data.shown == false"
        check: the idle coworker's row is gone from the collapsed group
```
