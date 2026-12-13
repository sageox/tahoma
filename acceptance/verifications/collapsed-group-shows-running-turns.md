---
aliases:
  verification:
    - "{persona} should see {coworker} under {group}, with as many turns running as tahoma reports for {reported}"
---

# Verification: A collapsed group shows the coworkers running inside it

## Observe
- In Olivia's sidebar, as it is after the collapse, the group is collapsed: of its coworkers'
  rows, only the ones with a turn running are left, and the one whose page she has open.
- Finch's row is there, with a running count equal to the number of runs
  `GET /api/runs?state=running&coworker=finch` lists, and that number is more than zero.

## Turns red when
- Collapsing hides Finch's row or its running count, or the count differs from tahoma's.

The other half, Wren's row gone, is `collapsed-group-hides-idle-coworkers.md`.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: collapsed-group-shows-running-turns
operations:
  - call:
      surface: web
      module: dashboard
      verb: runningUnderCollapsed
    body:
      persona: $PERSONA
      coworker: $REPORTED
      group: $GROUP
    assert:
      - expr: ".data.collapsed == true"
        check: the group is collapsed in Olivia's sidebar
      - expr: ".data.shown == true"
        check: the running coworker's row is still under the collapsed group
      - expr: ".data.matches == true"
        check: its running count is the number of running turns tahoma reports, and more than zero
```
