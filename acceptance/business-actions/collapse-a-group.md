---
aliases:
  primary:
    - "{persona} collapses {group}"
---

# Business action: Collapse a group

**Actor:** Olivia · **Goal:** the group's idle coworkers are tucked away in her sidebar (all but
the page she has open)

## Steps
1. Open the dashboard and choose the group's heading to fold it.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: collapse-a-group
operations:
  - call:
      surface: web
      module: dashboard
      verb: collapse
    body:
      group: $GROUP
    assert:
      - expr: ".data.collapsed == true"
        check: the group's heading folded in Olivia's sidebar
```
