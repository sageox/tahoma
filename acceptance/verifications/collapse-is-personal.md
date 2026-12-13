---
aliases:
  verification:
    - "{group} should still be collapsed when {persona} comes back to the dashboard"
---

# Verification: A collapsed group stays collapsed for Olivia

## Observe
- After Olivia loads the dashboard again, the group is still collapsed in her sidebar.

## Turns red when
- The collapse is forgotten on reload.

The other half, Tom's dashboard untouched, is `group-is-open-for-tom.md`.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: collapse-is-personal
operations:
  - call:
      surface: web
      module: dashboard
      verb: collapsedOnReturn
    body:
      group: $GROUP
    assert:
      - expr: ".data.collapsed == true"
        check: the group is still collapsed when Olivia loads the dashboard again
```
