---
aliases:
  verification:
    - "{group} should be open for {persona}"
---

# Verification: Olivia's collapsed group is open for Tom

## Observe
- In Tom's fresh browser the same group is open: its heading is not folded, so its coworkers
  (if any) are listed under it.

## Turns red when
- The collapse is saved in tahoma and collapses Tom's too.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: group-is-open-for-tom
operations:
  - call:
      surface: web
      module: dashboard
      verb: openInFreshDashboard
    body:
      group: $GROUP
    assert:
      - expr: ".data.open == true"
        check: the group is open in Tom's freshly loaded dashboard
```
